package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A TV with AirPlay and DLNA, but no Chromecast.

const tvAddr = "10.0.0.5"

func airplayPart(id, host string) device {
	return device{ID: "airplay:" + id, Name: "[LG] " + id, Model: "OLED", Protocol: "airplay", Protocols: []string{"airplay"}, Host: host, AirplayPort: 7000}
}

func rendererPart(id, host string) device {
	return device{ID: "dlna:" + id, Name: "Renderer " + id, Model: "DMR", Protocol: "dlna", Protocols: []string{"dlna"}, Host: host, upnp: &upnpDevice{id: id, host: host}}
}

func (h *helper) finds(t *testing.T, how string, devs ...device) {
	t.Helper()
	h.setFound(t.Context(), how, devs, nil)
}

// lists describes the device list the way clients see it.
func (h *helper) lists() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var l []string
	for _, d := range h.devices {
		l = append(l, fmt.Sprintf("%s %s %s %q", d.ID, d.Protocol, strings.Join(d.Protocols, "+"), d.Name))
	}
	slices.Sort(l)
	return strings.Join(l, "; ")
}

const joinedTV = `airplay:tv dlna airplay+dlna "[LG] tv"`

func TestATVWithAirPlayAndDLNAIsOneDevice(t *testing.T) {
	cast := device{ID: "chromecast:tv", Name: "TV", Protocol: "chromecast", Protocols: []string{"airplay", "chromecast"}, Host: tvAddr, Port: 8009, AirplayPort: 7000}
	sonos := rendererPart("speaker", tvAddr)
	sonos.ID, sonos.Protocol, sonos.Protocols = "sonos:speaker", "sonos", []string{"sonos"}
	for name, c := range map[string]struct {
		mdns, upnp []device
		want       string
	}{
		"both": {[]device{airplayPart("tv", tvAddr)}, []device{rendererPart("tv", tvAddr)}, joinedTV},
		"at two addresses": {[]device{airplayPart("tv", tvAddr)}, []device{rendererPart("tv", "10.0.0.6")},
			`airplay:tv airplay airplay "[LG] tv"; dlna:tv dlna dlna "Renderer tv"`},
		"two players": {[]device{airplayPart("tv", tvAddr)}, []device{rendererPart("a", tvAddr), rendererPart("b", tvAddr)},
			`airplay:tv airplay airplay "[LG] tv"; dlna:a dlna dlna "Renderer a"; dlna:b dlna dlna "Renderer b"`},
		"two AirPlay receivers": {[]device{airplayPart("a", tvAddr), airplayPart("b", tvAddr)}, []device{rendererPart("tv", tvAddr)},
			`airplay:a airplay airplay "[LG] a"; airplay:b airplay airplay "[LG] b"; dlna:tv dlna dlna "Renderer tv"`},
		"a Sonos speaker": {[]device{airplayPart("tv", tvAddr)}, []device{sonos},
			`airplay:tv airplay airplay "[LG] tv"; sonos:speaker sonos sonos "Renderer speaker"`},
		"with Chromecast": {[]device{cast}, []device{rendererPart("tv", tvAddr)}, `chromecast:tv chromecast airplay+chromecast "TV"`},
	} {
		t.Run(name, func(t *testing.T) {
			for _, first := range []string{"mdns", "upnp"} {
				h := newHelper()
				parts := map[string][]device{"mdns": c.mdns, "upnp": c.upnp}
				h.finds(t, first, parts[first]...)
				for how, devs := range parts {
					h.finds(t, how, devs...)
				}
				if got := h.lists(); got != c.want {
					t.Errorf("%s first: %s, want %s", first, got, c.want)
				}
			}
		})
	}

	h := newHelper()
	h.finds(t, "mdns", airplayPart("tv", tvAddr))
	h.finds(t, "upnp", rendererPart("tv", tvAddr))
	if d := h.devices["airplay:tv"]; d.Model != "OLED" || d.Host != tvAddr || d.AirplayPort != 7000 || d.upnp == nil {
		t.Errorf("got %+v", d)
	}
}

func TestATVKeepsItsIDWhenHalfOfItIsGone(t *testing.T) {
	h := newHelper()
	step := func(what, want string) {
		t.Helper()
		if got := h.lists(); got != want {
			t.Errorf("%s: %s, want %s", what, got, want)
		}
	}
	const onlyDLNA = `airplay:tv dlna dlna "[LG] tv"`
	air, player := airplayPart("tv", tvAddr), rendererPart("tv", tvAddr)
	h.finds(t, "mdns", air)
	h.finds(t, "upnp", player)
	step("both", joinedTV)
	h.finds(t, "upnp")
	step("without DLNA", `airplay:tv airplay airplay "[LG] tv"`)
	h.finds(t, "upnp", player)
	step("DLNA is back", joinedTV)
	h.finds(t, "mdns")
	step("without AirPlay", onlyDLNA)
	h.finds(t, "mdns", air)
	step("AirPlay is back", joinedTV)

	// The list is closed and opened again, and the renderer answers first.
	h.mu.Lock()
	h.found = nil
	h.mergeFoundLocked()
	h.mu.Unlock()
	step("closed", "")
	h.finds(t, "upnp", player)
	step("opened again", onlyDLNA)

	// They weren't one after all.
	h.finds(t, "mdns", airplayPart("tv", "10.0.0.7"))
	const apart = `airplay:tv airplay airplay "[LG] tv"; dlna:tv dlna dlna "Renderer tv"`
	step("at another address", apart)
	h.finds(t, "mdns")
	step("the wrong half is gone", `dlna:tv dlna dlna "Renderer tv"`)
}

func TestATVStaysOneDeviceDuringItsCast(t *testing.T) {
	air, player := airplayPart("tv", tvAddr), rendererPart("tv", tvAddr)
	queue := func(h *helper, d device) activeSession {
		return newMediaSession(h, d, asSources("/a.mp3"), 0, queueOptions{})
	}
	mirror := func(h *helper, d device) activeSession { return newAirplaySession(h, d, castOptions{}) }
	for name, cast := range map[string]func(*helper, device) activeSession{"queue": queue, "mirror": mirror} {
		t.Run(name, func(t *testing.T) {
			h := newHelper()
			h.finds(t, "mdns", air)
			h.finds(t, "upnp", player)
			s := cast(h, h.devices["airplay:tv"])
			h.sess = s
			for _, lost := range []struct {
				half string
				back []device
			}{{"mdns", []device{air}}, {"upnp", []device{player}}, {"mdns", nil}, {"upnp", nil}} {
				h.finds(t, lost.half)
				if got := h.lists(); got != joinedTV {
					t.Errorf("without %s: %s", lost.half, got)
				}
				if lost.back != nil {
					h.finds(t, lost.half, lost.back...)
				}
			}
			h.endSession(s, "", nil)
			if got := h.lists(); got != "" {
				t.Errorf("after the cast: %s", got)
			}
		})
	}

	// The cast began before AirPlay was found, so clients know it by that id.
	h := newHelper()
	h.finds(t, "upnp", player)
	s := queue(h, h.devices["dlna:tv"])
	h.sess = s
	h.finds(t, "mdns", air)
	if got, want := h.lists(), `dlna:tv dlna airplay+dlna "[LG] tv"`; got != want {
		t.Errorf("found during the cast: %s, want %s", got, want)
	}
	if d, ok := byID(h.devices, "airplay:tv"); !ok || d.ID != "dlna:tv" {
		t.Errorf("its AirPlay id leads to %+v", d)
	}
	h.finds(t, "mdns")
	h.finds(t, "mdns", air)
	h.endSession(s, "", nil)
	if got := h.lists(); got != joinedTV {
		t.Errorf("after the cast: %s", got)
	}

	// Another renderer at the address: nothing says any more which one is the TV.
	h.sess = queue(h, h.devices["airplay:tv"])
	h.finds(t, "upnp", player, rendererPart("other", tvAddr))
	if got, want := h.lists(), `airplay:tv airplay airplay "[LG] tv"; dlna:other dlna dlna "Renderer other"; dlna:tv dlna dlna "Renderer tv"`; got != want {
		t.Errorf("with a second player: %s, want %s", got, want)
	}
}

// joinedFake is a list with a TV whose DLNA half is a fake that plays.
func joinedFake(t *testing.T) (h *helper, c *client, events *testEvents, f *fakeRenderer, air, player device) {
	t.Helper()
	isolate(t)
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path=/nonexistent")
	fakeMissing = "doubletake" // so that a cast over AirPlay ends at once, with an error of its own
	t.Cleanup(func() { fakeMissing = "" })
	f = newFakeRenderer(t, "Study", false)
	player = f.device()
	air = airplayPart("tv", player.Host)
	h, c, events = castClient(t, air)
	return h, c, events, f, air, player
}

func TestATVMirrorsOverAirPlayAndPlaysOverDLNA(t *testing.T) {
	for _, id := range []string{"airplay:tv", "dlna:Study"} { // the second is what a client may remember
		for _, protocol := range []string{"", "airplay", "chromecast"} {
			t.Run("mirroring to "+id+" "+protocol, func(t *testing.T) {
				h, c, events, _, _, player := joinedFake(t)
				h.finds(t, "upnp", player)
				start := command{Cmd: "start", Device: id}
				start.Protocol = protocol
				h.handle(start, c)
				events.has(t, `"feature":"airplay"`)
			})
		}
		t.Run("playing on "+id, func(t *testing.T) {
			h, c, events, f, _, player := joinedFake(t)
			h.finds(t, "upnp", player)
			h.handle(command{Cmd: "play", Device: id, Path: song(t, "a.mp3").Source}, c)
			eventually(t, "it plays", func() bool { return f.playsAt(0) })
			if d := h.current().deviceID(); d != "airplay:tv" || len(events.errors()) > 0 {
				t.Errorf("plays on %q, errors %v", d, events.errors())
			}
		})
	}
}

func TestAStartWaitsForTheHalfItNeeds(t *testing.T) {
	t.Run("a song for DLNA", func(t *testing.T) {
		h, c, events, f, _, player := joinedFake(t)
		h.handle(command{Cmd: "play", Device: "airplay:tv", Path: song(t, "a.mp3").Source}, c)
		if early(func() bool { return h.current() == nil }) {
			t.Fatalf("gave up: %v", events.errors())
		}
		h.finds(t, "upnp", player)
		eventually(t, "it plays", func() bool { return f.playsAt(0) })
	})
	t.Run("mirroring for AirPlay", func(t *testing.T) {
		h, c, events, _, air, player := joinedFake(t)
		h.finds(t, "mdns")
		h.finds(t, "upnp", player)
		h.handle(command{Cmd: "start", Device: "dlna:Study"}, c)
		if early(func() bool { return h.current() == nil }) {
			t.Fatalf("gave up: %v", events.errors())
		}
		h.finds(t, "mdns", air)
		events.has(t, `"feature":"airplay"`)
	})
	t.Run("a song without DLNA", func(t *testing.T) {
		h, c, events, _, _, _ := joinedFake(t)
		h.lookupSteps = 3
		h.handle(command{Cmd: "play", Device: "airplay:tv", Path: song(t, "a.mp3").Source}, c)
		events.has(t, `"code":"airplayNoMedia"`)
	})
	t.Run("mirroring without AirPlay", func(t *testing.T) {
		h, c, events, _, _, player := joinedFake(t)
		h.lookupSteps = 3
		h.finds(t, "mdns")
		h.finds(t, "upnp", player)
		h.handle(command{Cmd: "start", Device: "dlna:Study"}, c)
		events.has(t, `"code":"launchRefused"`)
	})
}

func TestMovingACastToATVWithBothHalves(t *testing.T) {
	mirror := func(h *helper) *session {
		s := newSession(h, device{ID: "tv2", Protocols: []string{"chromecast"}}, castOptions{})
		h.mu.Lock()
		h.sess = s
		h.mu.Unlock()
		return s
	}
	for _, id := range []string{"airplay:tv", "dlna:Study"} {
		t.Run("a mirror to "+id, func(t *testing.T) {
			h, c, events, _, _, player := joinedFake(t)
			h.finds(t, "upnp", player)
			s := mirror(h)
			h.handle(command{Cmd: "move", Device: id}, c)
			events.has(t, `"feature":"airplay"`)
			if !toldToStop(s) {
				t.Error("the first cast goes on")
			}
		})
	}
	t.Run("a mirror to a TV that isn't found yet", func(t *testing.T) {
		h, c, events, _, air, player := joinedFake(t)
		h.finds(t, "mdns")
		s := mirror(h)
		h.handle(command{Cmd: "move", Device: "dlna:Study"}, c)
		h.finds(t, "upnp", player)
		if early(func() bool { return toldToStop(s) || slices.Contains(events.errors(), "launchRefused") }) {
			t.Fatalf("decided before AirPlay was found: %v", events.errors())
		}
		h.finds(t, "mdns", air)
		eventually(t, "the first cast ends", func() bool { return toldToStop(s) })
		h.finds(t, "mdns", air) // the lookup of the move has ended its own search
		events.has(t, `"feature":"airplay"`)
	})
	t.Run("a mirror to a TV whose AirPlay is gone for a moment", func(t *testing.T) {
		h, c, events, _, air, player := joinedFake(t)
		h.finds(t, "upnp", player)
		h.finds(t, "mdns")
		s := mirror(h)
		h.handle(command{Cmd: "move", Device: "airplay:tv"}, c)
		if early(func() bool { return toldToStop(s) || slices.Contains(events.errors(), "launchRefused") }) {
			t.Fatalf("decided without AirPlay: %v", events.errors())
		}
		h.finds(t, "mdns", air)
		eventually(t, "the first cast ends", func() bool { return toldToStop(s) })
		h.finds(t, "mdns", air) // the lookup of the move has ended its own search
		events.has(t, `"feature":"airplay"`)
	})
	t.Run("a mirror to a renderer without AirPlay", func(t *testing.T) {
		h, c, events, _, _, player := joinedFake(t)
		h.lookupSteps = 3
		h.finds(t, "mdns")
		s := mirror(h)
		h.handle(command{Cmd: "move", Device: "dlna:Study"}, c)
		h.finds(t, "upnp", player)
		events.has(t, `"code":"launchRefused"`)
		if toldToStop(s) || h.current() != s {
			t.Error("the cast ended")
		}
	})
	t.Run("a queue, and then to its other id", func(t *testing.T) {
		h, c, events, f, _, player := joinedFake(t)
		h.finds(t, "upnp", player)
		first := newFakeRenderer(t, "Kitchen", false)
		h.finds(t, "upnp", player, device{ID: "dlna:Kitchen", Protocol: "dlna", Protocols: []string{"dlna"}, Host: "127.0.0.2", upnp: first.device().upnp})
		h.handle(command{Cmd: "play", Device: "dlna:Kitchen", Path: song(t, "a.mp3").Source}, c)
		eventually(t, "it plays", func() bool { return first.playsAt(0) })
		h.handle(command{Cmd: "move", Device: "airplay:tv"}, c)
		eventually(t, "it plays on the TV", func() bool { return f.playsAt(0) })
		s := h.current()
		h.handle(command{Cmd: "move", Device: "dlna:Study"}, c)
		if h.current() != s || toldToStop(s) || len(events.errors()) > 0 {
			t.Errorf("moved to where it was, errors %v", events.errors())
		}
	})
}

func TestADeviceNeedsAnID(t *testing.T) {
	devices := map[string]device{"dlna:tv": rendererPart("tv", tvAddr)}
	if d, ok := byID(devices, ""); ok {
		t.Errorf("no id leads to %s", d.ID)
	}
	h, c, events, f, _, player := joinedFake(t)
	h.lookupSteps = 1
	h.finds(t, "mdns")
	h.finds(t, "upnp", player)
	h.handle(command{Cmd: "play", Path: song(t, "a.mp3").Source}, c)
	events.has(t, `"code":"deviceNotFound"`)
	if did := f.did(); len(did) > 0 {
		t.Errorf("the device did %v", did)
	}
}
