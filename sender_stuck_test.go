package main

import (
	"encoding/binary"
	"testing"
	"testing/synctest"
	"time"
)

// simCast sends a stream to a simulated receiver at 60 frames per second.
type simCast struct {
	*stream
	wantKey   bool
	asked     int     // key frames requested
	keys      []int64 // ids of the key frames sent
	receiver  int64   // newest frame the receiver has
	reporting bool    // it sends feedback
	ended     time.Duration
}

// feedback is the receiver's RTCP message with its checkpoint.
func (c *simCast) feedback() {
	b := make([]byte, 20)
	b[0], b[1], b[3] = 0x80|15, 206, 4
	binary.BigEndian.PutUint32(b[8:], c.ssrc)
	copy(b[12:], "CAST")
	b[16] = byte(c.receiver)
	parseRTCP(b, map[uint32]*stream{c.ssrc: c.stream})
}

// run casts for d. ack moves the receiver before each of its reports, which are
// 50 ms apart. It ends early when the stream reports the receiver as stuck.
func (c *simCast) run(d time.Duration, ack func()) {
	began := time.Now()
	for i := 0; time.Since(began) < d; i++ {
		id := c.nextID
		key := !c.isVideo || c.wantKey || id == 0
		c.wantKey = false
		c.enqueue([]byte{1}, key, uint32(i))
		if key && c.nextID > id {
			c.keys = append(c.keys, id)
		}
		if i%3 == 2 {
			ack()
			if c.reporting {
				c.feedback()
			}
			c.tick(time.Now(), false)
		}
		select {
		case <-c.stuck:
			c.ended = time.Since(began)
			return
		default:
		}
		time.Sleep(time.Second / 60)
	}
}

func (c *simCast) inFlight() int64 { return c.nextID - 1 - c.receiver }

// keepUp is a receiver that has every frame.
func (c *simCast) keepUp() { c.receiver = c.nextID - 1 }

func simulate(t *testing.T, video bool, f func(t *testing.T, c *simCast)) {
	synctest.Test(t, func(t *testing.T) {
		c := &simCast{stream: testStream(t, video), receiver: -1, reporting: true}
		c.keyframe = func() { c.wantKey = true; c.asked++ }
		c.run(14*time.Second, c.keepUp) // about 830 frames, so ids are far beyond 8 bits
		if c.asked != 0 || c.checkpoint < 800 || c.inFlight() > 3 {
			t.Fatalf("before anything happens: %d key frames requested, checkpoint %d, newest %d", c.asked, c.checkpoint, c.nextID-1)
		}
		f(t, c)
	})
}

func TestARepeatedCheckpointIsNoProgress(t *testing.T) {
	for _, video := range []bool{true, false} {
		simulate(t, video, func(t *testing.T, c *simCast) {
			stopped, keys := c.receiver, len(c.keys)
			c.run(15*time.Second, func() {
				if c.checkpoint != stopped {
					t.Fatalf("video=%v: checkpoint %d, but the receiver repeats %d", video, c.checkpoint, stopped)
				}
			})
			if n := c.inFlight(); n > 130 {
				t.Errorf("video=%v: %d frames in flight, want sending to pause long before 256", video, n)
			}
			// One lets a receiver skip what it misses. More would only fill the network.
			if n := len(c.keys) - keys; video && (n != 1 || c.asked > 2) {
				t.Errorf("%d key frames sent and %d requested, want one", n, c.asked)
			}
		})
	}
}

func TestAStuckReceiverIsReported(t *testing.T) {
	simulate(t, true, func(t *testing.T, c *simCast) {
		c.run(time.Minute, func() {})
		if c.ended < 19*time.Second || c.ended > 21*time.Second {
			t.Errorf("reported after %v, want 20 s", c.ended)
		}
	})
	// The picture is fine then, so it isn't worth ending the cast.
	simulate(t, false, func(t *testing.T, c *simCast) {
		c.run(time.Minute, func() {})
		if c.ended != 0 {
			t.Error("a receiver stuck on sound was reported")
		}
	})
}

// A receiver behind a broken network says nothing for a while and then goes on
// from where it was.
func TestReceiverRecovers(t *testing.T) {
	for _, video := range []bool{true, false} {
		for _, reporting := range []bool{true, false} {
			simulate(t, video, func(t *testing.T, c *simCast) {
				c.reporting = reporting
				c.run(15*time.Second, func() {})
				c.reporting = true
				held := c.nextID
				c.run(time.Second, c.keepUp)
				if n := c.nextID - held; n < 50 {
					t.Errorf("video=%v, reporting=%v: %d frames sent in the second after it recovered, want about 60", video, reporting, n)
				}
				if video && c.keys[len(c.keys)-1] < held {
					t.Errorf("reporting=%v: the stream goes on at frame %d without a key frame", reporting, held)
				}
				c.run(40*time.Second, c.keepUp)
				if c.ended != 0 {
					t.Errorf("video=%v, reporting=%v: reported as stuck", video, reporting)
				}
			})
		}
	}
}

// A receiver that misses a frame skips to a later key frame once it has one.
func TestReceiverSkipsToTheKeyFrame(t *testing.T) {
	simulate(t, true, func(t *testing.T, c *simCast) {
		stopped := c.receiver
		c.run(5*time.Second, func() {
			if k := c.keys[len(c.keys)-1]; k > stopped {
				c.keepUp()
			}
		})
		if c.asked != 1 {
			t.Errorf("%d key frames requested, want 1", c.asked)
		}
		if c.checkpoint < stopped+maxUnacked+100 {
			t.Errorf("checkpoint %d after it stopped at %d, want the stream to go on", c.checkpoint, stopped)
		}
	})
}

// On slow Wi-Fi a receiver is always behind, but it gets on.
func TestASlowReceiverIsNotStuck(t *testing.T) {
	simulate(t, true, func(t *testing.T, c *simCast) {
		i := 0
		c.run(2*time.Minute, func() {
			if i++; i%8 == 0 { // 2.5 frames per second
				c.receiver = min(c.receiver+1, c.nextID-1)
			}
		})
		if c.ended != 0 {
			t.Fatalf("reported as stuck after %v", c.ended)
		}
		if n := c.inFlight(); n > 130 {
			t.Errorf("%d frames in flight", n)
		}
		if c.asked > 10 {
			t.Errorf("%d key frames requested in two minutes, which a slow network can't carry", c.asked)
		}
	})
}

func TestAnOlderCheckpointIsIgnored(t *testing.T) {
	simulate(t, true, func(t *testing.T, c *simCast) {
		c.run(3*time.Second, func() {})
		stopped := c.receiver
		for old := stopped - 5; old < stopped; old++ {
			c.receiver = old
			c.feedback()
		}
		if c.checkpoint != stopped {
			t.Errorf("checkpoint %d after older reports, want %d", c.checkpoint, stopped)
		}
	})
}

// Ids can be further apart than 8 bits only when the first report comes late.
func TestARepeatedCheckpointAfterALateFirstReport(t *testing.T) {
	s := testStream(t, true)
	push(s, 300)
	s.onFeedback(44, nil, nil) // 255 frames in flight
	s.enqueue([]byte{1}, true, 0)
	s.onFeedback(44, nil, nil)
	if s.checkpoint != 44 {
		t.Errorf("checkpoint %d, want 44", s.checkpoint)
	}
}

// -1, for nothing acknowledged yet, has the same lowest byte as frame 255.
func TestALateFirstReportOfFrame255(t *testing.T) {
	s := testStream(t, false)
	push(s, 300)
	s.onFeedback(255, nil, nil)
	if s.checkpoint != 255 {
		t.Errorf("checkpoint %d, want 255", s.checkpoint)
	}
}

func TestALateFirstReportIsNotStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &simCast{stream: testStream(t, true), receiver: -1}
		c.keyframe = func() { c.wantKey = true }
		c.run(time.Minute, func() {})
		c.reporting = true
		c.run(10*time.Second, func() {})
		if c.ended != 0 {
			t.Fatalf("reported as stuck %v after the first report", c.ended)
		}
		c.run(30*time.Second, c.keepUp)
		if c.ended != 0 || c.checkpoint < c.nextID-5 {
			t.Errorf("checkpoint %d of %d, reported as stuck after %v", c.checkpoint, c.nextID-1, c.ended)
		}
	})
}
