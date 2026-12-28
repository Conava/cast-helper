package main

import (
	"cmp"
	"context"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
)

// discover reports the full device list on every change until ctx ends.
func discover(ctx context.Context, onChange func(devs []device, noCast []string)) error {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return err
	}
	defer conn.Close()
	d, err := StartDiscovery(conn)
	if err != nil {
		return err
	}
	defer d.Stop()
	found := map[string]Device{}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-d.Errors:
			log.Printf("discovery: %v", err)
		case e := <-d.Events:
			if e.Added {
				found[e.Device.ID] = e.Device
			} else {
				delete(found, e.Device.ID)
			}
			onChange(mergeDevices(found), tvsWithoutCast(found))
		}
	}
}

// mergeDevices adds a device's AirPlay entry, which avahi reports separately,
// to its Chromecast entry at the same address. Every other entry is a device of
// its own: speaker groups and stereo pairs share their leader's address.
func mergeDevices(found map[string]Device) []device {
	// Lowest port first, so that a speaker (8009) is picked over a group.
	entries := slices.SortedFunc(maps.Values(found), func(a, b Device) int {
		return cmp.Or(cmp.Compare(a.Port, b.Port), strings.Compare(a.ID, b.ID))
	})
	list := []device{}
	castAt := map[string]int{} // address -> index of the entry AirPlay joins
	for _, f := range entries {
		if f.Protocol != "chromecast" {
			continue
		}
		if _, ok := castAt[f.Addr]; !ok && f.Model != "Google Cast Group" {
			castAt[f.Addr] = len(list)
		}
		list = append(list, device{ID: f.ID, Name: f.Name, Model: f.Model, Protocol: f.Protocol,
			Protocols: []string{f.Protocol}, Host: f.Addr, Port: int(f.Port)})
	}
	for _, f := range entries {
		if f.Protocol != "airplay" {
			continue
		}
		if i, ok := castAt[f.Addr]; ok && list[i].AirplayPort == 0 {
			list[i].AirplayPort = int(f.Port)
			list[i].Protocols = []string{"airplay", "chromecast"}
			list[i].also = []string{f.ID}
			continue
		}
		list = append(list, device{ID: f.ID, Name: f.Name, Model: f.Model, Protocol: f.Protocol,
			Protocols: []string{f.Protocol}, Host: f.Addr, AirplayPort: int(f.Port)})
	}
	return list
}

// setFound replaces the devices one kind of discovery found, until ctx ends.
func (h *helper) setFound(ctx context.Context, how string, devs []device, noCast []string) {
	h.mu.Lock()
	if ctx.Err() != nil {
		h.mu.Unlock()
		return
	}
	if how == "mdns" {
		h.noCast = noCast
	}
	if h.found == nil {
		h.found = map[string][]device{}
	}
	h.found[how] = devs
	h.mergeFoundLocked()
	h.mu.Unlock()
	h.emitState()
}

// mergeFoundLocked lists what the searches found, and always the device that
// is cast to, also while its cast ends: the next one may go there again.
func (h *helper) mergeFoundLocked() {
	was := h.devices
	h.devices = map[string]device{}
	casts, airplays, renderers := map[string][]device{}, map[string][]device{}, map[string][]device{} // by address
	for _, d := range h.found["mdns"] {
		h.devices[d.ID] = d
		if d.has("chromecast") {
			casts[d.Host] = append(casts[d.Host], d)
		} else {
			airplays[d.Host] = append(airplays[d.Host], d)
		}
	}
	for _, d := range h.found["upnp"] {
		h.devices[d.ID] = d
		if d.Protocol == "dlna" {
			renderers[d.Host] = append(renderers[d.Host], d)
		}
	}
	for host, r := range renderers {
		if len(casts[host]) > 0 {
			h.hideLocked(r, casts[host])
		} else if len(r) == 1 && len(airplays[host]) == 1 {
			h.joinLocked(airplays[host][0], r[0])
		}
	}
	h.recallPairsLocked(airplays, renderers)
	if h.sess != nil {
		h.keepLocked(h.sess, was)
	}
	if h.running != nil {
		h.keepLocked(h.running.activeSession, was)
	}
	for id, d := range h.devices {
		if d.seen.IsZero() {
			d.seen = time.Now()
			for _, known := range append([]string{id}, d.also...) {
				if o, ok := byID(was, known); ok && o.seen.Before(d.seen) {
					d.seen = o.seen
				}
			}
			h.devices[id] = d
		}
	}
}

// hideLocked leaves out the renderers of a TV with Chromecast, which plays
// everything over that.
func (h *helper) hideLocked(renderers, casts []device) {
	for _, r := range renderers {
		delete(h.devices, r.ID)
	}
	casts = slices.DeleteFunc(slices.Clone(casts), func(d device) bool { return d.Model == "Google Cast Group" })
	if len(renderers) == 1 && len(casts) == 1 {
		tv := casts[0]
		tv.also = append(slices.Clone(tv.also), renderers[0].ID)
		h.devices[tv.ID] = tv
	}
}

// tvPair is the AirPlay entry and the DLNA renderer of a TV without Chromecast.
// They belong together when there is exactly one of each at an address: on a
// bridge or a computer with several, nothing says which do. While only one is
// found, it still stands for the TV as long as it is alone at that address and
// the other isn't found anywhere else. So the TV keeps the AirPlay id that
// clients remember, and another device that gets its address later doesn't.
type tvPair struct{ airplay, renderer, host, name, model string }

// maxPairs is far more than there are TVs in a home.
const maxPairs = 100

func (h *helper) joinLocked(tv, renderer device) {
	h.pairs = slices.DeleteFunc(h.pairs, func(p tvPair) bool { return p.airplay == tv.ID || p.renderer == renderer.ID })
	h.pairs = append(h.pairs, tvPair{tv.ID, renderer.ID, tv.Host, tv.Name, tv.Model})
	h.pairs = h.pairs[max(0, len(h.pairs)-maxPairs):]
	delete(h.devices, renderer.ID)
	tv.upnp, tv.also = renderer.upnp, []string{renderer.ID}
	tv.nameProtocols()
	h.devices[tv.ID] = tv
}

func (h *helper) recallPairsLocked(airplays, renderers map[string][]device) {
	h.pairs = slices.DeleteFunc(h.pairs, func(p tvPair) bool {
		tv, hasTV := byID(h.devices, p.airplay)
		r, hasRenderer := byID(h.devices, p.renderer)
		switch {
		case hasTV && hasRenderer:
			return tv.ID != r.ID // found apart, so they aren't one
		// Only by their own ids: a TV with Chromecast can have them as others.
		case tv.ID == p.airplay && tv.Host == p.host && len(airplays[p.host]) == 1 && len(renderers[p.host]) == 0:
			tv.also = []string{p.renderer}
			h.devices[tv.ID] = tv
		case r.ID == p.renderer && r.Host == p.host && len(renderers[p.host]) == 1 && len(airplays[p.host]) == 0:
			delete(h.devices, r.ID)
			r.ID, r.also, r.Name, r.Model = p.airplay, []string{p.renderer}, p.name, p.model
			h.devices[r.ID] = r
		}
		return false
	})
}

// keepLocked keeps the device of a cast as it was in the list: under the id of
// the cast, and with both halves of a TV when a search has lost one.
func (h *helper) keepLocked(s activeSession, was map[string]device) {
	id := s.deviceID()
	old, ok := byID(was, id)
	if !ok {
		return
	}
	now, listed := byID(h.devices, id)
	if !listed {
		if tv, ok := byID(h.devices, old.ID); ok { // a cast waits under an id that isn't found any more
			tv.also = append(slices.Clone(tv.also), id)
			h.devices[tv.ID] = tv
			return
		}
		old.also = slices.Clone(old.also)
		if old.has("chromecast") { // what is left of the TV would be a second device
			for _, other := range old.also {
				if tv, ok := h.devices[other]; ok && tv.Host == old.Host {
					delete(h.devices, other)
					old.also = append(old.also, tv.also...)
				}
			}
			slices.Sort(old.also)
			old.also = slices.Compact(old.also)
		}
		old.also = slices.DeleteFunc(old.also, func(id string) bool { _, ok := byID(h.devices, id); return ok })
		h.devices[old.ID] = old
		return
	}
	if _, waits := s.(*pendingSession); waits {
		return // it asked for one of the ids, and its cast takes the one listed
	}
	delete(h.devices, now.ID)
	if now.ID != id {
		also := slices.DeleteFunc(slices.Clone(now.also), func(o string) bool { return o == id })
		now.ID, now.also = id, append(also, now.ID)
	}
	if now.isHalf() && now.Host == old.Host && len(old.also) == 1 && now.goesBy(old.ID) && now.goesBy(old.also[0]) {
		if now.upnp == nil {
			now.upnp = old.upnp
		}
		now.AirplayPort = cmp.Or(now.AirplayPort, old.AirplayPort)
		now.nameProtocols()
	}
	h.devices[id] = now
}

// nameProtocols is for a TV without Chromecast.
func (d *device) nameProtocols() {
	d.Protocols = nil
	if d.AirplayPort != 0 {
		d.Protocol, d.Protocols = "airplay", []string{"airplay"}
	}
	if d.upnp != nil {
		d.Protocol, d.Protocols = "dlna", append(d.Protocols, "dlna")
	}
}

func (d device) goesBy(id string) bool {
	return id != "" && (d.ID == id || slices.Contains(d.also, id))
}

// byID finds a device by any of its ids.
func byID(devices map[string]device, id string) (device, bool) {
	if d, ok := devices[id]; ok {
		return d, true
	}
	for _, d := range devices {
		if d.goesBy(id) {
			return d, true
		}
	}
	return device{}, false
}

// tvsWithoutCast names the Android TVs on the network that advertise neither
// Cast nor AirPlay, so they can't show up as devices.
func tvsWithoutCast(found map[string]Device) []string {
	casts := map[string]bool{}
	for _, f := range found {
		if f.Protocol != "androidtv" {
			casts[f.Addr] = true
		}
	}
	names := []string{}
	for _, f := range found {
		if f.Protocol == "androidtv" && !casts[f.Addr] {
			names = append(names, f.Name)
		}
	}
	slices.Sort(names)
	return names
}

// debug turns on per-message and per-request logging, for troubleshooting:
// the debug command, CAST_DEBUG=1 in the shell's environment, or a development
// build with -ldflags "-X main.debugBuild=1".
var debugBuild string

var debug atomic.Bool

func init() { debug.Store(os.Getenv("CAST_DEBUG") != "" || debugBuild != "") }

func debugf(format string, args ...any) {
	if debug.Load() {
		log.Printf(format, args...)
	}
}
