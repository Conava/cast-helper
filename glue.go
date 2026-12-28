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
	chromecasts := map[string]bool{}
	airplays, renderers := map[string][]string{}, map[string]int{} // by address
	for _, d := range h.found["mdns"] {
		h.devices[d.ID] = d
		chromecasts[d.Host] = chromecasts[d.Host] || d.has("chromecast")
		if !d.has("chromecast") {
			airplays[d.Host] = append(airplays[d.Host], d.ID)
		}
	}
	for _, d := range h.found["upnp"] {
		if d.Protocol == "dlna" {
			renderers[d.Host]++
		}
	}
	for _, d := range h.found["upnp"] {
		switch {
		case d.Protocol == "sonos":
		case chromecasts[d.Host]: // a TV with both plays everything over Chromecast
			continue
		default:
			d = h.joinAirplayLocked(d, airplays[d.Host], renderers[d.Host] == 1)
		}
		h.devices[d.ID] = d
	}
	keep := func(s activeSession) {
		id := s.deviceID()
		old, ok := byID(was, id)
		if !ok {
			return
		}
		now, listed := byID(h.devices, id)
		if !listed && old.twin != "" {
			now, listed = byID(h.devices, old.twin)
		}
		if !listed {
			h.devices[old.ID] = old
			return
		}
		if _, waits := s.(*pendingSession); waits {
			return
		}
		// The other half of a TV was found or lost during its cast.
		delete(h.devices, now.ID)
		if now.ID != id {
			now.ID, now.twin = id, now.ID
		}
		_, apart := h.devices[old.twin]
		if !apart && !now.has("chromecast") && !old.has("chromecast") && now.Host == old.Host {
			if now.upnp == nil {
				now.upnp = old.upnp
			}
			now.AirplayPort = cmp.Or(now.AirplayPort, old.AirplayPort)
			now.twin = cmp.Or(now.twin, old.twin)
			now.nameProtocols()
		}
		h.devices[id] = now
	}
	if h.sess != nil {
		keep(h.sess)
	}
	if h.running != nil {
		keep(h.running.activeSession)
	}
}

// joinAirplayLocked makes one device of a DLNA renderer and the AirPlay entry
// at its address: a TV without Chromecast. With several of a kind there, such as
// on a bridge or a computer, nothing says which belong together. The TV keeps
// its AirPlay id, also while only its renderer is found, as clients remember it.
func (h *helper) joinAirplayLocked(d device, airplays []string, alone bool) device {
	if alone && len(airplays) == 1 {
		tv := h.devices[airplays[0]]
		h.twins[tv.ID] = device{ID: d.ID, Name: tv.Name, Model: tv.Model}
		tv.upnp, tv.twin = d.upnp, d.ID
		tv.nameProtocols()
		return tv
	}
	for id, twin := range h.twins {
		if twin.ID != d.ID {
			continue
		}
		if _, elsewhere := h.devices[id]; elsewhere || !alone || len(airplays) > 0 {
			delete(h.twins, id)
			continue
		}
		d.ID, d.twin, d.Name, d.Model = id, d.ID, twin.Name, twin.Model
		return d
	}
	return d
}

// nameProtocols is for a device without Chromecast.
func (d *device) nameProtocols() {
	d.Protocols = nil
	if d.AirplayPort != 0 {
		d.Protocol, d.Protocols = "airplay", []string{"airplay"}
	}
	if d.upnp != nil {
		d.Protocol, d.Protocols = "dlna", append(d.Protocols, "dlna")
	}
}

// byID finds a device by its id, or by the one its other half has alone.
func byID(devices map[string]device, id string) (device, bool) {
	if d, ok := devices[id]; ok {
		return d, true
	}
	for _, d := range devices {
		if id != "" && d.twin == id {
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
