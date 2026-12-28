package main

import (
	"cmp"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Tests never search the real network.
func init() {
	ssdp.from = func() []netip.Prefix { return nil }
	rendererPoll = 20 * time.Millisecond
}

// fakeRenderer is a DLNA renderer or a Sonos speaker on loopback. It fetches
// what it is given like a real one, and plays it as far as the test says.
type fakeRenderer struct {
	*httptest.Server
	udn, name string
	sonos     bool
	topology  string // Sonos: the groups it reports

	mu       sync.Mutex
	sink     string // what GetProtocolInfo lists
	delay    time.Duration
	hangup   bool                 // stops answering
	onlyStop bool                 // answers nothing but Stop
	status   string               // CurrentTransportStatus, OK when empty
	noDescs  int                  // how often it fails to describe itself first
	descs    int                  // how often it was asked to
	hears    func(round int) bool // whether it answers the search, always when nil
	refuses  map[string]string    // action -> error code
	hideURI  bool                 // doesn't report what it plays
	staleURI string               // reports this instead
	deaf     bool                 // never fetches what it is given
	state    string
	uri      string
	meta     string
	next     string
	pos      float64
	duration float64
	volume   int
	calls    []string // actions in order, without the ones that only read
	fetched  []fetch
}

type fetch struct {
	status      int
	contentType string
	features    string
	body        string
}

func newFakeRenderer(t *testing.T, name string, sonos bool) *fakeRenderer {
	t.Helper()
	f := &fakeRenderer{udn: "uuid:" + strings.ReplaceAll(name, " ", "-"), name: name, sonos: sonos, state: "NO_MEDIA_PRESENT",
		sink: "http-get:*:audio/mpeg:*,http-get:*:audio/x-flac:*", duration: 100, volume: 20, refuses: map[string]string{}}
	f.Server = httptest.NewServer(f)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeRenderer) location() string { return f.URL + "/desc.xml" }

func (f *fakeRenderer) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeRenderer) did() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// asked is how often it was asked to describe itself.
func (f *fakeRenderer) asked() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.descs
}

func (f *fakeRenderer) device() device {
	d, err := parseDescription(f.location(), []byte(f.description()))
	if err != nil {
		panic(err)
	}
	return renderers([]searchAnswer{{location: f.location(), dev: d, group: &sonosGroup{coordinator: d.id, name: d.name, speakers: 1}}})[0]
}

func service(name, control string) string {
	return fmt.Sprintf(`<service><serviceType>urn:schemas-upnp-org:service:%s:1</serviceType><controlURL>%s</controlURL><SCPDURL>/scpd/%s</SCPDURL></service>`, name, control, name)
}

func (f *fakeRenderer) description() string {
	player := service("AVTransport", "/ctl/AVTransport") + service("RenderingControl", "/ctl/RenderingControl") + service("ConnectionManager", "/ctl/ConnectionManager")
	if f.sonos {
		return fmt.Sprintf(`<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device>
<deviceType>urn:schemas-upnp-org:device:ZonePlayer:1</deviceType><friendlyName>127.0.0.1 - Sonos One</friendlyName><modelName>Sonos One</modelName>
<UDN>%s</UDN><roomName>%s</roomName><serviceList>%s</serviceList><deviceList><device><deviceType>urn:schemas-upnp-org:device:MediaServer:1</deviceType>
<friendlyName>Media Server</friendlyName><UDN>%s_MS</UDN><serviceList>%s</serviceList></device><device><deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
<friendlyName>Renderer</friendlyName><UDN>%s_MR</UDN><serviceList>%s</serviceList></device></deviceList></device></root>`,
			f.udn, html.EscapeString(f.name), service("ZoneGroupTopology", "/ctl/ZoneGroupTopology"),
			f.udn, service("ContentDirectory", "/server/ContentDirectory")+service("ConnectionManager", "/server/ConnectionManager"),
			f.udn, player+service("GroupRenderingControl", "/ctl/GroupRenderingControl"))
	}
	return fmt.Sprintf(`<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device>
<deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType><friendlyName>%s</friendlyName><modelName>Receiver 1</modelName>
<UDN>%s</UDN><serviceList>%s</serviceList></device></root>`, html.EscapeString(f.name), f.udn, player)
}

var soapArg = regexp.MustCompile(`(?s)<(\w+)>([^<]*)</\w+>`)

func (f *fakeRenderer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	delay, hangup := f.delay, f.hangup || f.onlyStop && !strings.HasSuffix(r.Header.Get("Soapaction"), `#Stop"`)
	f.mu.Unlock()
	time.Sleep(delay)
	if hangup {
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close()
		return
	}
	switch {
	case r.URL.Path == "/desc.xml" && f.failsNow():
		http.Error(w, "still starting", http.StatusServiceUnavailable)
		return
	case r.URL.Path == "/desc.xml":
		io.WriteString(w, f.description())
		return
	case r.URL.Path == "/scpd/RenderingControl":
		io.WriteString(w, `<scpd xmlns="urn:schemas-upnp-org:service-1-0"><serviceStateTable><stateVariable><name>Mute</name></stateVariable>`+
			`<stateVariable><name>Volume</name><allowedValueRange><minimum>0</minimum><maximum>50</maximum></allowedValueRange></stateVariable></serviceStateTable></scpd>`)
		return
	}
	body, _ := io.ReadAll(r.Body)
	args := map[string]string{}
	for _, m := range soapArg.FindAllStringSubmatch(string(body), -1) {
		args[m[1]] = html.UnescapeString(m[2])
	}
	typ, action, _ := strings.Cut(strings.Trim(r.Header.Get("Soapaction"), `"`), "#")
	out, code := f.act(action, args)
	if r.URL.Path == "/server/ConnectionManager" { // the music library of a Sonos speaker plays nothing itself
		out = map[string]string{"Source": "http-get:*:audio/mpeg:*", "Sink": ""}
	}
	if code != "" {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><faultcode>s:Client</faultcode><detail>`+
			`<UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%s</errorCode><errorDescription>No</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`, code)
		return
	}
	fmt.Fprintf(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:%sResponse xmlns:u="%s">`, action, typ)
	for k, v := range out {
		fmt.Fprintf(w, "<%s>%s</%s>", k, html.EscapeString(v), k)
	}
	fmt.Fprintf(w, "</u:%sResponse></s:Body></s:Envelope>", action)
}

func (f *fakeRenderer) failsNow() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.descs++
	f.noDescs--
	return f.noDescs >= 0
}

func (f *fakeRenderer) act(action string, args map[string]string) (out map[string]string, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(action, "Get") {
		call := action
		for _, k := range []string{"Target", "DesiredVolume"} {
			if args[k] != "" {
				call += " " + args[k]
			}
		}
		f.calls = append(f.calls, call)
	}
	if code := f.refuses[action]; code != "" {
		return nil, code
	}
	switch action {
	case "GetProtocolInfo":
		return map[string]string{"Source": "", "Sink": f.sink}, ""
	case "GetTransportInfo":
		return map[string]string{"CurrentTransportState": f.state, "CurrentTransportStatus": cmp.Or(f.status, "OK"), "CurrentSpeed": "1"}, ""
	case "GetPositionInfo":
		uri := f.uri
		if f.hideURI {
			uri = "NOT_IMPLEMENTED"
		} else if f.staleURI != "" {
			uri = f.staleURI
		}
		return map[string]string{"TrackDuration": upnpClock(f.duration), "RelTime": upnpClock(f.pos), "TrackURI": uri}, ""
	case "GetVolume", "GetGroupVolume":
		return map[string]string{"CurrentVolume": fmt.Sprint(f.volume)}, ""
	case "GetZoneGroupState":
		return map[string]string{"ZoneGroupState": f.topology}, ""
	case "SetVolume", "SetGroupVolume":
		fmt.Sscan(args["DesiredVolume"], &f.volume)
	case "SetAVTransportURI":
		f.uri, f.meta, f.next, f.pos, f.state = args["CurrentURI"], args["CurrentURIMetaData"], "", 0, "STOPPED"
	case "SetNextAVTransportURI":
		f.next = args["NextURI"]
	case "Play":
		if f.state != "PAUSED_PLAYBACK" && !f.deaf {
			go f.fetch(f.uri, "")
		}
		f.state = "PLAYING"
	case "Pause":
		f.state = "PAUSED_PLAYBACK"
	case "Stop":
		f.state = "STOPPED"
	case "Seek":
		var h, m, s int
		fmt.Sscanf(args["Target"], "%d:%d:%d", &h, &m, &s)
		f.pos = float64(h*3600 + m*60 + s)
	case "SnapshotGroupVolume":
	default:
		return nil, "401"
	}
	return nil, ""
}

func (f *fakeRenderer) fetch(link, rangeHeader string) {
	req, err := http.NewRequest(http.MethodGet, link, nil)
	if err != nil {
		return
	}
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	f.set(func() {
		f.fetched = append(f.fetched, fetch{resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("contentFeatures.dlna.org"), string(body)})
	})
}

// finish plays the current song to its end, and goes on with the next one when
// it has been told of it.
func (f *fakeRenderer) finish(t *testing.T) {
	t.Helper()
	f.set(func() { f.pos = f.duration - 1 })
	time.Sleep(5 * rendererPoll)
	f.set(func() {
		if f.next == "" {
			f.state = "STOPPED"
			return
		}
		f.uri, f.next, f.pos = f.next, "", 0
		go f.fetch(f.uri, "")
	})
}

// loopback is where tests search.
var loopback = netip.MustParsePrefix("127.0.0.1/8")

// searches counts the rounds of a search on loopback. Each has its own port.
type searches struct {
	mu     sync.Mutex
	count  int
	last   net.Addr
	before func(to net.Addr)
}

// also makes others answer, ahead of the fakes.
func (s *searches) also(answer func(to net.Addr)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.before = answer
}

func (s *searches) rounds() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.count
}

// answerSearches makes the fakes answer a search on loopback instead of the
// real network.
func answerSearches(t *testing.T, fakes ...*fakeRenderer) *searches {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	was := ssdp
	ssdp = searchSettings{conn.LocalAddr().String(), 0, func() []netip.Prefix { return []netip.Prefix{loopback} }, 200 * time.Millisecond}
	t.Cleanup(func() {
		conn.Close()
		ssdp = was
	})
	s := &searches{}
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			if !strings.HasPrefix(string(buf[:n]), "M-SEARCH * HTTP/1.1\r\n") {
				continue
			}
			s.mu.Lock()
			if s.last == nil || s.last.String() != from.String() {
				s.count, s.last = s.count+1, from
			}
			round, before := s.count, s.before
			s.mu.Unlock()
			if before != nil {
				before(from)
			}
			for _, f := range fakes {
				f.mu.Lock()
				silent := f.hangup || f.hears != nil && !f.hears(round)
				f.mu.Unlock()
				if !silent {
					conn.WriteTo(foundAt(f.location()), from)
				}
			}
		}
	}()
	return s
}

// waitForSearches makes a test last until its searches have ended, so that they
// can't get in the way of the next one. The test has to end them itself.
func waitForSearches(t *testing.T, h *helper) {
	t.Helper()
	t.Cleanup(func() {
		eventually(t, "the search ends", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.stopDiscover == nil })
		h.mu.Lock()
		done := h.searchDone
		h.mu.Unlock()
		if done == nil {
			return
		}
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("something of the search still runs")
		}
	})
}

func foundAt(location string) []byte {
	return fmt.Appendf(nil, "HTTP/1.1 200 OK\r\nST: x\r\nLOCATION: %s\r\n\r\n", location)
}

func anyDevice(device) bool { return true }
