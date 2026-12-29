package main

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A speaker group is advertised at its leader's address on another port.
func TestMergeDevicesKeepsGroupsApartFromTheirSpeaker(t *testing.T) {
	speaker := Device{ID: "chromecast:speaker", Name: "Kitchen", Model: "Nest Audio", Protocol: "chromecast", Addr: "10.0.0.5", Port: 8009}
	group := Device{ID: "chromecast:group", Name: "Downstairs", Model: "Google Cast Group", Protocol: "chromecast", Addr: "10.0.0.5", Port: 32187}
	air := Device{ID: "airplay:aa", Name: "Kitchen", Protocol: "airplay", Addr: "10.0.0.5", Port: 7000}

	wantSpeaker := device{ID: speaker.ID, Name: "Kitchen", Model: "Nest Audio", Protocol: "chromecast",
		Protocols: []string{"airplay", "chromecast"}, Host: "10.0.0.5", Port: 8009, AirplayPort: 7000, also: []string{air.ID}}
	wantGroup := device{ID: group.ID, Name: "Downstairs", Model: "Google Cast Group", Protocol: "chromecast",
		Protocols: []string{"chromecast"}, Host: "10.0.0.5", Port: 32187}
	wantAir := device{ID: air.ID, Name: "Kitchen", Protocol: "airplay",
		Protocols: []string{"airplay"}, Host: "10.0.0.5", AirplayPort: 7000}

	for name, c := range map[string]struct {
		found []Device
		want  []device
	}{
		"speaker with its group":             {[]Device{speaker, group, air}, []device{wantGroup, wantSpeaker}},
		"group alone takes no AirPlay entry": {[]Device{group, air}, []device{wantAir, wantGroup}},
	} {
		found := map[string]Device{}
		for _, d := range c.found {
			found[d.ID] = d
		}
		for range 50 { // map order varies from call to call
			got := mergeDevices(found)
			slices.SortFunc(got, func(a, b device) int { return strings.Compare(a.ID, b.ID) })
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("%s: got %+v, want %+v", name, got, c.want)
			}
		}
	}
}
