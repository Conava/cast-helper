package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	photoA = "http://127.0.0.1:1/a.jpg"
	photoB = "http://127.0.0.1:1/b.jpg"
)

// holdBack keeps an item from getting ready, as while it is converted.
func (c *testCast) holdBack(index int) (release func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it := c.items[index]
	it.status = "preparing"
	return func() {
		c.mu.Lock()
		it.status = "ready"
		c.mu.Unlock()
		c.ready <- it
	}
}

func (c *testCast) converting(t *testing.T, index int) {
	t.Helper()
	c.wait(t, "converting", func() bool { st := c.status(); return st["index"] == index && st["phase"] == "converting" })
}

func (c *testCast) waitError(t *testing.T, want string) {
	t.Helper()
	c.wait(t, want, func() bool { return slices.Equal(c.events.errors(), []string{want}) })
}

func TestAStartOffsetIsForOneItemOfTheQueue(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{StartAt: 60}, 0, "/nonexistent/a.mp4", linkB)
	c.waitLoads(t, 1)
	if at := c.tv.starts[0]; at != 0 {
		t.Errorf("the next item starts at %v", at)
	}
	c = startCast(t, queueOptions{StartAt: 60}, 0, linkA)
	c.waitLoads(t, 1)
	if at := c.tv.starts[0]; at != 60 {
		t.Errorf("starts at %v", at)
	}
}

func TestMovingAgainBeforeTheReceiverSaysItPlays(t *testing.T) {
	isolate(t)
	tv := newFakeTV(t)
	tv.silent = true
	c := startCastOn(t, tv, queueOptions{StartAt: 50}, 0, linkA, linkB)
	goesOnAt := func() (int, float64) {
		m := c.again()(device{ID: "tv2"}).(*mediaSession)
		return m.index, m.position()
	}
	if i, at := goesOnAt(); i != 0 || at != 50 {
		t.Errorf("while it connects: item %d at %v", i, at)
	}
	c.waitLoads(t, 1)
	if i, at := goesOnAt(); i != 0 || at != 50 {
		t.Errorf("while it loads: item %d at %v", i, at)
	}
	c.control(command{Cmd: "next"})
	c.waitLoads(t, 2)
	if i, at := goesOnAt(); i != 1 || at != 0 {
		t.Errorf("after a jump: item %d at %v", i, at)
	}
}

// Moving the cast then would go on with the new item at the time of the old.
func TestThePositionWhileTheNextItemIsPrepared(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{}, 0, linkA, linkB, photoA)
	c.playing(t)
	c.control(command{Cmd: "seek", Position: 50})
	c.wait(t, "seek", func() bool { at := c.position(); return at >= 50 })
	c.wait(t, "second item", func() bool { return c.status()["queue"].([]map[string]any)[1]["status"] == "ready" })
	release := c.holdBack(1)
	c.control(command{Cmd: "next"})
	c.converting(t, 1)
	if at := c.position(); c.status()["index"] != 1 || at != 0 || c.status()["position"] != 0.0 {
		t.Errorf("at %v, state %v", at, c.status())
	}
	// The end of the old one doesn't pass over the new one.
	c.tv.finish()
	c.wait(t, "end of the old item", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.st.PlayerState == "IDLE" })
	if st := c.status(); st["playerState"] != "BUFFERING" {
		t.Errorf("the state is that of the old item: %v", st)
	}
	c.control(command{Cmd: "repeat", Repeat: "item"})
	c.wait(t, "repeat", func() bool { return c.status()["repeat"] == "item" })
	if st := c.status(); st["index"] != 1 || st["phase"] != "converting" {
		t.Errorf("went on: %v", st)
	}
	release()
	if loads := c.waitLoads(t, 2); loads[1] != "b.mp4" {
		t.Errorf("loaded %v", loads)
	}
}

func TestAQueueGoesOnPastAFailedItemWhateverIsPressed(t *testing.T) {
	isolate(t)
	for _, name := range []string{"pause", "resume", "slideshow"} {
		c := startCast(t, queueOptions{}, 0, "/nonexistent/a.mp4", linkB)
		c.waitError(t, "unsupportedFile")
		c.control(command{Cmd: name})
		c.waitLoads(t, 1)
	}
}

func TestRepeatingAnItemThatDoesntLoad(t *testing.T) {
	isolate(t)
	tv := newFakeTV(t)
	tv.fails = "a.mp4"
	c := startCastOn(t, tv, queueOptions{Repeat: "item"}, 0, linkA, linkB)
	if loads := c.waitLoads(t, 2); loads[1] != "b.mp4" {
		t.Errorf("loaded %v", loads)
	}
}

func TestAFailedLastItemUsesOneRepeat(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{Repeat: "show", Times: 1}, 0, linkA, "/nonexistent/b.mp4")
	c.playing(t)
	c.tv.finish()
	if loads := c.waitLoads(t, 2); loads[1] != "a.mp4" {
		t.Errorf("loaded %v", loads)
	}
}

func TestThePhotoTimerOfAQueueWaitsForThePhoto(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{Interval: 60}, 0, photoA, photoB, linkA)
	c.playing(t)
	c.wait(t, "second photo", func() bool { return c.status()["queue"].([]map[string]any)[1]["status"] == "ready" })
	release := c.holdBack(1)
	c.control(command{Cmd: "next"})
	c.converting(t, 1)
	c.control(command{Cmd: "slideshow", Interval: 1})
	c.control(command{Cmd: "resume"})
	time.Sleep(1200 * time.Millisecond)
	if i := c.status()["index"]; i != 1 {
		t.Errorf("went on to %v before the photo was ready", i)
	}
	release()
	c.waitLoads(t, 3)
}

func TestTheFileOfWhatPlaysStays(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{}, 0, linkA, linkB, linkA+"?2", linkA+"?3")
	c.playing(t)
	file := filepath.Join(t.TempDir(), "converted")
	os.WriteFile(file, nil, 0o600)
	c.mu.Lock()
	c.items[0].files = []string{file}
	c.mu.Unlock()
	release := c.holdBack(3)
	c.control(command{Cmd: "jump", Index: 3})
	c.converting(t, 3)
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the old item still plays: %v", err)
	}
	release()
	c.waitLoads(t, 2)
	c.wait(t, "cleanup", func() bool { _, err := os.Stat(file); return err != nil })
}

func TestAFailedItemSilencesTheOneBefore(t *testing.T) {
	isolate(t)
	silenced := func(c *testCast) int { c.tv.mu.Lock(); defer c.tv.mu.Unlock(); return c.tv.silenced }
	c := startCast(t, queueOptions{}, 0, linkA, "/nonexistent/b.mp4", linkB, "/nonexistent/d.mp4")
	c.playing(t)
	c.wait(t, "failed item", func() bool { return c.status()["queue"].([]map[string]any)[1]["status"] == "failed" })
	c.control(command{Cmd: "next"})
	c.waitError(t, "unsupportedFile")
	if st := c.status()["playerState"]; st != "IDLE" {
		t.Errorf("state %v", st)
	}
	if loads := c.waitLoads(t, 2); loads[1] != "b.mp4" {
		t.Errorf("loaded %v", loads)
	}
	c.playing(t)
	if n := silenced(c); n != 1 {
		t.Errorf("stopped the old item %d times", n)
	}
	// Nothing follows this one, and the cast stays.
	c.wait(t, "failed item", func() bool { return c.status()["queue"].([]map[string]any)[3]["status"] == "failed" })
	c.control(command{Cmd: "next"})
	c.wait(t, "silence", func() bool { return silenced(c) == 2 && c.status()["playerState"] == "IDLE" })
	c.control(command{Cmd: "jump", Index: 0})
	c.waitLoads(t, 3)
	c.playing(t)

	// A photo doesn't disturb, and the screen would go dark.
	c = startCast(t, queueOptions{}, 0, photoA, "/nonexistent/b.mp4", linkB)
	c.playing(t)
	c.control(command{Cmd: "next"})
	c.waitLoads(t, 2)
	if n := silenced(c); n != 0 {
		t.Error("a photo was stopped")
	}
}

func TestTheStateOfAnItemThatIsPrepared(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{}, 0, linkA, linkB)
	c.playing(t)
	c.wait(t, "second item", func() bool { return c.status()["queue"].([]map[string]any)[1]["status"] == "ready" })
	release := c.holdBack(1)
	c.control(command{Cmd: "next"})
	c.converting(t, 1)
	if st := c.status(); st["playerState"] != "BUFFERING" {
		t.Errorf("clients would count on from the start of time: %v", st)
	}
	c.control(command{Cmd: "pause"})
	c.wait(t, "pause", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.st.PlayerState == "PAUSED" })
	if st := c.status(); st["playerState"] != "BUFFERING" || st["paused"] != true {
		t.Errorf("the state is that of the old item: %v", st)
	}
	release()
	c.waitLoads(t, 2)
	c.wait(t, "the pause of the new item", func() bool { st := c.status(); return st["playerState"] == "PAUSED" && st["paused"] == true })
	c.events.mu.Lock()
	defer c.events.mu.Unlock()
	// Nothing but BUFFERING until the new one is there.
	_, since, _ := strings.Cut(c.events.b.String(), `"phase":"converting"`)
	since, _, _ = strings.Cut(since, `"playerState":"PLAYING"`)
	for _, state := range []string{"", "IDLE", "PAUSED"} {
		if strings.Contains(since, `"playerState":"`+state+`"`) {
			t.Errorf("shown as %q in between: %s", state, since)
		}
	}
}

// The next one starts, or none: clients don't wait for the item in vain.
func TestTheStateOfAnItemThatDoesntLoad(t *testing.T) {
	isolate(t)
	tv := newFakeTV(t)
	tv.fails = "b.mp4"
	c := startCastOn(t, tv, queueOptions{}, 0, linkA, linkB)
	c.playing(t)
	c.control(command{Cmd: "next"})
	c.waitError(t, "loadFailed")
	c.wait(t, "end", func() bool {
		st := c.status()
		return st["playerState"] == "IDLE" && st["phase"] == "casting" && st["index"] == 1
	})
	c.wait(t, "event", func() bool {
		c.events.mu.Lock()
		defer c.events.mu.Unlock()
		_, after, _ := strings.Cut(c.events.b.String(), `"loadFailed"`)
		return strings.Contains(after, `"playerState":"IDLE"`)
	})
}

func TestTheStateOfAFailedItemAfterAPhoto(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{}, 0, photoA, "/nonexistent/b.mp4")
	c.playing(t)
	c.control(command{Cmd: "next"})
	c.waitError(t, "unsupportedFile")
	if st := c.status(); st["playerState"] != "IDLE" {
		t.Errorf("clients would wait for it: %v", st)
	}
}

func TestTheDeviceNeedsntFetchWhileTheNextVideoIsPrepared(t *testing.T) {
	isolate(t)
	setFor(t, &unreachableAfter, 1200*time.Millisecond)
	c := startCast(t, queueOptions{}, 0, linkA, mediaFile(t, "a.mp4"), mediaFile(t, "b.mp4"))
	c.playing(t)
	c.wait(t, "file", func() bool { return c.status()["queue"].([]map[string]any)[1]["status"] == "ready" })
	c.control(command{Cmd: "next"}) // the fake TV fetches nothing
	c.waitLoads(t, 2)
	release := c.holdBack(2)
	c.control(command{Cmd: "next"})
	c.converting(t, 2)
	time.Sleep(unreachableAfter + 300*time.Millisecond)
	select {
	case <-c.ended:
		t.Fatalf("ended with %q", c.code)
	default:
	}
	release()
	select {
	case <-c.ended:
	case <-time.After(30 * time.Second):
	}
	if c.code != "serverUnreachable" {
		t.Errorf("ended with %q", c.code)
	}
}

func TestMovingAYouTubeVideoAgain(t *testing.T) {
	isolate(t)
	videos := stubYouTube(t)
	c := startCast(t, queueOptions{StartAt: 50}, 0, youtube)
	<-videos
	if at := c.again()(device{ID: "tv2"}).(*mediaSession).position(); at != 50 {
		t.Errorf("goes on at %v", at)
	}
}

func TestAPauseWhileAFailedItemIsShown(t *testing.T) {
	isolate(t)
	for name, first := range map[string]string{"which can't be prepared": "/nonexistent/a.mp4", "which doesn't load": linkA} {
		t.Run(name, func(t *testing.T) {
			tv := newFakeTV(t)
			tv.fails = "a.mp4"
			c := startCastOn(t, tv, queueOptions{}, 0, first, "/nonexistent/b.mp4", linkB)
			c.wait(t, "error", func() bool { return len(c.events.errors()) == 1 })
			c.control(command{Cmd: "pause"})
			c.wait(t, "pause", func() bool { return c.status()["paused"] == true })
			c.wait(t, "pause of the next one that plays", func() bool {
				st := c.status()
				return st["index"] == 2 && st["playerState"] == "PAUSED" && st["paused"] == true
			})
		})
	}
}

func TestAPauseWhileAnItemLoadsStays(t *testing.T) {
	isolate(t)
	tv := newFakeTV(t)
	tv.silent = true
	c := startCastOn(t, tv, queueOptions{}, 0, linkA)
	c.waitLoads(t, 1)
	c.control(command{Cmd: "pause"})
	c.wait(t, "pause", func() bool { return c.status()["paused"] == true })
	tv.mu.Lock()
	answer := tv.answer
	tv.mu.Unlock()
	answer()
	c.wait(t, "pause on the TV", func() bool { return c.status()["playerState"] == "PAUSED" })
	paused := false
	for _, s := range c.events.told() {
		if paused = paused || s["paused"] == true; paused && s["paused"] != true {
			t.Errorf("clients were told in between that it isn't paused, %v", s["playerState"])
		}
	}
}

func TestAPauseDuringAFailedItemIsOverWithASkip(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{}, 0, "/nonexistent/a.mp4", linkB)
	c.wait(t, "error", func() bool { return len(c.events.errors()) == 1 })
	c.control(command{Cmd: "pause"})
	c.control(command{Cmd: "next"})
	c.playing(t)
	if st := c.status(); st["paused"] == true {
		t.Errorf("state %v", st)
	}
}

func TestAnItemThatStillLoadedWhenAFailedOneIsShown(t *testing.T) {
	isolate(t)
	tv := newFakeTV(t)
	tv.silent = true
	c := startCastOn(t, tv, queueOptions{}, 0, linkA, "/nonexistent/b.mp4")
	c.waitLoads(t, 1)
	c.wait(t, "failed item", func() bool { return c.status()["queue"].([]map[string]any)[1]["status"] == "failed" })
	c.control(command{Cmd: "next"})
	c.waitError(t, "unsupportedFile")
	tv.mu.Lock()
	answer := tv.answer
	tv.mu.Unlock()
	answer()
	c.wait(t, "silence", func() bool { tv.mu.Lock(); defer tv.mu.Unlock(); return tv.silenced == 1 })
	if st := c.status(); st["playerState"] != "IDLE" {
		t.Errorf("state %v", st)
	}
}

func TestAPauseAndAResumeOnTheTV(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{}, 0, linkA)
	c.playing(t)
	c.tv.mu.Lock()
	send := c.tv.send
	c.tv.mu.Unlock()
	for _, state := range []string{"PAUSED", "PLAYING"} {
		send(map[string]any{"playerState": state})
		c.wait(t, state, func() bool {
			st := c.status()
			return st["playerState"] == state && st["paused"] == (state == "PAUSED")
		})
	}
	c.control(command{Cmd: "pause"})
	c.wait(t, "pause", func() bool { return c.status()["playerState"] == "PAUSED" })
	send(map[string]any{"playerState": "PLAYING"})
	c.wait(t, "resume there", func() bool { return c.status()["paused"] == false }) // or a media key would resume it again
}

func TestSubtitlesOfAnItemWithoutAny(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{}, 0, linkA, linkB)
	c.playing(t)
	on := command{Cmd: "subtitles", On: true}
	c.control(on)
	c.control(command{Cmd: "pause"})
	c.wait(t, "pause", func() bool { return c.status()["playerState"] == "PAUSED" })
	if c.status()["subtitlesOn"] == true {
		t.Error("on, though the item that plays has none")
	}
	c.wait(t, "second item", func() bool { return c.status()["queue"].([]map[string]any)[1]["status"] == "ready" })
	release := c.holdBack(1)
	c.control(command{Cmd: "next"})
	c.converting(t, 1)
	c.control(on)
	c.wait(t, "wish", func() bool { return c.status()["subtitlesOn"] == true })
	was := c.tv.edited()
	release()
	c.waitLoads(t, 2)
	c.playing(t)
	c.control(command{Cmd: "pause"})
	c.wait(t, "pause", func() bool { return c.status()["playerState"] == "PAUSED" })
	if c.status()["subtitlesOn"] == true || c.tv.edited() != was {
		t.Error("on, though the item that was prepared has none")
	}
}

func TestASkipGivesAChromecastTimeToFetch(t *testing.T) {
	isolate(t)
	setFor(t, &unreachableAfter, 1200*time.Millisecond)
	for name, skip := range map[string]command{"next": {Cmd: "next"}, "jump": {Cmd: "jump", Index: 1}, "edit": {Cmd: "edit", sources: asSources(linkA, linkB)}} {
		t.Run(name, func(t *testing.T) {
			a, b := mediaFile(t, "a.mp4"), mediaFile(t, "b.mp4")
			c := startCast(t, queueOptions{}, 0, a, b, a)
			if name == "edit" {
				skip.sources = asSources(b)
			}
			c.waitLoads(t, 1) // the fake TV fetches nothing
			c.wait(t, "second item", func() bool { return c.status()["queue"].([]map[string]any)[1]["status"] == "ready" })
			time.Sleep(unreachableAfter / 2)
			skipped := time.Now()
			c.control(skip)
			select {
			case <-c.ended:
			case <-time.After(30 * time.Second):
			}
			if d := time.Since(skipped); c.code != "serverUnreachable" || d < unreachableAfter {
				t.Errorf("ended with %q %v after the skip", c.code, d)
			}
		})
	}
}
