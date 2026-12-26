package main

import (
	"bytes"
	"log"
	"net"
	"strings"
	"testing"
	"time"
)

func testStream(t *testing.T, isVideo bool) *stream {
	t.Helper()
	sink, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialUDP("udp", nil, sink.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(); sink.Close() })
	return newStream("video", conn, 1, 96, 90000, [16]byte{}, [16]byte{}, time.Now(), isVideo)
}

// push sends n frames, the first a key frame.
func push(s *stream, n int) {
	for i := range n {
		s.enqueue([]byte{1, 2, 3}, i == 0, uint32(i))
	}
}

func TestSilentReceiverStillGetsDeltaFrames(t *testing.T) {
	s := testStream(t, true)
	keyframes := 0
	s.keyframe = func() { keyframes++ }

	push(s, 3*maxUnacked)

	if s.nextID != 3*maxUnacked {
		t.Errorf("sent %d frames, want %d", s.nextID, 3*maxUnacked)
	}
	if keyframes != 0 {
		t.Errorf("asked for %d key frames, want 0", keyframes)
	}
}

func TestSilentReceiverRetainsBoundedFrames(t *testing.T) {
	for _, video := range []bool{true, false} {
		s := testStream(t, video)
		push(s, 5*maxUnacked)
		if len(s.frames) != maxUnacked {
			t.Errorf("video=%v: retained %d frames, want %d", video, len(s.frames), maxUnacked)
		}
		if s.frames[s.nextID-1] == nil {
			t.Errorf("video=%v: newest frame was evicted", video)
		}
	}
}

func TestSilentReceiverKeepsBitrate(t *testing.T) {
	s := testStream(t, true)
	var set []int
	s.bitrate = newBitrate(5000, 1000, func(k int) { set = append(set, k) })
	push(s, 10)

	for i := 1; i <= 20; i++ {
		s.tick(time.Now().Add(time.Duration(i)*time.Second), false)
	}

	if s.bitrate.kbps != 5000 || len(set) != 0 {
		t.Errorf("bitrate %d after %v, want 5000 untouched", s.bitrate.kbps, set)
	}
}

func TestSilentReceiverIsLoggedOnce(t *testing.T) {
	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(orig) })
	s := testStream(t, true)
	push(s, 5)

	s.tick(time.Now().Add(time.Second), false) // inside the grace period
	if strings.Contains(buf.String(), "feedback") {
		t.Fatalf("logged inside the grace period: %q", buf.String())
	}
	s.tick(time.Now().Add(10*time.Second), false)
	s.tick(time.Now().Add(11*time.Second), false)

	if n := strings.Count(buf.String(), "no receiver feedback"); n != 1 {
		t.Errorf("logged %d times, want once: %q", n, buf.String())
	}
}

func TestAckingReceiverKeepsDroppingAndBackingOff(t *testing.T) {
	s := testStream(t, true)
	keyframes := 0
	s.keyframe = func() { keyframes++ }
	var set []int
	s.bitrate = newBitrate(6000, 1500, func(k int) { set = append(set, k) })

	push(s, 3)
	s.onFeedback(0, nil, nil) // acks frame 0 only
	push2 := func(n int) {
		for range n {
			s.enqueue([]byte{1}, false, 0)
		}
	}
	push2(2 * maxUnacked)

	if s.nextID >= 3+2*maxUnacked {
		t.Errorf("sent %d frames, want deltas dropped once %d are unacked", s.nextID, maxUnacked)
	}
	if keyframes != 1 {
		t.Errorf("asked for %d key frames, want 1", keyframes)
	}

	s.tick(time.Now().Add(time.Second), false)
	if len(set) != 1 || set[0] != 4000 {
		t.Errorf("bitrate changes %v, want one cut to 4000", set)
	}
}

func TestFeedbackAfterSilenceRestoresNormalBehaviour(t *testing.T) {
	s := testStream(t, true)
	keyframes := 0
	s.keyframe = func() { keyframes++ }
	push(s, 3*maxUnacked) // 300 frames, nothing acked

	s.onFeedback(byte(maxUnacked), nil, nil) // checkpoint at frame 100
	before := s.nextID
	s.enqueue([]byte{1}, false, 0) // 199 frames in flight

	if s.nextID != before {
		t.Errorf("delta frame sent with %d in flight, want it dropped", s.nextID-1-s.checkpoint)
	}
	if keyframes != 1 {
		t.Errorf("asked for %d key frames, want 1", keyframes)
	}
}

func TestPictureLossAloneKeepsReceiverSilent(t *testing.T) {
	s := testStream(t, true)
	keyframes := 0
	s.keyframe = func() { keyframes++ }
	push(s, 2*maxUnacked)
	s.onPictureLoss()
	before := s.nextID
	s.enqueue([]byte{1}, false, 0)
	if s.nextID != before+1 {
		t.Errorf("delta frame dropped after picture loss alone, want it sent without flow control")
	}
	if keyframes != 1 {
		t.Errorf("asked for %d key frames, want 1", keyframes)
	}
}

func TestLossReportResendsRecentFramesAndIgnoresEvictedOnes(t *testing.T) {
	s := testStream(t, true)
	push(s, 150)
	for _, f := range s.frames {
		for i := range f.lastSent {
			f.lastSent[i] = time.Now().Add(-time.Second)
		}
	}

	s.onFeedback(0, [][3]int{{10, 0xffff, 0}}, nil) // frame 10 was evicted
	if s.nack != 0 {
		t.Fatalf("resent %d packets for an evicted frame, want 0", s.nack)
	}

	s.onFeedback(0, [][3]int{{149, 0xffff, 0}}, nil)
	if s.nack == 0 {
		t.Errorf("no packets resent for a recent frame")
	}
}

// closedPort returns a socket to a port nobody listens on, so that the first
// packet sent draws an ICMP "port unreachable".
func closedPort(t *testing.T) (*net.UDPConn, *net.UDPAddr) {
	t.Helper()
	l, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	addr := l.LocalAddr().(*net.UDPAddr)
	l.Close()
	conn, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, addr
}

func TestFeedbackIsStillReadAfterAnICMPError(t *testing.T) {
	conn, addr := closedPort(t)
	s := newStream("video", conn, 1, 96, 90000, [16]byte{}, [16]byte{}, time.Now(), true)
	heard := make(chan struct{}, 1)
	s.keyframe = func() { heard <- struct{}{} }
	ended := make(chan struct{})
	go func() { readRTCP(conn, map[uint32]*stream{1: s}); close(ended) }()

	conn.Write([]byte("x"))
	time.Sleep(200 * time.Millisecond)

	tv, err := net.ListenUDP("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer tv.Close()
	pli := []byte{0x81, 206, 0, 2, 0, 0, 0, 9, 0, 0, 0, 1} // picture loss for ssrc 1
	if _, err := tv.WriteToUDP(pli, conn.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-heard:
	case <-time.After(2 * time.Second):
		t.Fatal("feedback after the error was not read")
	}
	conn.Close()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the reader outlived its socket")
	}
}

// An expired deadline makes every read fail at once, like a broken socket.
func TestPermanentReadErrorIsLoggedOnce(t *testing.T) {
	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(orig) })
	conn, _ := closedPort(t)
	conn.SetReadDeadline(time.Now().Add(-time.Second))
	ended := make(chan struct{})
	go func() { readRTCP(conn, nil); close(ended) }()

	time.Sleep(300 * time.Millisecond)
	conn.Close()
	<-ended

	if n := strings.Count(buf.String(), "rtcp:"); n != 1 {
		t.Errorf("logged %d times, want once", n)
	}
}

func TestARecurringReadErrorIsLoggedOncePerCast(t *testing.T) {
	var logs bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(orig) })
	conn, addr := closedPort(t)
	s := newStream("video", conn, 1, 96, 90000, [16]byte{}, [16]byte{}, time.Now(), true)
	heard := make(chan struct{}, 1)
	s.keyframe = func() { heard <- struct{}{} }
	ended := make(chan struct{})
	go func() { readRTCP(conn, map[uint32]*stream{1: s}); close(ended) }()
	refused := func() {
		conn.Write([]byte("x"))
		time.Sleep(200 * time.Millisecond)
	}

	refused()
	tv, err := net.ListenUDP("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	tv.WriteToUDP([]byte{0x81, 206, 0, 2, 0, 0, 0, 9, 0, 0, 0, 1}, conn.LocalAddr().(*net.UDPAddr))
	select {
	case <-heard:
	case <-time.After(2 * time.Second):
		t.Fatal("no good read between the errors")
	}
	tv.Close()
	refused()
	conn.Close()
	<-ended

	if n := strings.Count(logs.String(), "connection refused"); n != 1 {
		t.Errorf("logged %d times, want once: %s", n, logs.String())
	}
}
