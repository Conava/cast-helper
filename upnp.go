package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// DLNA renderers and Sonos speakers speak UPnP. A multicast search (SSDP) gets
// the address of an XML description from each, the description names the
// addresses of its services, and SOAP requests to those control playback.
// Nothing they send is trusted: a device may only name addresses on itself,
// and every answer has a size and a time limit.

const (
	upnpTimeout = 5 * time.Second
	maxUPnPBody = 256 << 10
	// A round of the search has at most this many devices.
	maxRenderers = 64
	maxPerHost   = 16 // so that one can't take all of them, but a bridge fits
	maxUPnPName  = 100
	maxUPnPLink  = 2 << 10

	svcTransport   = "AVTransport"
	svcRendering   = "RenderingControl"
	svcConnection  = "ConnectionManager"
	svcTopology    = "ZoneGroupTopology"
	svcGroupVolume = "GroupRenderingControl"
)

// The search. Its answers come from a port of the device to the one it was
// sent from, so firewalls don't see them as answers: a fixed port can be opened.
var (
	ssdpAddr  = "239.255.255.250:1900"
	ssdpPort  = 47831
	ssdpFrom  = lanAddresses
	ssdpEvery = 10 * time.Second
)

var ssdpTargets = []string{"urn:schemas-upnp-org:device:MediaRenderer:1", "urn:schemas-upnp-org:device:ZonePlayer:1"}

// upnpDevice is one renderer or speaker from its description.
type upnpDevice struct {
	id       string
	name     string
	model    string
	host     string
	sonos    bool
	services map[string]upnpService
}

type upnpService struct{ typ, control, scpd string }

var serviceType = regexp.MustCompile(`^urn:schemas-upnp-org:service:(\w+):[1-9]$`)

// upnpClient ignores proxies and redirects, which could lead off the device.
// Some renderers mishandle kept connections.
var upnpClient = &http.Client{
	Timeout:       upnpTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport: &http.Transport{
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 64 << 10,
		DialContext:            (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
	},
}

func upnpDo(req *http.Request) (status int, body []byte, err error) {
	resp, err := upnpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxUPnPBody+1))
	if len(body) > maxUPnPBody {
		return 0, nil, fmt.Errorf("%s answered with more than %d KB", req.URL.Host, maxUPnPBody>>10)
	}
	// Some promise a longer answer than they send, so a complete one counts.
	if err != nil && decodeXML(body, &struct{}{}) != nil {
		return 0, nil, err
	}
	return resp.StatusCode, body, nil
}

func upnpGet(ctx context.Context, link string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	status, body, err := upnpDo(req)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%s answered HTTP %d", req.URL.Host, status)
	}
	return body, nil
}

// decodeXML reads XML as devices write it: in Latin-1 whatever it says, or with
// control characters and a bare & in names.
func decodeXML(data []byte, v any) error {
	text := make([]byte, 0, len(data))
	for len(data) > 0 {
		r, n := utf8.DecodeRune(data)
		if r == utf8.RuneError && n == 1 {
			r = rune(data[0]) // a byte of Latin-1 is its code point
		}
		if r >= ' ' || r == '\t' || r == '\n' || r == '\r' {
			text = utf8.AppendRune(text, r)
		}
		data = data[n:]
	}
	if bytes.Contains(text, []byte("<!DOCTYPE")) {
		return errors.New("XML with a document type")
	}
	d := xml.NewDecoder(bytes.NewReader(text))
	d.Strict, d.Entity = false, xml.HTMLEntity
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil } // it is UTF-8 by now
	return d.Decode(v)
}

// Letters of some languages and parts of an emoji are held together by these.
const joiners = "\u200c\u200d"

// cleanText makes a name from the network fit for lists and logs.
func cleanText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) && !strings.ContainsRune(joiners, r) {
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == unicode.ReplacementChar || !unicode.IsGraphic(r) && !strings.ContainsRune(joiners, r)
	}), " ")
	s = strings.Trim(s, " "+joiners)
	if r := []rune(s); len(r) > maxUPnPName {
		s = string(r[:maxUPnPName-1]) + "…"
	}
	return s
}

// onDevice resolves an address a device names, and refuses any on another host.
func onDevice(base *url.URL, ref, host string) (string, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" || len(ref) > maxUPnPLink {
		return "", false
	}
	// Some name a path like _urn:schemas-upnp-org:service:AVTransport_control,
	// which looks like it starts with a scheme.
	if i := strings.IndexAny(ref, ":/?#"); i >= 0 && ref[i] == ':' && !strings.HasPrefix(ref[i:], "://") {
		ref = "./" + ref
	}
	u, err := base.Parse(ref)
	if err != nil || u.Scheme != "http" || u.Hostname() != host || u.User != nil {
		return "", false
	}
	link := u.String()
	return link, len(link) <= maxUPnPLink
}

type xmlDevice struct {
	Type     string       `xml:"deviceType"`
	Name     string       `xml:"friendlyName"`
	Model    string       `xml:"modelName"`
	UDN      string       `xml:"UDN"`
	Room     string       `xml:"roomName"`
	Services []xmlService `xml:"serviceList>service"`
	Devices  []xmlDevice  `xml:"deviceList>device"`
}

type xmlService struct {
	Type    string `xml:"serviceType"`
	Control string `xml:"controlURL"`
	SCPD    string `xml:"SCPDURL"`
}

// usable returns the services of x that are needed here and on its host.
func (x xmlDevice) usable(base *url.URL, host string) map[string]upnpService {
	services := map[string]upnpService{}
	for _, s := range x.Services {
		typ := strings.TrimSpace(s.Type)
		m := serviceType.FindStringSubmatch(typ)
		if m == nil || !slices.Contains(usedServices, m[1]) {
			continue
		}
		control, ok := onDevice(base, s.Control, host)
		if _, known := services[m[1]]; !ok || known {
			continue
		}
		scpd, _ := onDevice(base, s.SCPD, host)
		services[m[1]] = upnpService{typ: typ, control: control, scpd: scpd}
	}
	return services
}

var usedServices = []string{svcTransport, svcRendering, svcConnection, svcTopology, svcGroupVolume}

var plainID = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// parseDescription reads the description found at location.
func parseDescription(location string, data []byte) (*upnpDevice, error) {
	base, err := url.Parse(location)
	if err != nil {
		return nil, err
	}
	var doc struct {
		XMLName xml.Name  `xml:"root"`
		URLBase string    `xml:"URLBase"`
		Device  xmlDevice `xml:"device"`
	}
	if err := decodeXML(data, &doc); err != nil {
		return nil, err
	}
	host := base.Hostname()
	if link, ok := onDevice(base, doc.URLBase, host); ok {
		base, _ = url.Parse(link)
	}
	root := doc.Device
	d := &upnpDevice{host: host, sonos: strings.Contains(root.Type, ":ZonePlayer:")}
	// The player can be in a device inside the root device, next to others like
	// a media server, whose ConnectionManager lists nothing it could play.
	var player xmlDevice
	isRenderer := false
	var find func(x xmlDevice)
	find = func(x xmlDevice) {
		if typed := strings.Contains(x.Type, ":MediaRenderer:"); d.services == nil || typed && !isRenderer {
			if services := x.usable(base, host); services[svcTransport].control != "" {
				player, isRenderer, d.services = x, typed, services
			}
		}
		for _, inner := range x.Devices {
			find(inner)
		}
	}
	find(root)
	if d.services == nil {
		return nil, errors.New("no usable AVTransport service")
	}
	for name, s := range root.usable(base, host) {
		if _, ok := d.services[name]; !ok {
			d.services[name] = s // Sonos has its groups there
		}
	}
	named := player
	if d.sonos {
		named = root
	}
	d.id = strings.TrimPrefix(strings.TrimSpace(named.UDN), "uuid:")
	if !plainID.MatchString(d.id) {
		return nil, errors.New("no usable device id")
	}
	d.model = cleanText(named.Model)
	d.name = cleanText(named.Name)
	if room := cleanText(root.Room); d.sonos && room != "" {
		d.name = room
	}
	for _, name := range []string{d.model, host} {
		if d.name == "" {
			d.name = name
		}
	}
	return d, nil
}

// upnpError is a refusal by a device that did answer.
type upnpError struct {
	action string
	code   int
	text   string
}

func (e *upnpError) Error() string { return fmt.Sprintf("%s: %s (%d)", e.action, e.text, e.code) }

// refused tells a device that answered with an error from one that didn't answer.
func refused(err error) bool {
	var e *upnpError
	return errors.As(err, &e)
}

// call runs one action with pairs of argument names and values, and returns
// what the device answered.
func (s upnpService) call(ctx context.Context, action string, args ...string) (map[string]string, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="utf-8"?>`+
		`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">`+
		`<s:Body><u:%s xmlns:u="%s">`, action, s.typ)
	for i := 0; i+1 < len(args); i += 2 {
		b.WriteString("<" + args[i] + ">")
		xml.EscapeText(&b, []byte(args[i+1]))
		b.WriteString("</" + args[i] + ">")
	}
	fmt.Fprintf(&b, `</u:%s></s:Body></s:Envelope>`, action)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.control, &b)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header["SOAPACTION"] = []string{`"` + s.typ + "#" + action + `"`} // some devices match its case
	status, body, err := upnpDo(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	var env struct {
		Body struct {
			Fault *struct {
				Code string `xml:"detail>UPnPError>errorCode"`
				Text string `xml:"detail>UPnPError>errorDescription"`
			} `xml:"Fault"`
			Answer struct {
				Args []struct {
					XMLName xml.Name
					Value   string `xml:",chardata"`
				} `xml:",any"`
			} `xml:",any"`
		} `xml:"Body"`
	}
	xmlErr := decodeXML(body, &env)
	if fault := env.Body.Fault; fault != nil || status != http.StatusOK { // some refuse with HTTP 200
		e := &upnpError{action, status, "refused"}
		if fault != nil {
			if code, err := strconv.Atoi(strings.TrimSpace(fault.Code)); err == nil {
				e.code = code
			}
			e.text = cmp.Or(cleanText(fault.Text), e.text)
		}
		return nil, e
	}
	// Some answer nothing to a command that has no results.
	if xmlErr != nil && (strings.HasPrefix(action, "Get") || len(bytes.TrimSpace(body)) > 0) {
		return nil, &upnpError{action, status, "unreadable answer"}
	}
	out := map[string]string{}
	for _, a := range env.Body.Answer.Args {
		out[a.XMLName.Local] = a.Value
	}
	return out, nil
}

// lanAddresses are this computer's IPv4 addresses on networks that can have
// renderers.
func lanAddresses() (addrs []netip.Addr) {
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagMulticast == 0 || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		list, _ := i.Addrs()
		for _, a := range list {
			if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() && onLAN(p.Addr()) {
				addrs = append(addrs, p.Addr())
				break
			}
		}
	}
	return addrs
}

func onLAN(a netip.Addr) bool { return a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLoopback() }

// parseSearchAnswer returns where the device that sent an answer describes
// itself. It has to be on that device. Many answers aren't proper HTTP, so only
// the two lines that count are read.
func parseSearchAnswer(data []byte, from netip.Addr) (location string, ok bool) {
	first, headers, _ := strings.Cut(string(data), "\n")
	if status := strings.Fields(first); len(status) < 2 || !strings.HasPrefix(status[0], "HTTP/") || status[1] != "200" || !onLAN(from) {
		return "", false
	}
	for line := range strings.Lines(headers) {
		if name, value, _ := strings.Cut(line, ":"); strings.EqualFold(strings.TrimSpace(name), "Location") {
			return onDevice(&url.URL{}, value, from.String())
		}
	}
	return "", false
}

type searchAnswer struct {
	location string
	dev      *upnpDevice // nil for an answer whose description isn't read yet
	group    *sonosGroup
	err      error
}

type foundDevice struct {
	searchAnswer
	round  int // the last one it answered in
	read   int // the last one its description was read in
	tries  int // to read it in this round
	asking bool
}

type foundDevices map[string]*foundDevice // by the address of the description

// answered notes that a device answered in a round, nil when there is no room.
func (f foundDevices) answered(location string, round int) *foundDevice {
	e := f[location]
	if e == nil {
		same := 0
		for l := range f {
			if hostOf(l) == hostOf(location) {
				same++
			}
		}
		if len(f) >= maxRenderers || same >= maxPerHost {
			return nil
		}
		e = &foundDevice{searchAnswer: searchAnswer{location: location}}
		f[location] = e
	}
	if e.round != round {
		e.round, e.tries = round, 0
	}
	return e
}

func hostOf(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// searchRenderers reports the renderers and speakers on the network on every
// change until ctx ends.
func searchRenderers(ctx context.Context, onChange func([]device)) {
	found := foundDevices{}
	answers := make(chan searchAnswer, maxRenderers)
	last := []device{}
	report := func() {
		var known []searchAnswer
		for _, e := range found {
			if e.dev != nil {
				known = append(known, e.searchAnswer)
			}
		}
		if devs := renderers(known); !reflect.DeepEqual(devs, last) {
			last = devs
			onChange(devs)
		}
	}
	for round := 1; ctx.Err() == nil; round++ {
		roundCtx, cancel := context.WithTimeout(ctx, ssdpEvery)
		wait := search(roundCtx, answers)
		for roundCtx.Err() == nil {
			select {
			case <-roundCtx.Done():
			case a := <-answers:
				if a.dev == nil && a.err == nil {
					e := found.answered(a.location, round)
					if e == nil {
						continue
					}
					// Sonos groups change, other descriptions don't.
					if !e.asking && e.read != round && e.tries < 3 && (e.dev == nil || e.dev.sonos) {
						e.asking = true
						e.tries++
						go func() {
							a := describe(ctx, a.location)
							select {
							case answers <- a:
							case <-ctx.Done():
							}
						}()
					}
					continue
				}
				e := found[a.location]
				if e == nil {
					continue // gone meanwhile
				}
				e.asking = false
				if a.err != nil {
					debugf("renderers: %s: %v", a.location, a.err)
					continue
				}
				if a.group == nil {
					a.group = e.group // it didn't say, so nothing is known to have changed
				}
				e.dev, e.group, e.read = a.dev, a.group, round
				report()
			}
		}
		cancel()
		wait()
		for loc, e := range found {
			if round-e.round >= 3 {
				delete(found, loc)
			}
		}
		report()
	}
}

func describe(ctx context.Context, location string) searchAnswer {
	a := searchAnswer{location: location}
	data, err := upnpGet(ctx, location)
	if err != nil {
		a.err = err
		return a
	}
	if a.dev, a.err = parseDescription(location, data); a.err == nil && a.dev.sonos {
		a.group = readGroup(ctx, a.dev)
	}
	return a
}

// search asks from every network and passes the answers on until ctx ends. wait
// returns once its ports are free again.
func search(ctx context.Context, answers chan<- searchAnswer) (wait func()) {
	var reading sync.WaitGroup
	to, err := net.ResolveUDPAddr("udp4", ssdpAddr)
	if err != nil {
		return reading.Wait
	}
	for _, from := range ssdpFrom() {
		// The address picks the network the search goes out on.
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: from.AsSlice(), Port: ssdpPort})
		if err != nil {
			conn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: from.AsSlice()})
		}
		if err != nil {
			debugf("renderers: %v", err)
			continue
		}
		go func() {
			defer conn.Close()
			for range 2 { // UDP gets lost
				for _, target := range ssdpTargets {
					conn.WriteToUDP(fmt.Appendf(nil, "M-SEARCH * HTTP/1.1\r\nHOST: %s\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: %s\r\n\r\n", ssdpAddr, target), to)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(ssdpEvery / 10):
				}
			}
			<-ctx.Done()
		}()
		reading.Go(func() {
			buf := make([]byte, 8<<10)
			for {
				n, from, err := conn.ReadFromUDPAddrPort(buf)
				if err != nil {
					return
				}
				location, ok := parseSearchAnswer(buf[:n], from.Addr().Unmap())
				if !ok {
					continue
				}
				select {
				case answers <- searchAnswer{location: location}:
				case <-ctx.Done():
				}
			}
		})
	}
	return reading.Wait
}

// renderers turns the descriptions into the entries of the device list, one
// per group of Sonos speakers.
func renderers(found []searchAnswer) []device {
	slices.SortFunc(found, func(a, b searchAnswer) int { return strings.Compare(a.location, b.location) })
	devs := []device{}
	for _, f := range found {
		d := device{Name: f.dev.name, Model: f.dev.model, Protocol: "dlna", Host: f.dev.host, upnp: f.dev}
		if f.dev.sonos {
			d.Protocol = "sonos"
			_, grouped := f.dev.services[svcTopology]
			switch g := f.group; {
			case g == nil && grouped, g != nil && g.coordinator != f.dev.id:
				continue // unknown yet, or part of another one
			case g != nil:
				d.Name, d.Speakers = g.name, g.speakers
			}
		}
		d.ID, d.Protocols = d.Protocol+":"+f.dev.id, []string{d.Protocol}
		if !slices.ContainsFunc(devs, func(o device) bool { return o.ID == d.ID }) {
			devs = append(devs, d)
		}
	}
	return devs
}
