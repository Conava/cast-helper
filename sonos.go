package main

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Sonos speakers are UPnP renderers with groups on top: the coordinator of a
// group plays, the others follow it. Playback commands only work on the
// coordinator, and it also takes the volume of the whole group.

type sonosGroup struct {
	coordinator string // the id of its description
	name        string
	speakers    int
}

// readGroup asks a speaker which group it is in, nil when that can't be told.
// Each speaker is only believed about its own group, so that one can't rename
// or hide another.
func readGroup(ctx context.Context, d *upnpDevice) *sonosGroup {
	topology, ok := d.services[svcTopology]
	if !ok {
		return nil
	}
	answer, err := topology.call(ctx, "GetZoneGroupState")
	if err != nil {
		debugf("renderers: groups of %s: %v", d.host, err)
		return nil
	}
	return parseGroup([]byte(answer["ZoneGroupState"]), d.id)
}

type zoneGroup struct {
	Coordinator string `xml:"Coordinator,attr"`
	Members     []struct {
		UUID      string `xml:"UUID,attr"`
		Name      string `xml:"ZoneName,attr"`
		Invisible string `xml:"Invisible,attr"`
	} `xml:"ZoneGroupMember"`
}

func parseGroup(data []byte, id string) *sonosGroup {
	var state struct {
		Groups []zoneGroup `xml:"ZoneGroups>ZoneGroup"`
		Older  []zoneGroup `xml:"ZoneGroup"` // the list itself is the root before S2
	}
	if err := decodeXML(data, &state); err != nil {
		return nil
	}
	for _, z := range append(state.Groups, state.Older...) {
		g := &sonosGroup{coordinator: z.Coordinator}
		var names []string
		member := false
		for _, m := range z.Members {
			member = member || m.UUID == id
			// The second speaker of a stereo pair and a subwoofer are
			// invisible, they share the room of a visible one.
			name := cleanText(m.Name)
			if m.Invisible == "1" || name == "" {
				continue
			}
			g.speakers++
			switch {
			case slices.Contains(names, name):
			case m.UUID == z.Coordinator:
				names = slices.Insert(names, 0, name)
			default:
				names = append(names, name)
			}
		}
		if member && len(names) > 0 {
			g.name = cleanText(strings.Join(names, " + "))
			return g
		}
	}
	return nil
}

// groupVolume is the volume of a group of Sonos speakers, 0 to 100.
type groupVolume struct {
	upnpService
	changed time.Time
}

func (v *groupVolume) get(ctx context.Context) (int, error) {
	answer, err := v.call(ctx, "GetGroupVolume", "InstanceID", "0")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(answer["CurrentVolume"]))
}

func (v *groupVolume) set(ctx context.Context, level int) error {
	// The speakers keep their balance as it was at the last snapshot. One per
	// drag of a slider, since passing 0 would make them all equal.
	if time.Since(v.changed) > 10*time.Second {
		if _, err := v.call(ctx, "SnapshotGroupVolume", "InstanceID", "0"); err != nil {
			return err
		}
	}
	v.changed = time.Now()
	_, err := v.call(ctx, "SetGroupVolume", "InstanceID", "0", "DesiredVolume", strconv.Itoa(level))
	return err
}
