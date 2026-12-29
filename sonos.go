package main

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Sonos speakers are UPnP renderers with groups on top: the coordinator of a
// group plays, the others follow it. Playback commands only work on the
// coordinator, and it also takes the volume of the whole group.

type sonosGroup struct {
	coordinator string // the id of its description, empty for a speaker that isn't listed
	name        string
	speakers    int  // 0 when it isn't known
	guess       bool // worked out from what the speaker plays
}

// readGroup asks a speaker which group it is in. Without an answer that is what
// was known before, nil when nothing was. Each speaker is only believed about
// its own group, so that one can't rename or hide another.
func readGroup(ctx context.Context, d *upnpDevice, known *sonosGroup) *sonosGroup {
	topology, ok := d.services[svcTopology]
	if !ok {
		return nil
	}
	answer, err := topology.call(ctx, "GetZoneGroupState")
	if err == nil {
		var group *sonosGroup
		if group, err = parseGroup([]byte(answer["ZoneGroupState"]), d.id); err == nil {
			return group
		}
	} else if !refused(err) {
		debugf("renderers: groups of %s: %.*v", d.host, maxLogged, err)
		return known
	}
	debugf("renderers: groups of %s: %.*v", d.host, maxLogged, err)
	return groupByTrack(ctx, d, known)
}

// groupByTrack is for a speaker that can't say its group, such as one in a
// system of more than about 20. What it plays tells whether it follows another.
func groupByTrack(ctx context.Context, d *upnpDevice, known *sonosGroup) *sonosGroup {
	answer, err := d.services[svcTransport].call(ctx, "GetPositionInfo", "InstanceID", "0")
	switch {
	case err != nil:
		return known
	case strings.HasPrefix(strings.TrimSpace(answer["TrackURI"]), "x-rincon:"):
		return &sonosGroup{guess: true}
	case known != nil && !known.guess && (known.coordinator == d.id || known.coordinator == ""):
		return known
	}
	// On its own, also when it followed another speaker before.
	return &sonosGroup{coordinator: d.id, name: d.name, guess: true}
}

type zoneGroup struct {
	Coordinator string `xml:"Coordinator,attr"`
	Members     []struct {
		UUID      string `xml:"UUID,attr"`
		Name      string `xml:"ZoneName,attr"`
		Invisible string `xml:"Invisible,attr"`
	} `xml:"ZoneGroupMember"`
}

// parseGroup finds the group of a speaker. One in no visible group, such as a
// surround speaker, gets an empty one.
func parseGroup(data []byte, id string) (*sonosGroup, error) {
	var state struct {
		Groups []zoneGroup `xml:"ZoneGroups>ZoneGroup"`
		Older  []zoneGroup `xml:"ZoneGroup"` // the list itself is the root before S2
	}
	if err := decodeXML(data, &state); err != nil {
		return nil, err
	}
	groups := append(state.Groups, state.Older...)
	if len(groups) == 0 {
		return nil, errors.New("no groups in the answer")
	}
	for _, z := range groups {
		if !plainID.MatchString(z.Coordinator) {
			continue
		}
		g := &sonosGroup{coordinator: z.Coordinator}
		var names []string
		member, led := false, false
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
			case m.UUID == z.Coordinator && !led:
				names, led = slices.Insert(names, 0, name), true
			case utf8.RuneCountInString(strings.Join(names, " + ")) <= maxUPnPName: // the rest is cut off anyway
				names = append(names, name)
			}
		}
		if member && len(names) > 0 {
			g.name = cleanText(strings.Join(names, " + "))
			return g, nil
		}
	}
	debugf("renderers: %s is in none of %d groups", id, len(groups))
	return &sonosGroup{}, nil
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
