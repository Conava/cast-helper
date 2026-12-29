package main

import (
	"strings"
	"testing"
)

func TestTheDescriptionOfAnItem(t *testing.T) {
	r := &renderer{}
	song := r.didl(mediaInfo{contentType: "audio/mpeg", title: `Rock 'n' "Roll" & <more>`, url: "http://x/a.mp3"})
	if !strings.Contains(song, `<dc:title>Rock 'n' "Roll" &amp; &lt;more&gt;</dc:title>`) || !strings.Contains(song, "musicTrack") {
		t.Errorf("a song: %s", song)
	}
	photo := r.didl(mediaInfo{contentType: "image/jpeg", url: "http://x/a.jpg"})
	if !strings.Contains(photo, `"http-get:*:image/jpeg:DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=00F00000000000000000000000000000"`) || !strings.Contains(photo, "imageItem.photo") {
		t.Errorf("a photo: %s", photo)
	}
}

// Some Samsung TVs refuse a description with escaped quotes.
func TestQuotesAreNotEscapedForADevice(t *testing.T) {
	f := newFakeRenderer(t, "TV", false)
	f.noQuotes = true
	a := song(t, "a.mp3")
	a.Title = `Rock 'n' "Roll" & <more>`
	castTo(t, f, queueOptions{}, 0, a).playing(t, 0)
	f.set(func() {
		if !strings.Contains(f.meta, `<dc:title>Rock 'n' "Roll" &amp; &lt;more&gt;</dc:title>`) {
			t.Errorf("described as %s", f.meta)
		}
	})
}

// Longer than any real list, and with a name that isn't trimmed.
func TestWhatADeviceListsIsLimited(t *testing.T) {
	var sink strings.Builder
	for i := range 2 * maxTypes {
		sink.WriteString("http-get:*:audio/x" + upnpClock(float64(i))[2:4] + strings.Repeat("a", i) + ":*,")
	}
	if n := len(playableTypes(sink.String())); n != maxTypes {
		t.Errorf("took %d types", n)
	}
	if n := maxVolume([]byte(`<scpd><serviceStateTable><stateVariable><name> Volume </name><allowedValueRange><maximum> 50 </maximum></allowedValueRange></stateVariable></serviceStateTable></scpd>`)); n != 50 {
		t.Errorf("volume up to %d", n)
	}
}

func TestTheNameOfTheMP3Profile(t *testing.T) {
	for sink, want := range map[string]string{
		"http-get:*:audio/mpeg:DLNA.ORG_PN=MP3,http-get:*:audio/flac:*": dlnaMP3 + dlnaFeatures,
		"http-get:*:audio/mpeg:DLNA.ORG_PN=MP3;DLNA.ORG_OP=01":          dlnaMP3 + dlnaFeatures,
		"http-get:*:audio/mpeg:DLNA.ORG_PN=MP3X":                        dlnaFeatures,
		"http-get:*:audio/mpeg:*":                                       dlnaFeatures,
	} {
		f := newFakeRenderer(t, "TV", false)
		f.sink = sink
		r := newRenderer(f.device().upnp)
		r.learn(t.Context())
		if got := r.didl(mediaInfo{contentType: "audio/mpeg", url: "http://x/a.mp3"}); !strings.Contains(got, `"http-get:*:audio/mpeg:`+want+`"`) {
			t.Errorf("%s: described as %s", sink, got)
		}
		if got := r.features("audio/x-flac"); got != dlnaFeatures {
			t.Errorf("FLAC: %s", got)
		}
	}
}
