package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const descriptionURL = "http://192.168.1.9:1400/xml/desc.xml"

func describeDevice(name, udn, services string) string {
	return `<root xmlns="urn:schemas-upnp-org:device-1-0"><device><deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>` +
		`<friendlyName>` + name + `</friendlyName><modelName>AVR</modelName><UDN>` + udn + `</UDN><serviceList>` + services + `</serviceList></device></root>`
}

func TestDescriptions(t *testing.T) {
	good := service("AVTransport", "/av")
	for name, c := range map[string]struct {
		xml     string
		name    string // empty: refused
		control map[string]string
	}{
		"a renderer": {describeDevice("Study receiver", "uuid:1", good+service("RenderingControl", "ctl/rc")), "Study receiver",
			map[string]string{"AVTransport": "http://192.168.1.9:1400/av", "RenderingControl": "http://192.168.1.9:1400/xml/ctl/rc"}},
		"a base address": {strings.Replace(describeDevice("A", "uuid:1", good), "<device>", "<URLBase>http://192.168.1.9:80/x/</URLBase><device>", 1), "A",
			map[string]string{"AVTransport": "http://192.168.1.9:80/av"}},
		"a foreign base address": {strings.Replace(describeDevice("A", "uuid:1", good), "<device>", "<URLBase>http://192.168.1.1/</URLBase><device>", 1), "A",
			map[string]string{"AVTransport": "http://192.168.1.9:1400/av"}},
		"a foreign control address of one service": {describeDevice("A", "uuid:1", good+service("RenderingControl", "http://192.168.1.1/reboot")), "A",
			map[string]string{"AVTransport": "http://192.168.1.9:1400/av"}},
		"a foreign control address of the player": {describeDevice("A", "uuid:1", service("AVTransport", "http://127.0.0.1:631/")), "", nil},
		"another scheme":                 {describeDevice("A", "uuid:1", service("AVTransport", "file:///etc/passwd")), "", nil},
		"a login in the control address": {describeDevice("A", "uuid:1", service("AVTransport", "http://a:b@192.168.1.9/av")), "", nil},
		"a made up service type":         {describeDevice("A", "uuid:1", strings.Replace(good, ":1<", `:1"&gt;&lt;x&gt;<`, 1)), "", nil},
		"a control address with a colon": {describeDevice("A", "uuid:1", service("AVTransport", "_urn:schemas-upnp-org:service:AVTransport_control")), "A",
			map[string]string{"AVTransport": "http://192.168.1.9:1400/xml/_urn:schemas-upnp-org:service:AVTransport_control"}},
		"an empty control address":   {describeDevice("A", "uuid:1", service("AVTransport", " ")), "", nil},
		"an endless control address": {describeDevice("A", "uuid:1", service("AVTransport", "/"+strings.Repeat("a", 3000))), "", nil},
		"services that nothing uses": {describeDevice("A", "uuid:1", good+service("ContentDirectory", "/cd")), "A", map[string]string{"AVTransport": "http://192.168.1.9:1400/av"}},
		"no services":                {describeDevice("A", "uuid:1", ""), "", nil},
		"no id":                      {describeDevice("A", "", good), "", nil},
		"an id with a line break":    {describeDevice("A", "uuid:1&#10;2", good), "", nil},
		"entities":                   {`<!DOCTYPE root [<!ENTITY x SYSTEM "file:///etc/passwd">]>` + describeDevice("&x;", "uuid:1", good), "", nil},
		"control characters and bidi marks in the name": {describeDevice("Liv&#10;ing\u202e  room&#9;", "uuid:1", good), "Liv ing room",
			map[string]string{"AVTransport": "http://192.168.1.9:1400/av"}},
		"no name":     {describeDevice(" ", "uuid:1", good), "AVR", map[string]string{"AVTransport": "http://192.168.1.9:1400/av"}},
		"a long name": {describeDevice(strings.Repeat("é", 5000), "uuid:1", good), strings.Repeat("é", 99) + "…", map[string]string{"AVTransport": "http://192.168.1.9:1400/av"}},
		"half a file": {describeDevice("A", "uuid:1", good)[:200], "", nil},
		"no XML":      {"\x00\x01", "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			d, err := parseDescription(descriptionURL, []byte(c.xml))
			if c.name == "" {
				if err == nil {
					t.Fatalf("accepted as %+v", d)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			control := map[string]string{}
			for k, s := range d.services {
				control[k] = s.control
				if want := "http://192.168.1.9"; !strings.HasPrefix(s.scpd, want+":1400/scpd/") && !strings.HasPrefix(s.scpd, want+":80/scpd/") {
					t.Errorf("%s is described at %q", k, s.scpd)
				}
			}
			if d.name != c.name || !reflect.DeepEqual(control, c.control) {
				t.Errorf("got %q %v, want %q %v", d.name, control, c.name, c.control)
			}
		})
	}
}

// A device can hold several others, each with services of the same name.
func TestServicesOfTheRendererInADescription(t *testing.T) {
	inner := func(kind, name, services string) string {
		return `<device><deviceType>urn:schemas-upnp-org:device:` + kind + `:1</deviceType><friendlyName>` + name + `</friendlyName><UDN>uuid:` + name + `</UDN><serviceList>` + services + `</serviceList></device>`
	}
	root := func(kind, services, devices string) string {
		return `<root><device><deviceType>urn:schemas-upnp-org:device:` + kind + `:1</deviceType><friendlyName>Root</friendlyName><roomName>Room</roomName><UDN>uuid:root</UDN><serviceList>` +
			services + `</serviceList><deviceList>` + devices + `</deviceList></device></root>`
	}
	all := func(at string) string {
		return service(svcConnection, at+"cm") + service(svcTransport, at+"av") + service(svcRendering, at+"rc") + service(svcGroupVolume, at+"grc")
	}
	const host = "http://192.168.1.9:1400"
	control := func(at string, more ...string) map[string]string {
		m := map[string]string{svcConnection: host + at + "cm", svcTransport: host + at + "av", svcRendering: host + at + "rc", svcGroupVolume: host + at + "grc"}
		for i := 0; i < len(more); i += 2 {
			m[more[i]] = host + more[i+1]
		}
		return m
	}
	library := inner("MediaServer", "library", service("ContentDirectory", "/ms/cd")+service(svcConnection, "/ms/cm"))
	for name, c := range map[string]struct {
		xml, id, name string
		control       map[string]string
	}{
		"a Sonos speaker": {root("ZonePlayer", service(svcTopology, "/zgt"), library+inner("MediaRenderer", "player", all("/mr/"))), "root", "Room",
			control("/mr/", svcTopology, "/zgt")},
		"a library after the player": {root("ZonePlayer", service(svcTopology, "/zgt"), inner("MediaRenderer", "player", all("/mr/"))+library), "root", "Room",
			control("/mr/", svcTopology, "/zgt")},
		"two renderers":                     {root("Basic", "", inner("MediaRenderer", "zone1", all("/1/"))+inner("MediaRenderer", "zone2", all("/2/"))), "zone1", "zone1", control("/1/")},
		"a renderer without a player first": {root("Basic", "", inner("MediaRenderer", "zone1", service(svcRendering, "/1/rc"))+inner("MediaRenderer", "zone2", all("/2/"))), "zone2", "zone2", control("/2/")},
		"a server around the player":        {root("MediaServer", service(svcConnection, "/ms/cm"), inner("MediaRenderer", "player", all("/mr/"))), "player", "player", control("/mr/")},
		"a player of another type":          {root("Basic", "", inner("Speaker", "player", all("/x/"))), "player", "player", control("/x/")},
	} {
		t.Run(name, func(t *testing.T) {
			d, err := parseDescription(descriptionURL, []byte(c.xml))
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for k, s := range d.services {
				got[k] = s.control
			}
			if d.id != c.id || d.name != c.name || !reflect.DeepEqual(got, c.control) {
				t.Errorf("got %q %q %v, want %q %q %v", d.id, d.name, got, c.id, c.name, c.control)
			}
		})
	}
}

// Many devices send XML that a strict parser refuses.
func TestDescriptionsWithMistakes(t *testing.T) {
	named := func(name string) string { return describeDevice(name, "uuid:1", service("AVTransport", "/av")) }
	declared := func(encoding, name string) string {
		return `<?xml version="1.0" encoding="` + encoding + `"?>` + named(name)
	}
	for name, c := range map[string]struct{ xml, name string }{
		"UTF-8":                            {declared("utf-8", "Café"), "Café"},
		"utf8":                             {declared("utf8", "Café"), "Café"},
		"Latin-1":                          {declared("ISO-8859-1", "Caf\xe9"), "Café"},
		"Latin-1 that is UTF-8":            {declared("ISO-8859-1", "Café"), "Café"},
		"windows-1252":                     {declared("windows-1252", "Caf\xe9"), "Café"},
		"ASCII":                            {declared("us-ascii", "Cafe"), "Cafe"},
		"Latin-1 without a word":           {named("Caf\xe9"), "Café"},
		"one wrong byte":                   {named("Küche \xe9"), "Küche é"},
		"a byte order mark":                {"\ufeff" + declared("utf-8", "Café"), "Café"},
		"a control character":              {named("Denon   \x01"), "Denon"},
		"a zero at the end":                {named("Café") + "\x00", "Café"},
		"a bare ampersand":                 {named("Bang & Olufsen"), "Bang & Olufsen"},
		"an HTML entity":                   {named("Living&nbsp;room"), "Living room"},
		"windows-1252 quotes":              {named("Bob\x92s \x93TV\x94 \x80"), "Bob\u2019s \u201cTV\u201d \u20ac"},
		"references to control characters": {named("De&#1;n&#x0;o&#x1F;n&#xFFFE;&#99999999999;"), "Denon"},
		"references to characters":         {named("K&#252;che&#010;&#x26; Bar"), "Küche & Bar"},
		"characters XML doesn't allow":     {named("Den\ufffe\uffffon"), "Denon"},
		"a hidden document type":           {"<!DOC\x00TYPE root>" + named("A"), ""},
		"a joiner between letters":         {named("می\u200cخواهم"), "می\u200cخواهم"},
		"a joiner in an emoji":             {named("TV \U0001F468\u200d\U0001F469"), "TV \U0001F468\u200d\U0001F469"},
		"other invisible characters":       {named("\u200d A\u00adB\u2066C\u200b \u200d"), "ABC"},
		"a character that is unknown":      {named("A\ufffdB"), "A B"},
	} {
		d, err := parseDescription(descriptionURL, []byte(c.xml))
		if c.name == "" {
			if err == nil {
				t.Errorf("%s: accepted as %q", name, d.name)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if d.name != c.name {
			t.Errorf("%s: %q, want %q", name, d.name, c.name)
		}
	}
}

// What a device answers to a command, and what is made of it.
func TestAnswersToCommands(t *testing.T) {
	const (
		head  = `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>`
		tail  = `</s:Body></s:Envelope>`
		done  = head + `<u:R xmlns:u="x"><CurrentVolume> 7 </CurrentVolume></u:R>` + tail
		fault = head + `<s:Fault><detail><UPnPError><errorCode>714</errorCode><errorDescription>Illegal</errorDescription></UPnPError></detail></s:Fault>` + tail
	)
	for name, c := range map[string]struct {
		action, body string
		status       int
		tooLong      int // how much more than the body Content-Length promises
		refused      bool
		lost         bool
	}{
		"an answer":                 {"GetVolume", done, 200, 0, false, false},
		"a refusal":                 {"Play", fault, 500, 0, true, false},
		"a refusal as a success":    {"Play", fault, 200, 0, true, false},
		"nothing to a command":      {"Play", "", 200, 0, false, false},
		"blank space to a command":  {"Play", "\r\n", 200, 0, false, false},
		"nothing to a question":     {"GetVolume", "", 200, 0, true, false},
		"no XML":                    {"Play", "OK", 200, 0, true, false},
		"a length that is too long": {"GetVolume", done, 200, 1, false, false},
		"half an answer":            {"GetVolume", done[:len(done)-20], 200, 20, false, true},
		"half an answer to Play":    {"Play", "", 200, 20, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					return
				}
				defer conn.Close()
				fmt.Fprintf(conn, "HTTP/1.1 %d X\r\nContent-Length: %d\r\n\r\n%s", c.status, len(c.body)+c.tooLong, c.body)
			}))
			defer srv.Close()
			answer, err := upnpService{typ: "x", control: srv.URL}.call(t.Context(), c.action)
			switch {
			case c.lost:
				if err == nil || refused(err) {
					t.Errorf("got %v %v, want a connection error", answer, err)
				}
			case refused(err) != c.refused || !c.refused && err != nil:
				t.Errorf("got %v %v, want a refusal: %v", answer, err, c.refused)
			case c.body == done && strings.TrimSpace(answer["CurrentVolume"]) != "7":
				t.Errorf("got %v", answer)
			}
			var e *upnpError
			if c.body == fault && (!errors.As(err, &e) || e.code != 714 || e.text != "Illegal") {
				t.Errorf("got %v", err)
			}
			if name == "an answer" {
				if level, err := (&groupVolume{upnpService: upnpService{typ: "x", control: srv.URL}}).get(t.Context()); level != 7 || err != nil {
					t.Errorf("group volume %d %v", level, err)
				}
			}
		})
	}
}

func TestTheFormatsOfASonosSpeakerAreThoseOfItsPlayer(t *testing.T) {
	r := newRenderer(newFakeRenderer(t, "Kitchen", true).device().upnp)
	r.learn(t.Context())
	if want := []string{"audio/mpeg", "audio/x-flac"}; !slices.Equal(r.sink, want) {
		t.Errorf("plays %v, want %v", r.sink, want)
	}
}

// The base address is repeated in the address of every service.
func TestADescriptionTakesLittleMemory(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<root><URLBase>/` + strings.Repeat("a", 120<<10) + `/</URLBase><device><deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType><UDN>x</UDN><serviceList>` + service("AVTransport", "/av"))
	for n := 0; b.Len() < maxUPnPBody-300; n++ {
		fmt.Fprintf(&b, `<service><serviceType>urn:schemas-upnp-org:service:A%d:1</serviceType><controlURL>x</controlURL><SCPDURL>x</SCPDURL></service>`, n)
	}
	b.WriteString(`</serviceList></device></root>`)
	d, err := parseDescription(descriptionURL, []byte(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	size := 0
	for name, s := range d.services {
		size += len(name) + len(s.typ) + len(s.control) + len(s.scpd)
	}
	if size > 10<<10 {
		t.Errorf("%d services in %d KB", len(d.services), size>>10)
	}
}

func FuzzDescription(f *testing.F) {
	f.Add(describeDevice("A", "uuid:1", service("AVTransport", "/av")))
	f.Add(`<root><device><deviceList><device><UDN>x</UDN></device></deviceList></device></root>`)
	f.Fuzz(func(t *testing.T, s string) {
		d, err := parseDescription(descriptionURL, []byte(s))
		if err != nil {
			return
		}
		for _, s := range d.services {
			for _, link := range []string{s.control, s.scpd} {
				if u, err := url.Parse(link); link != "" && (err != nil || u.Scheme != "http" || u.Hostname() != "192.168.1.9" || u.User != nil || len(link) > maxUPnPLink) {
					t.Errorf("address %q", link)
				}
			}
		}
		if d.name == "" || strings.ContainsAny(d.name+d.model+d.id, "\n\r\x00\x1b") {
			t.Errorf("name %q, model %q, id %q", d.name, d.model, d.id)
		}
	})
}

func TestSearchAnswers(t *testing.T) {
	lan, network := netip.MustParseAddr("192.168.1.9"), netip.MustParsePrefix("192.168.1.2/24")
	for name, c := range map[string]struct {
		from     netip.Addr
		status   string
		location string
		want     bool
	}{
		"its own address":   {lan, "200 OK", descriptionURL, true},
		"another host":      {lan, "200 OK", "http://192.168.1.1/desc.xml", false},
		"this computer":     {lan, "200 OK", "http://127.0.0.1:631/", false},
		"a name":            {lan, "200 OK", "http://tv.local/desc.xml", false},
		"https":             {lan, "200 OK", "https://192.168.1.9/desc.xml", false},
		"nothing":           {lan, "200 OK", "", false},
		"an error":          {lan, "500 No", descriptionURL, false},
		"another network":   {netip.MustParseAddr("192.168.2.1"), "200 OK", "http://192.168.2.1/desc.xml", false},
		"from the internet": {netip.MustParseAddr("93.184.216.34"), "200 OK", "http://93.184.216.34/desc.xml", false},
	} {
		_, ok := parseSearchAnswer([]byte("HTTP/1.1 "+c.status+"\r\nLocation: "+c.location+"\r\n\r\n"), c.from, network)
		if ok != c.want {
			t.Errorf("%s: accepted %v, want %v", name, ok, c.want)
		}
	}
	where := "LOCATION: " + descriptionURL
	for name, c := range map[string]struct {
		answer string
		want   bool
	}{
		"no blank line":           {"HTTP/1.1 200 OK\r\n" + where + "\r\n", true},
		"no line break":           {"HTTP/1.1 200 OK\r\nST: x\r\n" + where, true},
		"plain line feeds":        {"HTTP/1.1 200 OK\n" + where + "\n\n", true},
		"an empty length":         {"HTTP/1.1 200 OK\r\nContent-Length:\r\n" + where + "\r\n\r\n", true},
		"a space before a colon":  {"HTTP/1.1 200 OK\r\nLocation : " + descriptionURL + "\r\n\r\n", true},
		"a line without a colon":  {"HTTP/1.1 200 OK\r\nEXT\r\n" + where + "\r\n\r\n", true},
		"no reason":               {"HTTP/1.1 200\r\n" + where + "\r\n\r\n", true},
		"HTTP/1.0":                {"HTTP/1.0 200 OK\r\n" + where + "\r\n\r\n", true},
		"an announcement":         {"NOTIFY * HTTP/1.1\r\n" + where + "\r\n\r\n", false},
		"a search":                {"M-SEARCH * HTTP/1.1\r\n" + where + "\r\n\r\n", false},
		"another status with 200": {"HTTP/1.1 404 200\r\n" + where + "\r\n\r\n", false},
		"nothing":                 {"", false},
		"one word":                {"HTTP/1.1", false},
		"an endless address":      {"HTTP/1.1 200 OK\r\n" + where + strings.Repeat("a", maxUPnPLink) + "\r\n\r\n", false},
	} {
		if link, ok := parseSearchAnswer([]byte(c.answer), lan, network); ok != c.want || ok && link != descriptionURL {
			t.Errorf("%s: got %q %v, want %v", name, link, ok, c.want)
		}
	}
}

func TestDeviceAnswersAreLimited(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed a redirect") }))
	defer elsewhere.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/huge":
			io.Copy(w, io.LimitReader(zeros{}, 10<<20))
		case "/large": // too large for one of many descriptions
			io.WriteString(w, describeDevice(strings.Repeat("A", maxDescBody), "uuid:1", service("AVTransport", "/av")))
		case "/compressed":
			w.Header().Set("Content-Encoding", "gzip")
			z := gzip.NewWriter(w)
			defer z.Close()
			io.Copy(z, io.LimitReader(zeros{}, 1<<30))
		case "/away":
			http.Redirect(w, r, elsewhere.URL, http.StatusFound)
		case "/silent":
			<-r.Context().Done()
		case "/endless":
			for r.Context().Err() == nil {
				io.WriteString(w, " ")
				w.(http.Flusher).Flush()
				time.Sleep(50 * time.Millisecond)
			}
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var asking sync.WaitGroup
	for _, path := range []string{"/huge", "/compressed", "/away", "/silent", "/endless"} {
		asking.Go(func() {
			if b, err := upnpGet(ctx, srv.URL+path); err == nil {
				t.Errorf("%s: read %d bytes", path, len(b))
			}
			if ctx.Err() != nil {
				t.Errorf("%s: no limit in time", path)
			}
		})
	}
	asking.Wait()
	if _, err := upnpGet(ctx, srv.URL+"/large"); err != nil {
		t.Error(err)
	}
	if a := describe(ctx, searchAnswer{location: srv.URL + "/large"}); a.err == nil || a.unusable {
		t.Errorf("read a description of more than %d KB: %v", maxDescBody>>10, a.err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

const (
	kitchen = `<ZoneGroup Coordinator="Kitchen" ID="1"><ZoneGroupMember UUID="Kitchen" ZoneName="Kitchen"/></ZoneGroup>`
	joined  = `<ZoneGroup Coordinator="Living-room" ID="2"><ZoneGroupMember UUID="Hallway" ZoneName="Hallway"/>` +
		`<ZoneGroupMember UUID="Living-room" ZoneName="Living room"/><ZoneGroupMember UUID="Pair" ZoneName="Living room" Invisible="1"/></ZoneGroup>`
)

func TestSonosGroups(t *testing.T) {
	groups := `<ZoneGroupState><ZoneGroups>` + kitchen + joined + `</ZoneGroups></ZoneGroupState>`
	both := &sonosGroup{coordinator: "Living-room", name: "Living room + Hallway", speakers: 2}
	for name, c := range map[string]struct {
		xml, id string
		want    *sonosGroup
	}{
		"alone":                 {groups, "Kitchen", &sonosGroup{coordinator: "Kitchen", name: "Kitchen", speakers: 1}},
		"the coordinator":       {groups, "Living-room", both},
		"a follower":            {groups, "Hallway", both},
		"half of a stereo pair": {groups, "Pair", both},
		"in no group":           {groups, "Bath", &sonosGroup{}},
		"a surround speaker": {`<ZoneGroups><ZoneGroup Coordinator="Bar"><ZoneGroupMember UUID="Bar" ZoneName="TV"><Satellite UUID="Rear" ZoneName="TV" Invisible="1"/></ZoneGroupMember></ZoneGroup></ZoneGroups>`,
			"Rear", &sonosGroup{}},
		"a coordinator without a usable id": {`<ZoneGroups><ZoneGroup Coordinator="` + strings.Repeat("K", 200) + `"><ZoneGroupMember UUID="Kitchen" ZoneName="K"/></ZoneGroup></ZoneGroups>`, "Kitchen", &sonosGroup{}},
		"a bridge":                          {`<ZoneGroups><ZoneGroup Coordinator="B"><ZoneGroupMember UUID="B" ZoneName="BRIDGE" Invisible="1"/></ZoneGroup></ZoneGroups>`, "B", &sonosGroup{}},
		"the format of older ones":          {`<ZoneGroups>` + kitchen + `</ZoneGroups>`, "Kitchen", &sonosGroup{coordinator: "Kitchen", name: "Kitchen", speakers: 1}},
		"entities":                          {`<!DOCTYPE x []>` + groups, "Kitchen", nil},
		"nothing":                           {"", "Kitchen", nil},
		"no groups":                         {`<ZoneGroupState><ZoneGroups/></ZoneGroupState>`, "Kitchen", nil},
	} {
		if got, err := parseGroup([]byte(c.xml), c.id); !reflect.DeepEqual(got, c.want) || (err != nil) != (c.want == nil) {
			t.Errorf("%s: got %+v %v, want %+v", name, got, err, c.want)
		}
	}
}

// The names of a long list are cut, and the leader still comes first.
func TestAGroupOfManySpeakers(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<ZoneGroups><ZoneGroup Coordinator="K">`)
	n := 0
	for ; b.Len() < 200<<10; n++ {
		fmt.Fprintf(&b, `<ZoneGroupMember UUID="%d" ZoneName="Room %d"/>`, n, n)
	}
	b.WriteString(`<ZoneGroupMember UUID="K" ZoneName="Kitchen"/><ZoneGroupMember UUID="K" ZoneName="Copy"/></ZoneGroup></ZoneGroups>`)
	g, err := parseGroup([]byte(b.String()), "K")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(g.name, "Kitchen + Room 0 + Room 1 +") || len([]rune(g.name)) != maxUPnPName || g.speakers != n+2 {
		t.Errorf("%d of %d speakers, %q", g.speakers, n+2, g.name)
	}
}

func TestAGroupOfRoomsWithNamesInCyrillic(t *testing.T) {
	rooms := []string{"Гостиная комната", "Большая кухня", "Детская комната", "Рабочий кабинет", "Спальня", "Коридор"}
	var b strings.Builder
	b.WriteString(`<ZoneGroups><ZoneGroup Coordinator="0">`)
	for i, r := range rooms {
		fmt.Fprintf(&b, `<ZoneGroupMember UUID="%d" ZoneName="%s"/>`, i, r)
	}
	b.WriteString(`</ZoneGroup></ZoneGroups>`)
	g, err := parseGroup([]byte(b.String()), "1")
	if want := strings.Join(rooms, " + "); err != nil || g.name != want {
		t.Errorf("got %+v %v, want %q", g, err, want)
	}
}

// A speaker can refuse to say its group, not answer, or be in none.
func TestTheGroupOfASpeaker(t *testing.T) {
	speaker := newFakeRenderer(t, "Kitchen", true)
	d := speaker.device().upnp
	own := &sonosGroup{coordinator: "Kitchen", name: "Kitchen + Hallway", speakers: 2}
	other := &sonosGroup{coordinator: "Hallway", name: "Hallway + Kitchen", speakers: 2}
	room, follows, none := &sonosGroup{coordinator: "Kitchen", name: "Kitchen", guess: true}, &sonosGroup{guess: true}, &sonosGroup{}
	for name, c := range map[string]struct {
		topology, refuses, playing string
		known, want                *sonosGroup
	}{
		"refused":                          {"", "501", "", nil, room},
		"refused, plays its queue":         {"", "501", "x-rincon-queue:Kitchen#0", nil, room},
		"refused, follows another":         {"", "501", "x-rincon:Hallway", nil, follows},
		"refused, known":                   {"", "501", "", own, own},
		"refused, left another one":        {"", "501", "x-rincon-queue:Kitchen#0", other, room},
		"refused, known, follows another":  {"", "501", " x-rincon:Hallway", own, follows},
		"refused, followed another before": {"", "501", "", follows, room},
		"refused, known to be hidden":      {"", "501", "", none, none},
		"refused, listed by its room":      {"", "501", "", room, room},
		"unreadable":                       {"<", "", "", nil, room},
		"in no group":                      {`<ZoneGroups>` + joined + `</ZoneGroups>`, "", "", own, none},
	} {
		speaker.set(func() {
			speaker.topology, speaker.uri = c.topology, c.playing
			speaker.refuses["GetZoneGroupState"] = c.refuses
		})
		if got := readGroup(t.Context(), d, c.known); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, c.want)
		}
	}
	speaker.set(func() { speaker.hangup = true })
	for _, known := range []*sonosGroup{nil, own} {
		if got := readGroup(t.Context(), d, known); got != known {
			t.Errorf("no answer: got %+v, want %+v", got, known)
		}
	}
}

// deviceLists collects what a search reports.
type deviceLists struct {
	mu    sync.Mutex
	lists []string
	last  []device
}

func (l *deviceLists) add(devs []device) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var names []string
	for _, d := range devs {
		b, _ := json.Marshal(map[string]any{"id": d.ID, "name": d.Name, "speakers": d.Speakers})
		names = append(names, string(b))
	}
	l.lists, l.last = append(l.lists, strings.Join(names, " ")), devs
}

// all are the lists so far.
func (l *deviceLists) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lists)
}

func (l *deviceLists) get() string {
	if all := l.all(); len(all) > 0 {
		return all[len(all)-1]
	}
	return ""
}

// at is the address a device is controlled at.
func (l *deviceLists) at(id string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, d := range l.last {
		if d.ID == id {
			return d.upnp.services[svcTransport].control
		}
	}
	return ""
}

// startSearch searches until the test ends. again starts a round at once.
func startSearch(t *testing.T) (lists *deviceLists, again chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	lists, again = &deviceLists{}, make(chan struct{}, 1)
	settings, done := ssdp, make(chan struct{})
	go func() { searchRenderers(ctx, settings, again, lists.add); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return lists, again
}

// A start waits 6 seconds for its device, less than a round of the search.
func TestADescriptionThatFailsOnceIsReadAgainInTheSameRound(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.noDescs = 1
	rounds := answerSearches(t, f).rounds
	ssdp.every = 10 * time.Second // it asks a second time after a tenth of that
	lists, _ := startSearch(t)
	eventually(t, "found", func() bool { return lists.get() != "" })
	if n := rounds(); n != 1 {
		t.Errorf("found in round %d", n)
	}
}

func TestSearchFindsRenderersAndSonosGroups(t *testing.T) {
	receiver := newFakeRenderer(t, "Study receiver", false)
	living, hall := newFakeRenderer(t, "Living room", true), newFakeRenderer(t, "Hallway", true)
	living.topology = `<ZoneGroupState><ZoneGroups>` + kitchen + joined + `</ZoneGroups></ZoneGroupState>`
	hall.topology = living.topology
	answerSearches(t, receiver, living, hall)
	lists, _ := startSearch(t)

	const study = `{"id":"dlna:Study-receiver","name":"Study receiver","speakers":0}`
	both := `{"id":"sonos:Living-room","name":"Living room + Hallway","speakers":2}`
	list := func(want ...string) func() bool {
		return func() bool {
			got := lists.get()
			for _, w := range want {
				if !strings.Contains(got, w) {
					return false
				}
			}
			return len(got) == len(strings.Join(want, " "))
		}
	}
	eventually(t, "a receiver and a group of two", list(study, both))

	// The group is taken apart in the Sonos app.
	alone := func(id, name string) string {
		return fmt.Sprintf(`<ZoneGroups><ZoneGroup Coordinator="%s"><ZoneGroupMember UUID="%s" ZoneName="%s"/></ZoneGroup></ZoneGroups>`, id, id, name)
	}
	living.set(func() { living.topology = alone("Living-room", "Living room") })
	hall.set(func() { hall.topology = alone("Hallway", "Hallway") })
	eventually(t, "two speakers", list(study, `{"id":"sonos:Living-room","name":"Living room","speakers":1}`, `{"id":"sonos:Hallway","name":"Hallway","speakers":1}`))

	receiver.set(func() { receiver.hangup = true })
	hall.set(func() { hall.hangup = true })
	eventually(t, "what is switched off goes away", list(`{"id":"sonos:Living-room","name":"Living room","speakers":1}`))
	time.Sleep(2 * ssdp.every)
	if !list(`{"id":"sonos:Living-room","name":"Living room","speakers":1}`)() {
		t.Errorf("list changed again: %s", lists.get())
	}
}

func TestAFailedGroupRequestKeepsTheGroup(t *testing.T) {
	living, hall := newFakeRenderer(t, "Living room", true), newFakeRenderer(t, "Hallway", true)
	living.topology = `<ZoneGroups>` + joined + `</ZoneGroups>`
	hall.topology, hall.uri = living.topology, "x-rincon:Living-room"
	rounds := answerSearches(t, living, hall).rounds
	lists, _ := startSearch(t)
	eventually(t, "the group", func() bool { return lists.get() != "" })
	for _, f := range []*fakeRenderer{living, hall} {
		f.set(func() { f.refuses["GetZoneGroupState"] = "501" })
	}
	end := rounds() + 3
	eventually(t, "three rounds", func() bool { return rounds() > end })
	if got := lists.all(); !slices.Equal(got, []string{`{"id":"sonos:Living-room","name":"Living room + Hallway","speakers":2}`}) {
		t.Errorf("lists %q", got)
	}
}

// A start waits 6 seconds, so the next round is too late.
func TestASpeakerIsAskedForItsGroupAgainInTheSameRound(t *testing.T) {
	f := newFakeRenderer(t, "Kitchen", true)
	f.topology = `<ZoneGroups>` + kitchen + `</ZoneGroups>`
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Soapaction"), "#GetZoneGroupState") && asked.Add(1) == 1 {
			panic(http.ErrAbortHandler)
		}
		f.ServeHTTP(w, r)
	}))
	f.Close()
	f.Server = srv
	answerSearches(t, f)
	ssdp.every = time.Hour
	lists, again := startSearch(t)
	eventually(t, "the speaker", func() bool {
		select {
		case again <- struct{}{}: // as a start does that waits for it
		default:
		}
		return strings.Contains(lists.get(), "Kitchen")
	})
}

// Systems with more than about 20 speakers refuse to list their groups.
func TestSpeakersOfALargeSystem(t *testing.T) {
	kitchen, hall := newFakeRenderer(t, "Kitchen", true), newFakeRenderer(t, "Hallway", true)
	for _, f := range []*fakeRenderer{kitchen, hall} {
		f.refuses["GetZoneGroupState"] = "501"
	}
	hall.uri = "x-rincon:Kitchen"
	rounds := answerSearches(t, kitchen, hall).rounds
	lists, _ := startSearch(t)
	eventually(t, "some rounds", func() bool { return rounds() > 3 })
	const one, two = `{"id":"sonos:Kitchen","name":"Kitchen","speakers":0}`, `{"id":"sonos:Hallway","name":"Hallway","speakers":0}`
	if got := lists.all(); !slices.Equal(got, []string{one}) {
		t.Errorf("lists %q", got)
	}
	hall.set(func() { hall.uri = "" })
	eventually(t, "both", func() bool { return strings.Contains(lists.get(), one) && strings.Contains(lists.get(), two) })
}

func TestASpeakerThatBecomesASurroundSpeakerIsNoLongerListed(t *testing.T) {
	rear := newFakeRenderer(t, "Rear", true)
	rear.topology = `<ZoneGroups><ZoneGroup Coordinator="Rear"><ZoneGroupMember UUID="Rear" ZoneName="Rear"/></ZoneGroup></ZoneGroups>`
	answerSearches(t, rear)
	lists, _ := startSearch(t)
	eventually(t, "the speaker", func() bool { return lists.get() != "" })
	rear.set(func() {
		rear.topology = `<ZoneGroups><ZoneGroup Coordinator="Bar"><ZoneGroupMember UUID="Bar" ZoneName="TV"><Satellite UUID="Rear" ZoneName="TV" Invisible="1"/></ZoneGroupMember></ZoneGroup></ZoneGroups>`
	})
	eventually(t, "an empty list", func() bool { return lists.get() == "" })
}

func TestASpeakerWithoutAKnownGroupIsNotListed(t *testing.T) {
	d := &upnpDevice{id: "RINCON_1", sonos: true, services: map[string]upnpService{svcTopology: {}}}
	if devs := renderers([]searchAnswer{{dev: d}}); len(devs) != 0 {
		t.Errorf("listed %v", devs)
	}
	delete(d.services, svcTopology)
	if devs := renderers([]searchAnswer{{dev: d}}); len(devs) != 1 {
		t.Error("a speaker that has no groups at all is missing")
	}
}

func TestADeviceMissesOneRound(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.hears = func(round int) bool { return round != 3 }
	rounds := answerSearches(t, f).rounds
	lists, _ := startSearch(t)
	eventually(t, "some rounds", func() bool { return rounds() >= 6 })
	if got := lists.all(); len(got) != 1 || got[0] == "" {
		t.Errorf("lists %q", got)
	}
}

// twins are two devices with the same id. In the order of their addresses the
// second comes first.
func twins(t *testing.T) (first, second *fakeRenderer) {
	first, second = newFakeRenderer(t, "Study", false), newFakeRenderer(t, "Study", false)
	if first.location() < second.location() {
		first, second = second, first
	}
	return first, second
}

func TestADeviceComesBackAtAnotherAddress(t *testing.T) {
	old, now := twins(t)
	now.hears = func(round int) bool { return round > 1 }
	answerSearches(t, old, now)
	ssdp.every = time.Hour // so that the old address isn't forgotten for its silence
	lists, again := startSearch(t)
	eventually(t, "the old address", func() bool { return strings.HasPrefix(lists.at("dlna:Study"), old.URL) })
	old.set(func() { old.hangup = true })
	old.Close()
	again <- struct{}{}
	eventually(t, "the new address", func() bool { return strings.HasPrefix(lists.at("dlna:Study"), now.URL) })
}

func TestTheFirstOfTwoDevicesWithOneIdCounts(t *testing.T) {
	real, copied := twins(t)
	copied.hears = func(round int) bool { return round > 1 }
	other := newFakeRenderer(t, "Other", false)
	other.hears = func(int) bool { return real.asked() > 1 } // once the first one was checked
	answerSearches(t, real, copied, other)
	ssdp.every = 5 * time.Second
	lists, again := startSearch(t)
	eventually(t, "the first one", func() bool { return lists.get() != "" })
	again <- struct{}{}
	eventually(t, "another device", func() bool { return strings.Contains(lists.get(), "Other") })
	if at := lists.at("dlna:Study"); !strings.HasPrefix(at, real.URL) || len(lists.all()) != 2 {
		t.Errorf("controlled at %s, want %s; lists %q", at, real.URL, lists.all())
	}
}

func TestWhichAddressOfADeviceStays(t *testing.T) {
	dev := func(id string) *upnpDevice { return &upnpDevice{id: id} }
	at := func(l string) string { return "http://192.168.1.9:" + l + "/" }
	read := func(f *foundDevices, l, id string, round int) []*foundDevice {
		return f.described(searchAnswer{location: at(l), dev: dev(id)}, round)
	}
	order := func(f *foundDevices) (l []string) {
		for _, a := range f.listed() {
			l = append(l, a.location)
		}
		return l
	}
	broken := searchAnswer{location: at("2"), err: errors.New("HTTP 404")}

	f := newFoundDevices()
	for _, l := range []string{"2", "1"} {
		f.answered(at(l), 1)
	}
	if check := read(f, "2", "a", 1); check != nil {
		t.Errorf("checks %v for a new device", check)
	}
	if check := read(f, "1", "a", 1); len(check) != 1 || check[0].location != at("2") {
		t.Errorf("checks %v when the id is found again", check)
	}
	if got := order(f); !slices.Equal(got, []string{at("2"), at("1")}) {
		t.Errorf("order %v, want the first one first", got)
	}
	// Its answer to the next search is missing while the other one's isn't.
	f.answered(at("1"), 2)
	if check := f.endRound(2); len(check) != 1 || check[0].location != at("2") {
		t.Errorf("checks %v after its silence", check)
	}
	if check := f.described(broken, 3); len(check) != 1 || len(f.at) != 2 {
		t.Errorf("checks %v, keeps %v after one failure", check, order(f))
	}
	if f.described(broken, 3); !slices.Equal(order(f), []string{at("1")}) {
		t.Errorf("keeps %v after two failures", order(f))
	}
	// One that is alone stays until it is silent for some rounds.
	for range 5 {
		f.described(searchAnswer{location: at("1"), err: broken.err}, 3)
	}
	if f.endRound(4); len(f.at) != 1 {
		t.Error("gone after failures, though it answers searches")
	}
	if f.endRound(5); len(f.at) != 0 {
		t.Error("kept though it is silent")
	}

	// Nobody at the old address: gone at once.
	f = newFoundDevices()
	for _, l := range []string{"1", "2"} {
		f.answered(at(l), 1)
		read(f, l, "a", 1)
	}
	f.described(searchAnswer{location: at("1"), err: fmt.Errorf("get: %w", &net.OpError{Op: "dial", Err: errors.New("no route to host")})}, 1)
	if !slices.Equal(order(f), []string{at("2")}) {
		t.Errorf("keeps %v though nobody is at the first address", order(f))
	}

	// Taking over an id later doesn't give a device its place.
	f = newFoundDevices()
	for _, l := range []string{"1", "2"} {
		f.answered(at(l), 1)
	}
	read(f, "1", "other", 1)
	read(f, "2", "a", 1)
	if check := read(f, "1", "a", 7); len(check) != 1 || !slices.Equal(order(f), []string{at("2"), at("1")}) {
		t.Errorf("order %v, checks %v", order(f), check)
	}
}

func TestADeviceIsRenamed(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	rounds := answerSearches(t, f).rounds
	ssdp.every = 100 * time.Millisecond
	lists, _ := startSearch(t)
	eventually(t, "found", func() bool { return lists.get() != "" })
	f.set(func() { f.noDescs = 1 << 20 }) // keeps its name while it doesn't describe itself
	end := rounds() + 2*rereadAfter
	eventually(t, "some rounds", func() bool { return rounds() >= end })
	if got := lists.all(); len(got) != 1 {
		t.Errorf("lists %q", got)
	}
	f.set(func() { f.name, f.udn, f.noDescs = "Office", "uuid:Study", 0 })
	eventually(t, "the new name", func() bool { return strings.Contains(lists.get(), "Office") })
}

// Media servers and routers answer too, and are of no use here.
func TestDescriptionsAreNotReadInEveryRound(t *testing.T) {
	for services, want := range map[string]int32{
		service("AVTransport", "/av"): 1,
		"":                            2, // it may have been starting
	} {
		var reads, atFive atomic.Int32
		f := &fakeRenderer{Server: httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reads.Add(1)
			io.WriteString(w, describeDevice("A", "uuid:1", services))
		}))}
		defer f.Close()
		f.hears = func(round int) bool {
			if round == 5 {
				atFive.CompareAndSwap(0, reads.Load())
			}
			return true
		}
		answerSearches(t, f)
		ssdp.every = 100 * time.Millisecond
		startSearch(t)
		eventually(t, "five rounds", func() bool { return atFive.Load() > 0 })
		if n := atFive.Load(); n != want {
			t.Errorf("read %d times in 4 rounds, want %d", n, want)
		}
	}
}

// crowd makes many devices on several hosts answer. Without a handler nothing
// is there to describe them, as when the sender of an answer is made up.
func crowd(t *testing.T, hosts, each int, handler http.Handler) (answer func(to net.Addr)) {
	t.Helper()
	port := "9"
	var ports []string
	var conns []net.PacketConn
	for i := range hosts {
		ip := fmt.Sprintf("127.0.1.%d", i+1)
		if handler != nil {
			ln, err := net.Listen("tcp4", ip+":0")
			if err != nil {
				t.Fatal(err)
			}
			srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: handler}}
			srv.Start()
			t.Cleanup(srv.Close)
			_, port, _ = net.SplitHostPort(ln.Addr().String())
		}
		conn, err := net.ListenPacket("udp4", ip+":0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conns = append(conns, conn)
		ports = append(ports, port)
	}
	return func(to net.Addr) {
		for i, conn := range conns {
			for j := range each {
				conn.WriteTo(foundAt(fmt.Sprintf("http://127.0.1.%d:%s/%d", i+1, ports[i], j)), to)
			}
		}
	}
}

func TestMadeUpAnswersDontKeepADeviceOut(t *testing.T) {
	for name, handler := range map[string]http.Handler{
		"nobody is there": nil,
		"no answer comes": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			s := answerSearches(t, f)
			s.also(crowd(t, 100, 3, handler))
			ssdp.every = time.Minute // in the first round, not when they have given up
			lists, _ := startSearch(t)
			eventually(t, "the device", func() bool { return lists.get() != "" })
		})
	}
}

// The sender of an answer picks the host and the path that are read.
func TestAFloodOfAnswersCausesFewRequests(t *testing.T) {
	var hits atomic.Int32
	victim := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); http.NotFound(w, r) })
	last := newFakeRenderer(t, "Study", false)
	s := answerSearches(t, last)
	s.also(crowd(t, 1, 300, victim))
	ssdp.every = time.Hour
	lists, again := startSearch(t)
	eventually(t, "a device after the flood", func() bool { return lists.get() != "" })
	for range 5 { // starts that wait for a device are still the same round
		n := s.rounds()
		// Asked until it is counted: one that gets the port of the last one isn't.
		eventually(t, "another search", func() bool {
			select {
			case again <- struct{}{}:
			default:
			}
			return s.rounds() > n
		})
	}
	eventually(t, "the requests are over", func() bool { n := hits.Load(); time.Sleep(50 * time.Millisecond); return n == hits.Load() })
	if n := hits.Load(); n < 2 || n > maxHostReads {
		t.Errorf("%d requests to one host, want at most %d", n, maxHostReads)
	}
}

// Descriptions that swap their ids look like devices that move all the time.
func TestSwappedIdsDontCauseEndlessRequests(t *testing.T) {
	var hits atomic.Int32
	var mu sync.Mutex
	reads := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		mu.Lock()
		n := reads[r.URL.Path]
		reads[r.URL.Path]++
		mu.Unlock()
		id := r.URL.Path[1:]
		if n > 0 {
			id = map[string]string{"a": "23", "b": "32", "c": "23"}[id][n%2 : n%2+1]
		}
		io.WriteString(w, describeDevice("A"+id, "uuid:"+id, service("AVTransport", "/av")))
	}))
	defer srv.Close()
	s := answerSearches(t)
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	s.also(func(to net.Addr) {
		for _, p := range []string{"/a", "/b", "/c"} {
			conn.WriteTo(foundAt(srv.URL+p), to)
		}
	})
	lists, _ := startSearch(t)
	eventually(t, "some rounds", func() bool { return s.rounds() >= 8 })
	n, rounds := int(hits.Load()), s.rounds()
	if limit := 3 * 3 * (rounds + 1); n > limit || len(lists.all()) > limit {
		t.Errorf("%d requests and %d lists in %d rounds, want at most %d", n, len(lists.all()), rounds, limit)
	}
}

func TestReadsOfNewAddressesAreCounted(t *testing.T) {
	f := newFoundDevices()
	asked := map[string]int{}
	total := 0
	flood := func(round int) {
		for path := range 40 {
			for host := range 1000 {
				ip := fmt.Sprintf("10.0.%d.%d", host/250, host%250+1)
				if e := f.answered(fmt.Sprintf("http://%s/%d?%d", ip, path, round), round); e != nil && e.due(round) && f.ask(e) {
					asked[ip]++
					total++
					f.described(searchAnswer{location: e.location, err: errors.New("HTTP 404")}, round)
				}
			}
		}
	}
	const each = maxEarlyReads + maxLateReads
	for round := 1; round <= 5; round++ {
		clear(asked)
		total = 0
		flood(round)
		for ip, n := range asked {
			if n > maxHostReads {
				t.Errorf("round %d: %s asked %d times", round, ip, n)
			}
		}
		if total < maxEarlyReads || total > each {
			t.Errorf("%d reads in round %d, want at most %d", total, round, each)
		}
		if len(f.at) > maxUnread {
			t.Errorf("%d addresses kept", len(f.at))
		}
		f.endRound(round)
	}

	// A home network has 254 hosts. Each is read twice whatever the others do.
	f = newFoundDevices()
	for path := range 40 {
		for host := range 253 {
			if e := f.answered(fmt.Sprintf("http://192.168.1.%d/%d", host+2, path), 1); e != nil {
				f.ask(e)
			}
		}
	}
	for path := range 2 {
		if e := f.answered(fmt.Sprintf("http://192.168.1.1/%d", path), 1); e == nil || !f.ask(e) {
			t.Error("no read left for another host")
		}
	}
}

// Anything can follow the address of a real device, which then gives the same
// description.
func TestAServerDescribesADeviceOnce(t *testing.T) {
	const server = "http://192.168.1.9:1400"
	f := newFoundDevices()
	read := func(link, id string, round int) []*foundDevice {
		f.answered(link, round)
		return f.described(searchAnswer{location: link, dev: &upnpDevice{id: id}}, round)
	}
	listed := func() (l []string) {
		for _, a := range f.listed() {
			l = append(l, a.location+" "+a.dev.id)
		}
		return l
	}
	first := server + "/desc.xml"
	if check := read(first, "a", 1); check != nil {
		t.Errorf("checks %v", check)
	}
	for i := range 10 {
		if check := read(fmt.Sprintf("%s?%d", first, i), "a", 1); check != nil {
			t.Errorf("checks %v", check)
		}
	}
	read(server+"/other.xml", "b", 1)
	want := []string{first + " a", server + "/other.xml b"}
	if got := listed(); !slices.Equal(got, want) {
		t.Errorf("listed %v", got)
	}
	if e := f.answered(first+"?1", 22); e.due(22) {
		t.Error("the copy is read again")
	}

	f.described(searchAnswer{location: first, dev: &upnpDevice{id: "a"}}, 19)

	// The device now describes itself at another address of the same server.
	f.answered(server+"/other.xml", 22)
	f.endRound(22)
	if got := listed(); !slices.Equal(got, []string{first + "?1 a", server + "/other.xml b"}) {
		t.Errorf("listed %v after the first address fell silent", got)
	}

	if e := f.at[first+"?1"]; !e.due(23) {
		t.Error("the address that took over isn't read, though more may have changed")
	}

	// Another device answers at the address that stood for the first one.
	read(first+"?2", "a", 23)
	read(first+"?1", "c", 23)
	if e := f.at[first+"?2"]; e == nil || e.copyOf != "" || !e.due(23) {
		t.Errorf("the other address of the first device: %+v", e)
	}
	read(first+"?1", "a", 23)

	// Another server on the same host is another matter: it could have restarted.
	if check := read("http://192.168.1.9:1500/desc.xml", "a", 23); len(check) != 1 {
		t.Errorf("checks %v", check)
	}
}

func TestADeviceThatIsStillStarting(t *testing.T) {
	var reads atomic.Int32
	f := &fakeRenderer{Server: httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reads.Add(1) == 1 {
			io.WriteString(w, describeDevice("A", "uuid:1", ""))
			return
		}
		io.WriteString(w, describeDevice("A", "uuid:1", service("AVTransport", "/av")))
	}))}
	defer f.Close()
	answerSearches(t, f)
	ssdp.every = time.Hour
	lists, again := startSearch(t)
	eventually(t, "the device in the round of a start that waits for it", func() bool {
		select {
		case again <- struct{}{}:
		default:
		}
		return lists.get() != ""
	})
}

// It isn't answering, and then not complete: neither is the end of it.
func TestADeviceThatStartsInSteps(t *testing.T) {
	f := newFoundDevices()
	const link = "http://192.168.1.9/desc.xml"
	e := f.answered(link, 1)
	f.described(searchAnswer{location: link, err: errors.New("HTTP 503")}, 1)
	f.described(searchAnswer{location: link, err: errors.New("no player"), unusable: true}, 1)
	if !e.due(2) {
		t.Error("not read again in the next round")
	}
	f.described(searchAnswer{location: link, err: errors.New("no player"), unusable: true}, 2)
	if e.due(3) || !e.due(2+rereadAfter) {
		t.Error("read in every round")
	}
}

// Someone presses play again and again while a TV starts, which takes longer
// than the reads of one round last.
func TestRepeatedStartsDontKeepADeviceOut(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.noDescs = 1 << 20
	answerSearches(t, f)
	lists, again := startSearch(t)
	press := func(until func() bool) func() bool {
		return func() bool {
			select {
			case again <- struct{}{}:
			default:
			}
			return until()
		}
	}
	eventually(t, "more reads than a round has", press(func() bool { return f.asked() > maxHostReads }))
	f.set(func() { f.noDescs = 0 })
	eventually(t, "the device", press(func() bool { return lists.get() != "" }))
}

func TestDevicesOfANetworkThatWasLeftAreForgotten(t *testing.T) {
	answerSearches(t, newFakeRenderer(t, "Study", false))
	ssdp.every = time.Hour
	var networks atomic.Value
	networks.Store([]netip.Prefix{loopback})
	asked := make(chan int, 100)
	ssdp.from = func() []netip.Prefix {
		n := networks.Load().([]netip.Prefix)
		asked <- len(n)
		return n
	}
	lists, _ := startSearch(t)
	eventually(t, "the device", func() bool { return lists.get() != "" })
	networks.Store([]netip.Prefix{}) // as between two access points
	for range 3 {
		for <-asked != 0 {
		}
	}
	if lists.get() == "" {
		t.Error("forgotten without another network")
	}
	networks.Store([]netip.Prefix{netip.MustParsePrefix("127.9.0.1/16")})
	eventually(t, "an empty list", func() bool { return lists.get() == "" })
}

func TestTheSearchHasALimit(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, describeDevice("A", "uuid:"+strings.ReplaceAll(r.Host+r.URL.Path, "/", "."), service("AVTransport", "/av")))
	})
	s := answerSearches(t)
	s.also(crowd(t, maxRenderers/maxPerHost+2, maxPerHost, handler))
	lists, _ := startSearch(t)
	size := func() int { return strings.Count(lists.get(), `"id"`) }
	eventually(t, "a full list", func() bool { return size() >= maxRenderers })
	end := s.rounds() + 2
	eventually(t, "two more rounds", func() bool { return s.rounds() >= end })
	if n := size(); n != maxRenderers {
		t.Errorf("%d devices, want %d", n, maxRenderers)
	}
}

// One host that answers for many devices must not keep the others out, and has
// room for a new address once another one failed.
func TestAHostCantFillTheSearch(t *testing.T) {
	f := newFoundDevices()
	answer := func(n int) bool {
		e := f.answered(fmt.Sprintf("http://192.168.1.66/%d", n), 1)
		return e != nil && f.ask(e)
	}
	for i := range 200 {
		answer(i)
	}
	if len(f.at) != maxPerHost {
		t.Errorf("%d descriptions kept", len(f.at))
	}
	f.described(searchAnswer{location: "http://192.168.1.66/3", err: errors.New("HTTP 404")}, 1)
	if !answer(300) || f.at["http://192.168.1.66/3"] != nil || len(f.at) != maxPerHost {
		t.Error("the one that failed keeps its place")
	}
}

func TestAnErrorOfADeviceIsShortInTheLog(t *testing.T) {
	logged := &syncBuffer{}
	log.SetOutput(logged)
	debug.Store(true)
	t.Cleanup(func() { log.SetOutput(os.Stderr); debug.Store(false) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "<"+strings.Repeat("A", 60<<10)+"/>")
	}))
	defer srv.Close()
	answerSearches(t, &fakeRenderer{Server: srv})
	startSearch(t)
	eventually(t, "a line in the log", func() bool { return strings.Contains(logged.String(), srv.URL) })
	if n := len(logged.String()); n > 4*maxLogged {
		t.Errorf("%d KB logged", n>>10)
	}

	// An answer that isn't HTTP is quoted in the error.
	before := len(logged.String())
	junk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			io.WriteString(conn, strings.Repeat("A", 60<<10)+"\r\n\r\n")
			conn.Close()
		}
	}))
	defer junk.Close()
	readGroup(t.Context(), &upnpDevice{services: map[string]upnpService{svcTopology: {typ: "x", control: junk.URL}}}, nil)
	if n := len(logged.String()) - before; n < 100 || n > 2*maxLogged {
		t.Errorf("%d bytes logged", n)
	}
}

// listener receives what a search sends instead of a device.
func listener(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(loopback.Addr(), 0)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	ssdp.addr = conn.LocalAddr().String()
	return conn
}

// next is the port the next message comes from.
func next(t *testing.T, conn *net.UDPConn) int {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	_, from, err := conn.ReadFromUDPAddrPort(make([]byte, 2048))
	if err != nil {
		t.Fatal(err)
	}
	return int(from.Port())
}

func TestNothingIsSentOnceTheSearchIsOff(t *testing.T) {
	answerSearches(t)
	conn := listener(t)
	ssdp.every = time.Second
	ctx, cancel := context.WithCancel(t.Context())
	wait := search(ctx, ssdp, ssdp.from(), make(chan searchAnswer))
	for range ssdpTargets {
		next(t, conn)
	}
	cancel()
	wait()
	conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	buf := make([]byte, 2048)
	if n, _, err := conn.ReadFrom(buf); err == nil {
		t.Errorf("sent again: %q", buf[:n])
	}
}

// Firewalls let in the answers to this one port only.
func TestTheSearchUsesItsPort(t *testing.T) {
	answerSearches(t)
	conn := listener(t)
	ssdp.every = time.Hour
	usual := listener(t) // a port that is free once this is closed
	ssdp.addr, ssdp.port = conn.LocalAddr().String(), usual.LocalAddr().(*net.UDPAddr).Port
	usual.Close()
	for range 200 { // the port is free again after each wait
		ctx, cancel := context.WithCancel(t.Context())
		wait := search(ctx, ssdp, ssdp.from(), make(chan searchAnswer))
		for range ssdpTargets {
			if port := next(t, conn); port != ssdp.port {
				t.Fatalf("searched from port %d, want %d", port, ssdp.port)
			}
		}
		cancel()
		wait()
	}

	taken, err := net.ListenPacket("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(ssdp.port)))
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	ctx, cancel := context.WithCancel(t.Context())
	wait := search(ctx, ssdp, ssdp.from(), make(chan searchAnswer))
	defer wait()
	defer cancel()
	next(t, conn)
}

// A device list that is closed and opened again, or closed right before a start.
func TestASearchWaitsForThePortOfTheLastOne(t *testing.T) {
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path=/nonexistent")
	answerSearches(t)
	starts, release := make(chan int, 100), make(chan struct{})
	n := 0
	ssdp.from = func() []netip.Prefix { // only one search at a time may call this
		n++
		starts <- n
		<-release
		return nil
	}
	h := newHelper()
	waitForSearches(t, h)
	c := newClient(io.Discard, nil)
	h.clients[c] = true
	h.setDiscovery(c, true)
	<-starts
	h.setDiscovery(c, false)
	h.setDiscovery(c, true)
	time.Sleep(100 * time.Millisecond)
	if len(starts) > 0 {
		t.Error("searched before the last search had ended")
	}
	close(release)
	<-starts
	h.setDiscovery(c, false)
}

func TestNetworksToSearch(t *testing.T) {
	const up = net.FlagUp | net.FlagMulticast
	cidr := func(list ...string) (addrs []net.Addr) {
		for _, s := range list {
			ip, n, err := net.ParseCIDR(s)
			if err != nil {
				t.Fatal(err)
			}
			addrs = append(addrs, &net.IPNet{IP: ip, Mask: n.Mask})
		}
		return addrs
	}
	for name, c := range map[string]struct {
		flags net.Flags
		addrs []net.Addr
		want  string
	}{
		"a home network":             {up | net.FlagBroadcast, cidr("192.168.1.2/24", "fe80::1/64", "2001:db8::1/64"), "[192.168.1.2/24]"},
		"two networks":               {up, cidr("169.254.7.7/16", "192.168.1.2/24", "10.0.0.2/8"), "[169.254.7.7/16 192.168.1.2/24 10.0.0.2/8]"},
		"two addresses in a network": {up, cidr("192.168.1.2/24", "192.168.1.3/24"), "[192.168.1.2/24]"},
		"an address on the internet": {up, cidr("93.184.216.34/24"), "[]"},
		"switched off":               {net.FlagMulticast, cidr("192.168.1.2/24"), "[]"},
		"no multicast":               {net.FlagUp, cidr("192.168.1.2/24"), "[]"},
		"a tunnel":                   {up | net.FlagPointToPoint, cidr("10.8.0.2/24"), "[]"},
		"this computer only":         {up | net.FlagLoopback, cidr("127.0.0.1/8"), "[]"},
	} {
		if got := fmt.Sprint(networksOf(c.flags, c.addrs)); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

// Rounds are too long to wait for the next one in the next tests.
func TestANetworkThatComesBackIsSearchedAtOnce(t *testing.T) {
	answerSearches(t, newFakeRenderer(t, "Study", false))
	var online atomic.Bool
	asked := make(chan struct{}, 100)
	ssdp.every = time.Hour
	ssdp.from = func() []netip.Prefix {
		on := online.Load()
		asked <- struct{}{}
		if on {
			return []netip.Prefix{loopback}
		}
		return nil
	}
	lists, _ := startSearch(t)
	<-asked
	online.Store(true)
	eventually(t, "found", func() bool { return lists.get() != "" })
}

// It asks right away and once more, for a device that is just starting.
func TestALookupDoesntWaitForTheNextRound(t *testing.T) {
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path=/nonexistent")
	f := newFakeRenderer(t, "Study", false)
	f.hears = func(round int) bool { return round > 2 }
	rounds := answerSearches(t, f).rounds
	ssdp.every = time.Hour
	h := newHelper()
	waitForSearches(t, h)
	c := newClient(io.Discard, nil)
	h.clients[c] = true
	h.setDiscovery(c, true)
	defer h.setDiscovery(c, false)
	eventually(t, "a search", func() bool { return rounds() == 1 })
	if d, ok := h.lookup("dlna:Study", anyDevice); !ok {
		t.Errorf("got %v", d)
	}
}

// A start can still be waiting for its device when the helper quits.
func TestNoSearchStartsWhileQuitting(t *testing.T) {
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path=/nonexistent")
	h := newHelper()
	waitForSearches(t, h)
	c := newClient(io.Discard, nil)
	h.clients[c] = true
	h.setDiscovery(c, true)
	h.shutdown()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lookups++
	h.updateDiscoveryLocked()
	if h.stopDiscover != nil {
		t.Error("searches")
		h.stopDiscover()
		h.stopDiscover = nil
	}
}

func TestTheDeviceOfACastIsForgottenWithTheListClosed(t *testing.T) {
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path=/nonexistent")
	h := newHelper()
	waitForSearches(t, h)
	c := newClient(io.Discard, nil)
	h.clients[c] = true
	h.setDiscovery(c, true)
	d := newFakeRenderer(t, "Study", false).device()
	h.setFound(t.Context(), "upnp", []device{d}, nil)
	s := newMediaSession(h, d, asSources("/a.mp3"), 0, queueOptions{})
	h.mu.Lock()
	h.sess = s
	h.mu.Unlock()
	listed := func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.devices[d.ID].ID != "" }
	h.setDiscovery(c, false)
	if !listed() {
		t.Error("gone during the cast")
	}
	h.endSession(s, "", nil)
	if listed() {
		t.Error("kept with an address that can be out of date by the next cast")
	}
}
