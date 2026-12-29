package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"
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

	// So it is when that is only found while the AirPlay half is gone for a moment.
	h.finds(t, "mdns")
	h.finds(t, "mdns", air)
	if got := h.lists(); got != joinedTV {
		t.Errorf("after a moment without AirPlay: %s", got)
	}

	// Another renderer at the address: nothing says any more which one is the TV.
	h.sess = queue(h, h.devices["airplay:tv"])
	h.finds(t, "upnp", player, rendererPart("other", tvAddr))
	if got, want := h.lists(), `airplay:tv airplay airplay "[LG] tv"; dlna:other dlna dlna "Renderer other"; dlna:tv dlna dlna "Renderer tv"`; got != want {
		t.Errorf("with a second player: %s, want %s", got, want)
	}
}

func sonosPart(id, host string) device {
	d := rendererPart(id, host)
	d.ID, d.Protocol, d.Protocols = "sonos:"+id, "sonos", []string{"sonos"}
	return d
}

func chromecastPart(host string) device {
	return device{ID: "chromecast:c", Name: "Cast", Protocol: "chromecast", Protocols: []string{"chromecast"}, Host: host, Port: 8009}
}

// merged is what a search over Avahi that finds these makes of them.
func merged(parts ...device) []device {
	found := map[string]Device{}
	for _, d := range parts {
		found[d.ID] = Device{ID: d.ID, Name: d.Name, Model: d.Model, Protocol: d.Protocol, Addr: d.Host, Port: uint16(cmp.Or(d.Port, d.AirplayPort))}
	}
	return mergeDevices(found)
}

func queueOn(h *helper, id string) activeSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sess = newMediaSession(h, h.devices[id], asSources("/a.mp3"), 0, queueOptions{})
	return h.sess
}

func TestOtherDevicesStayAsTheyAreDuringTheirCast(t *testing.T) {
	h := newHelper()
	const speaker = `sonos:k sonos sonos "Renderer k"`
	h.finds(t, "upnp", sonosPart("k", tvAddr))
	queueOn(h, "sonos:k")
	h.finds(t, "upnp", sonosPart("k", tvAddr))
	if got := h.lists(); got != speaker {
		t.Errorf("got %s, want %s", got, speaker)
	}

	// A TV whose Chromecast entry is found during a cast that began without it.
	for _, id := range []string{"airplay:tv", "dlna:tv"} {
		h = newHelper()
		air, player := airplayPart("tv", tvAddr), rendererPart("tv", tvAddr)
		if id == "airplay:tv" {
			h.finds(t, "mdns", air)
		}
		h.finds(t, "upnp", player)
		s := queueOn(h, id)
		both := chromecastPart(tvAddr)
		both.AirplayPort, both.Protocols, both.also = 7000, []string{"airplay", "chromecast"}, []string{"airplay:tv"}
		h.finds(t, "mdns", both)
		if got, want := h.lists(), id+` chromecast airplay+chromecast "Cast"`; got != want {
			t.Errorf("Chromecast found during a cast to %s: %s, want %s", id, got, want)
		}
		h.endSession(s, "", nil)
		if got, want := h.lists(), `chromecast:c chromecast airplay+chromecast "Cast"`; got != want {
			t.Errorf("after a cast to %s: %s, want %s", id, got, want)
		}
		if d, _ := byID(h.devices, id); d.ID != "chromecast:c" {
			t.Errorf("%s leads to %q", id, d.ID)
		}
	}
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

// Home routers give an address to another device once its last one was off.
func TestAnotherDeviceAtTheAddressOfATV(t *testing.T) {
	closed := func(h *helper) {
		h.mu.Lock()
		h.found = nil
		h.mergeFoundLocked()
		h.mu.Unlock()
	}
	expect := func(h *helper, what, want string) {
		t.Helper()
		if got := h.lists(); got != want {
			t.Errorf("%s: %s, want %s", what, got, want)
		}
	}
	// The receiver was switched off a moment ago, and an Apple TV has its address.
	h := newHelper()
	h.finds(t, "upnp", rendererPart("r", tvAddr))
	h.finds(t, "mdns", airplayPart("apple", tvAddr))
	closed(h)
	h.finds(t, "upnp", rendererPart("r", "10.0.0.8"))
	expect(h, "the receiver is back at another address", `dlna:r dlna dlna "Renderer r"`)
	h.finds(t, "upnp", rendererPart("r", "10.0.0.8"), rendererPart("q", tvAddr))
	expect(h, "another receiver is at the old address", `dlna:q dlna dlna "Renderer q"; dlna:r dlna dlna "Renderer r"`)

	// Two AirPlay entries were at the address of the receiver one after the other.
	h = newHelper()
	h.finds(t, "upnp", rendererPart("r", tvAddr))
	h.finds(t, "mdns", airplayPart("a", tvAddr))
	h.finds(t, "mdns", airplayPart("b", tvAddr))
	h.finds(t, "mdns")
	expect(h, "only the last one counts", `airplay:b dlna dlna "[LG] b"`)

	// During a cast the renderer turns out to be that of another TV.
	h = newHelper()
	h.finds(t, "mdns", airplayPart("a", tvAddr))
	h.finds(t, "upnp", rendererPart("r", tvAddr))
	queueOn(h, "airplay:a")
	h.finds(t, "mdns", airplayPart("b", tvAddr))
	expect(h, "another TV during a cast", `airplay:a dlna airplay+dlna "[LG] a"; airplay:b dlna airplay+dlna "[LG] b"`)
	if d, _ := byID(h.devices, "dlna:r"); d.ID != "airplay:b" {
		t.Errorf("the renderer is that of %s", d.ID)
	}
}

// Its AirPlay and DLNA were found before its Chromecast once, so they are a
// remembered pair.
func TestATVWithChromecastKeepsItsID(t *testing.T) {
	cast, air, player := chromecastPart(tvAddr), airplayPart("tv", tvAddr), rendererPart("tv", tvAddr)
	second := airplayPart("zz", tvAddr) // such as an app on the TV
	for name, c := range map[string]struct {
		mdns, upnp []device
		want       string
		ids        []string
	}{
		"all three": {merged(cast, air), []device{player},
			`chromecast:c chromecast airplay+chromecast "Cast"`, []string{"chromecast:c", "airplay:tv", "dlna:tv"}},
		"without AirPlay": {merged(cast), []device{player},
			`chromecast:c chromecast chromecast "Cast"`, []string{"chromecast:c", "dlna:tv"}},
		"without DLNA, with a second AirPlay receiver": {merged(cast, air, second), nil,
			`airplay:zz airplay airplay "[LG] zz"; chromecast:c chromecast airplay+chromecast "Cast"`, []string{"chromecast:c", "airplay:tv"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHelper()
			h.finds(t, "upnp", player)
			h.finds(t, "mdns", merged(air)...)
			h.finds(t, "mdns", merged(cast, air)...)
			h.finds(t, "upnp", c.upnp...)
			h.finds(t, "mdns", c.mdns...)
			if got := h.lists(); got != c.want {
				t.Errorf("got %s, want %s", got, c.want)
			}
			for _, id := range c.ids {
				if d, _ := byID(h.devices, id); d.ID != "chromecast:c" {
					t.Errorf("%s leads to %q", id, d.ID)
				}
			}
		})
	}
}

// The cast keeps its device in the list, and what is left of the TV is no second one.
func TestATVThatLosesChromecastDuringItsCastIsListedOnce(t *testing.T) {
	cast, air, player := chromecastPart(tvAddr), airplayPart("tv", tvAddr), rendererPart("tv", tvAddr)
	const tv = `chromecast:c chromecast airplay+chromecast "Cast"`
	for name, left := range map[string]struct{ mdns, upnp []device }{
		"AirPlay and DLNA are left": {merged(air), []device{player}},
		"AirPlay is left":           {merged(air), nil},
		"DLNA is left":              {nil, []device{player}},
	} {
		h := newHelper()
		h.finds(t, "upnp", player)
		h.finds(t, "mdns", merged(cast, air)...)
		s := queueOn(h, "chromecast:c")
		h.finds(t, "mdns", left.mdns...)
		h.finds(t, "upnp", left.upnp...)
		if got := h.lists(); got != tv {
			t.Errorf("%s: %s, want %s", name, got, tv)
		}
		for _, id := range []string{"airplay:tv", "dlna:tv"} {
			if d, _ := byID(h.devices, id); d.ID != "chromecast:c" {
				t.Errorf("%s: %s leads to %q", name, id, d.ID)
			}
		}
		h.finds(t, "mdns", merged(cast, air)...)
		if got := h.lists(); got != tv {
			t.Errorf("%s, then all: %s, want %s", name, got, tv)
		}
		h.finds(t, "mdns", left.mdns...)
		h.endSession(s, "", nil)
		if got := h.lists(); strings.Contains(got, "chromecast") {
			t.Errorf("%s, after the cast: %s", name, got)
		}
	}

	// The cast began before Chromecast was found, and then AirPlay is lost.
	h := newHelper()
	h.finds(t, "mdns", merged(air)...)
	queueOn(h, "airplay:tv")
	h.finds(t, "mdns", merged(cast, air)...)
	h.finds(t, "mdns", merged(cast)...)
	if got, want := h.lists(), `airplay:tv chromecast airplay+chromecast "Cast"`; got != want {
		t.Errorf("a cast to its AirPlay id: %s, want %s", got, want)
	}

	// Another device at the address, and the AirPlay half at another address.
	for name, other := range map[string]device{
		`airplay:other airplay airplay "[LG] other"`: airplayPart("other", tvAddr),
		`airplay:tv airplay airplay "[LG] tv"`:       airplayPart("tv", "10.0.0.7"),
	} {
		h := newHelper()
		h.finds(t, "mdns", merged(cast, air)...)
		queueOn(h, "chromecast:c")
		h.finds(t, "mdns", merged(other)...)
		if got, want := h.lists(), name+"; "+tv; got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}

func TestARendererBelongsToOneTV(t *testing.T) {
	h := newHelper()
	h.finds(t, "upnp", rendererPart("r", tvAddr))
	h.finds(t, "mdns", airplayPart("a", tvAddr))
	h.finds(t, "mdns", airplayPart("b", tvAddr))
	h.finds(t, "upnp")
	h.finds(t, "mdns", airplayPart("a", tvAddr))
	if d, ok := byID(h.devices, "dlna:r"); ok {
		t.Errorf("the renderer of b leads to %s", d.ID)
	}
}

func TestACastThatWaitsUnderTheOtherIDOfATV(t *testing.T) {
	for _, ending := range []bool{false, true} { // whether the last cast to the TV is still ending
		h := newHelper()
		h.finds(t, "mdns", airplayPart("tv", tvAddr))
		h.finds(t, "upnp", rendererPart("tv", tvAddr))
		if ending {
			h.running = &runningCast{queueOn(h, "airplay:tv"), owner{}, make(chan struct{})}
		}
		h.mu.Lock()
		h.reserveLocked("dlna:tv", func(device) activeSession { return nil })
		h.mu.Unlock()
		h.finds(t, "upnp")
		for range 2 {
			h.finds(t, "mdns", airplayPart("tv", "10.0.0.7"))
			for _, id := range []string{"airplay:tv", "dlna:tv"} {
				if d, _ := byID(h.devices, id); d.ID != "airplay:tv" || d.Host != "10.0.0.7" || d.upnp != nil {
					t.Errorf("last cast ending %v: %s leads to %q at %s, with DLNA: %v", ending, id, d.ID, d.Host, d.upnp != nil)
				}
			}
		}
	}
}

func TestTheRendererIDOfATVWithoutDLNA(t *testing.T) {
	h := newHelper()
	h.finds(t, "mdns", airplayPart("tv", tvAddr))
	h.finds(t, "upnp", rendererPart("tv", tvAddr))
	h.finds(t, "upnp")
	if d, _ := byID(h.devices, "dlna:tv"); d.ID != "airplay:tv" || d.upnp != nil {
		t.Errorf("leads to %+v", d)
	}
	h.finds(t, "upnp", rendererPart("other", tvAddr), rendererPart("third", tvAddr))
	if d, ok := byID(h.devices, "dlna:tv"); ok {
		t.Errorf("leads to %q, with other renderers at its address", d.ID)
	}
}

func TestPairsAreLimited(t *testing.T) {
	h := newHelper()
	for i := range 3 * maxPairs {
		host := fmt.Sprintf("10.0.%d.%d", i/200, i%200+1)
		h.finds(t, "mdns", airplayPart(fmt.Sprint(i), host))
		h.finds(t, "upnp", rendererPart(fmt.Sprint(i), host))
	}
	if n := len(h.pairs); n != maxPairs || h.pairs[n-1].renderer != fmt.Sprintf("dlna:%d", 3*maxPairs-1) {
		t.Errorf("%d pairs", n)
	}
}

// Whatever is found, lost or moves to another address, and in whatever order,
// every id leads to one device, and the list doesn't depend on chance.
func TestTheListAfterRandomFinds(t *testing.T) {
	hosts := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	for seed := range int64(1500) {
		r := rand.New(rand.NewSource(seed))
		h := newHelper()
		var trail []string
		var cast activeSession
		tv := hosts[0] // has all three
		some := func(ids []string, part func(id, host string) device) (l []device) {
			for _, id := range ids {
				if r.Intn(3) > 0 {
					l = append(l, part(id, hosts[r.Intn(3)]))
				}
			}
			return l
		}
		for range 14 {
			switch k := r.Intn(8); {
			case k < 4:
				l := some([]string{"x", "y"}, airplayPart)
				if r.Intn(5) == 0 {
					tv = hosts[r.Intn(3)]
				}
				if r.Intn(3) == 0 {
					l = append(l, chromecastPart(tv))
				}
				if r.Intn(2) == 0 {
					l = append(l, airplayPart("c", tv))
				}
				h.finds(t, "mdns", merged(l...)...)
			case k < 7:
				l := append(some([]string{"r", "s"}, rendererPart), some([]string{"k"}, sonosPart)...)
				if r.Intn(2) == 0 {
					l = append(l, rendererPart("c", tv))
				}
				h.finds(t, "upnp", l...)
			case cast != nil:
				if h.running != nil {
					h.endSession(h.running.activeSession, "", nil)
				}
				h.endSession(cast, "", nil)
				cast = nil
			case len(h.devices) > 0:
				ids := slices.Sorted(maps.Keys(h.devices))
				id := ids[r.Intn(len(ids))]
				if r.Intn(3) > 0 {
					cast = queueOn(h, id)
					break
				}
				ids = append(slices.Clone(h.devices[id].also), id)
				h.mu.Lock()
				if r.Intn(2) == 0 { // the last cast is still ending
					last := slices.Sorted(maps.Keys(h.devices))
					s := newMediaSession(h, h.devices[last[r.Intn(len(last))]], asSources("/a.mp3"), 0, queueOptions{})
					h.running = &runningCast{s, owner{}, make(chan struct{})}
				}
				cast = h.reserveLocked(ids[r.Intn(len(ids))], func(device) activeSession { return nil })
				h.mu.Unlock()
			}
			list := h.lists()
			trail = append(trail, list)
			fail := func(format string, args ...any) {
				t.Fatalf("seed %d: %s\n%s", seed, fmt.Sprintf(format, args...), strings.Join(trail, "\n"))
			}
			leads := map[string]string{}
			for id, d := range h.devices {
				for _, known := range append([]string{id}, d.also...) {
					if other, twice := leads[known]; twice || id != d.ID {
						fail("%s leads to %s and %s", known, id, other)
					}
					leads[known] = id
				}
				if d.upnp != nil && d.upnp.host != d.Host {
					fail("the halves of %s are at two addresses", id)
				}
				if cast == nil && d.has("chromecast") != strings.HasPrefix(id, "chromecast:") {
					fail("%s is listed with %v", id, d.Protocols)
				}
				if d.Protocol == "sonos" != strings.HasPrefix(id, "sonos:") {
					fail("%s has the protocol %s", id, d.Protocol)
				}
			}
			for _, f := range h.found["mdns"] {
				for _, id := range append([]string{f.ID}, f.also...) {
					if leads[id] == "" {
						fail("%s leads nowhere", id)
					}
				}
			}
			for _, f := range h.found["upnp"] {
				hidden := slices.ContainsFunc(h.found["mdns"], func(c device) bool { return c.Host == f.Host && c.has("chromecast") })
				if leads[f.ID] == "" && !hidden {
					fail("%s leads nowhere", f.ID)
				}
			}
			if cast != nil && leads[cast.deviceID()] == "" {
				fail("the device of the cast is missing")
			}
			for range 3 {
				h.mu.Lock()
				h.mergeFoundLocked()
				h.mu.Unlock()
				if again := h.lists(); again != list {
					fail("the same finds make another list: %s", again)
				}
			}
		}
	}
}

// alone makes a device one that was listed for long without another half.
func (h *helper) alone(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.devices[id]
	d.seen = time.Now().AddDate(-1, 0, 0)
	h.devices[id] = d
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
			if s := states(events); s[0] != id || !slices.Equal(slices.Compact(s), slices.Compact([]string{id, "airplay:tv"})) {
				t.Errorf("sessions on %v, want the id that was asked for first", s)
			}
			if d := h.current().deviceID(); d != "airplay:tv" || len(events.errors()) > 0 {
				t.Errorf("plays on %q, errors %v", d, events.errors())
			}
		})
	}
}

// states are the devices of the sessions that clients were told of.
func states(events *testEvents) (ids []string) {
	events.mu.Lock()
	defer events.mu.Unlock()
	for line := range strings.Lines(events.b.String()) {
		var e struct{ Session struct{ Device string } }
		if json.Unmarshal([]byte(line), &e) == nil && e.Session.Device != "" {
			ids = append(ids, e.Session.Device)
		}
	}
	return ids
}

func TestAStartWaitsForTheHalfItNeeds(t *testing.T) {
	t.Run("not when there has been none for long", func(t *testing.T) {
		h, c, events, _, air, player := joinedFake(t)
		h.lookupSteps = 1 << 20
		h.alone("airplay:tv")
		h.finds(t, "mdns", air) // found again, which doesn't make it new
		h.handle(command{Cmd: "play", Device: "airplay:tv", Path: song(t, "a.mp3").Source}, c)
		events.has(t, `"code":"airplayNoMedia"`)
		eventually(t, "the end of it", func() bool { return h.current() == nil })
		h.finds(t, "mdns")
		h.finds(t, "upnp", player)
		h.alone("dlna:Study")
		h.handle(command{Cmd: "start", Device: "dlna:Study"}, c)
		events.has(t, `"code":"launchRefused"`)
	})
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
		events.has(t, `"feature":"airplay"`) // without another search, which would find nothing here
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
		events.has(t, `"feature":"airplay"`)
	})
	t.Run("a mirror to a renderer that was just found", func(t *testing.T) {
		h, c, events, _, air, player := joinedFake(t)
		h.finds(t, "mdns")
		h.finds(t, "upnp", player)
		s := mirror(h)
		h.handle(command{Cmd: "move", Device: "dlna:Study"}, c)
		if early(func() bool { return toldToStop(s) || slices.Contains(events.errors(), "launchRefused") }) {
			t.Fatalf("decided before AirPlay was found: %v", events.errors())
		}
		h.finds(t, "mdns", air)
		events.has(t, `"feature":"airplay"`)
		if s := states(events); !slices.Contains(s, "dlna:Study") {
			t.Errorf("sessions on %v, without the id that was asked for", s)
		}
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
