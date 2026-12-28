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
	for _, d := range h.found["mdns"] {
		h.devices[d.ID] = d
		chromecasts[d.Host] = chromecasts[d.Host] || d.has("chromecast")
	}
	for _, d := range h.found["upnp"] {
		// A TV with both plays everything over Chromecast.
		if d.Protocol == "sonos" || !chromecasts[d.Host] {
			h.devices[d.ID] = d
		}
	}
	keep := func(s activeSession) {
		id := s.deviceID()
		if d, ok := was[id]; ok && h.devices[id].ID == "" {
			h.devices[id] = d
		}
	}
	if h.sess != nil {
		keep(h.sess)
	}
	if h.running != nil {
		keep(h.running)
	}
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
