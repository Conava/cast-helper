package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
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
		"UTF-8":                       {declared("utf-8", "Café"), "Café"},
		"utf8":                        {declared("utf8", "Café"), "Café"},
		"Latin-1":                     {declared("ISO-8859-1", "Caf\xe9"), "Café"},
		"Latin-1 that is UTF-8":       {declared("ISO-8859-1", "Café"), "Café"},
		"windows-1252":                {declared("windows-1252", "Caf\xe9"), "Café"},
		"ASCII":                       {declared("us-ascii", "Cafe"), "Cafe"},
		"Latin-1 without a word":      {named("Caf\xe9"), "Café"},
		"one wrong byte":              {named("Küche \xe9"), "Küche é"},
		"a byte order mark":           {"\ufeff" + declared("utf-8", "Café"), "Café"},
		"a control character":         {named("Denon   \x01"), "Denon"},
		"a zero at the end":           {named("Café") + "\x00", "Café"},
		"a bare ampersand":            {named("Bang & Olufsen"), "Bang & Olufsen"},
		"an HTML entity":              {named("Living&nbsp;room"), "Living room"},
		"a hidden document type":      {"<!DOC\x00TYPE root>" + named("A"), ""},
		"a joiner between letters":    {named("می\u200cخواهم"), "می\u200cخواهم"},
		"a joiner in an emoji":        {named("TV \U0001F468\u200d\U0001F469"), "TV \U0001F468\u200d\U0001F469"},
		"other invisible characters":  {named("\u200d A\u00adB\u2066C\u200b \u200d"), "ABC"},
		"a character that is unknown": {named("A\ufffdB"), "A B"},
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
	if err := r.learn(t.Context()); err != nil {
		t.Fatal(err)
	}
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
	lan := netip.MustParseAddr("192.168.1.9")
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
		"from the internet": {netip.MustParseAddr("93.184.216.34"), "200 OK", "http://93.184.216.34/desc.xml", false},
	} {
		_, ok := parseSearchAnswer([]byte("HTTP/1.1 "+c.status+"\r\nLocation: "+c.location+"\r\n\r\n"), c.from)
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
		if link, ok := parseSearchAnswer([]byte(c.answer), lan); ok != c.want || ok && link != descriptionURL {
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
		case "/away":
			http.Redirect(w, r, elsewhere.URL, http.StatusFound)
		}
	}))
	defer srv.Close()
	for _, path := range []string{"/huge", "/away"} {
		if b, err := upnpGet(t.Context(), srv.URL+path); err == nil {
			t.Errorf("%s: read %d bytes", path, len(b))
		}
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
		"alone":                    {groups, "Kitchen", &sonosGroup{coordinator: "Kitchen", name: "Kitchen", speakers: 1}},
		"the coordinator":          {groups, "Living-room", both},
		"a follower":               {groups, "Hallway", both},
		"half of a stereo pair":    {groups, "Pair", both},
		"in no group":              {groups, "Bath", nil},
		"the format of older ones": {`<ZoneGroups>` + kitchen + `</ZoneGroups>`, "Kitchen", &sonosGroup{coordinator: "Kitchen", name: "Kitchen", speakers: 1}},
		"entities":                 {`<!DOCTYPE x []>` + groups, "Kitchen", nil},
		"nothing":                  {"", "Kitchen", nil},
	} {
		if got := parseGroup([]byte(c.xml), c.id); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, c.want)
		}
	}
}

// deviceLists collects what a search reports.
type deviceLists struct {
	mu   sync.Mutex
	last string
}

func (l *deviceLists) add(devs []device) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var names []string
	for _, d := range devs {
		b, _ := json.Marshal(map[string]any{"id": d.ID, "name": d.Name, "speakers": d.Speakers})
		names = append(names, string(b))
	}
	l.last = strings.Join(names, " ")
}

func (l *deviceLists) get() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last
}

// A start waits 6 seconds for its device, less than a round of the search.
func TestADescriptionThatFailsOnceIsReadAgainInTheSameRound(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.noDescs = 1
	answerSearches(t, f)
	ssdpEvery = 2 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	lists, done := &deviceLists{}, make(chan struct{})
	go func() { searchRenderers(ctx, lists.add); close(done) }()
	defer func() { cancel(); <-done }()
	time.Sleep(time.Second)
	if lists.get() == "" {
		t.Error("not found")
	}
}

func TestSearchFindsRenderersAndSonosGroups(t *testing.T) {
	receiver := newFakeRenderer(t, "Study receiver", false)
	living, hall := newFakeRenderer(t, "Living room", true), newFakeRenderer(t, "Hallway", true)
	living.topology = `<ZoneGroupState><ZoneGroups>` + kitchen + joined + `</ZoneGroups></ZoneGroupState>`
	hall.topology = living.topology
	answerSearches(t, receiver, living, hall)
	ctx, cancel := context.WithCancel(t.Context())
	lists, done := &deviceLists{}, make(chan struct{})
	go func() { searchRenderers(ctx, lists.add); close(done) }()
	defer func() { cancel(); <-done }()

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
	time.Sleep(2 * ssdpEvery)
	if !list(`{"id":"sonos:Living-room","name":"Living room","speakers":1}`)() {
		t.Errorf("list changed again: %s", lists.get())
	}
}

// One host that answers for many devices must not keep the others out.
func TestAHostCantFillTheSearch(t *testing.T) {
	found := foundDevices{}
	for i := range 200 {
		found.answered(fmt.Sprintf("http://192.168.1.66/%d", i), 1)
	}
	if found.answered("http://192.168.1.9/desc.xml", 1) == nil {
		t.Error("no room for another host")
	}
	if len(found) != maxPerHost+1 {
		t.Errorf("%d descriptions kept", len(found))
	}
}

func TestAFailedGroupRequestKeepsTheGroup(t *testing.T) {
	living, hall := newFakeRenderer(t, "Living room", true), newFakeRenderer(t, "Hallway", true)
	living.topology = `<ZoneGroups>` + joined + `</ZoneGroups>`
	hall.topology = living.topology
	answerSearches(t, living, hall)
	ctx, cancel := context.WithCancel(t.Context())
	var mu sync.Mutex
	var lists []string
	done := make(chan struct{})
	go func() {
		searchRenderers(ctx, func(devs []device) {
			mu.Lock()
			defer mu.Unlock()
			line := ""
			for _, d := range devs {
				line += d.Name + ";"
			}
			lists = append(lists, line)
		})
		close(done)
	}()
	get := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(lists) }
	eventually(t, "the group", func() bool { return len(get()) > 0 })
	for _, f := range []*fakeRenderer{living, hall} {
		f.set(func() { f.refuses["GetZoneGroupState"] = "501" })
	}
	time.Sleep(3 * ssdpEvery)
	cancel()
	<-done
	if got := get(); !slices.Equal(got, []string{"Living room + Hallway;"}) {
		t.Errorf("lists %q", got)
	}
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

func TestNothingIsSentOnceTheSearchIsOff(t *testing.T) {
	answerSearches(t)
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ssdpAddr, ssdpEvery = conn.LocalAddr().String(), time.Second
	ctx, cancel := context.WithCancel(t.Context())
	wait := search(ctx, make(chan searchAnswer))
	buf := make([]byte, 2048)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for range ssdpTargets {
		if _, _, err := conn.ReadFrom(buf); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	wait()
	conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, _, err := conn.ReadFrom(buf); err == nil {
		t.Errorf("sent again: %q", buf[:n])
	}
}

func TestTheDeviceOfACastIsForgottenWithTheListClosed(t *testing.T) {
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path=/nonexistent")
	h := newHelper()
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
