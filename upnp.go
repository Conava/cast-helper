package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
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
	"syscall"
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
	maxUPnPBody  = 256 << 10
	maxDescBody  = 64 << 10 // smaller, as many descriptions are read at once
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

var (
	upnpTimeout  = 5 * time.Second  // for questions
	orderTimeout = 30 * time.Second // some answer an order only once they have looked at the file
)

// The search. Its answers come from a port of the device to the one it was
// sent from, so firewalls don't see them as answers: a fixed port can be opened.
type searchSettings struct {
	addr  string
	port  int
	from  func() []netip.Prefix // this computer's address in each network to search
	every time.Duration         // how long a round takes
}

var ssdp = searchSettings{addr: "239.255.255.250:1900", port: 47831, from: lanNetworks, every: 10 * time.Second}

const (
	networkCheck = time.Second // how often the networks are compared
	rereadAfter  = 6           // rounds, for a description that rarely changes
	forgetAfter  = 3           // rounds without an answer

	// Whoever answers a search picks what is read next, so new addresses are
	// counted per round. The first two of a host have their own limit, so made up
	// hosts can't use up those of a real one.
	maxEarlyReads = 512
	maxLateReads  = 128
	maxHostReads  = maxPerHost + 8
	maxUnread     = 2 * (maxEarlyReads + maxLateReads) // some reads last into the next round
)

// Newer devices should answer a search for an older version, but not all do.
var ssdpTargets = []string{
	"urn:schemas-upnp-org:device:MediaRenderer:1",
	"urn:schemas-upnp-org:device:MediaRenderer:2",
	"urn:schemas-upnp-org:device:MediaRenderer:3",
	"urn:schemas-upnp-org:device:ZonePlayer:1",
}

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
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport: &http.Transport{
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 64 << 10,
		DialContext:            (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
	},
}

func upnpDo(req *http.Request, limit int64) (status int, body []byte, err error) {
	resp, err := upnpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(body)) > limit {
		return 0, nil, fmt.Errorf("%s answered with more than %d KB", req.URL.Host, limit>>10)
	}
	// Some promise a longer answer than they send, so a complete one counts.
	if err != nil && decodeXML(body, &struct{}{}) != nil {
		return 0, nil, err
	}
	return resp.StatusCode, body, nil
}

func upnpGet(ctx context.Context, link string) ([]byte, error) {
	return upnpRead(ctx, link, maxUPnPBody)
}

func upnpRead(ctx context.Context, link string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, upnpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	status, body, err := upnpDo(req, limit)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%s answered HTTP %d", req.URL.Host, status)
	}
	return body, nil
}

var charReference = regexp.MustCompile(`&#(?:x[0-9A-Fa-f]+|[0-9]+);`)

// inXML says whether XML allows a character.
func inXML(r rune) bool {
	return r == '\t' || r == '\n' || r == '\r' || r >= ' ' && r < 0xd800 || r > 0xdfff && r < 0xfffe || r > 0xffff && r <= unicode.MaxRune
}

// windows1252 are its characters from 0x80 to 0x9f. The rest is as in Latin-1.
var windows1252 = []rune("\u20ac\u0081\u201a\u0192\u201e\u2026\u2020\u2021\u02c6\u2030\u0160\u2039\u0152\u008d\u017d\u008f" +
	"\u0090\u2018\u2019\u201c\u201d\u2022\u2013\u2014\u02dc\u2122\u0161\u203a\u0153\u009d\u017e\u0178")

// decodeXML reads XML as devices write it: in Latin-1 or Windows-1252 whatever
// it says, or with control characters and a bare & in names.
func decodeXML(data []byte, v any) error {
	text := make([]byte, 0, len(data))
	for len(data) > 0 {
		r, n := utf8.DecodeRune(data)
		if r == utf8.RuneError && n == 1 {
			r = rune(data[0]) // a byte of Latin-1 is its code point
			if r >= 0x80 && r < 0xa0 {
				r = windows1252[r-0x80]
			}
		}
		if inXML(r) {
			text = utf8.AppendRune(text, r)
		}
		data = data[n:]
	}
	text = charReference.ReplaceAllFunc(text, func(ref []byte) []byte {
		digits, base := string(ref[2:len(ref)-1]), 10
		if digits[0] == 'x' {
			digits, base = digits[1:], 16
		}
		if n, err := strconv.ParseInt(digits, base, 32); err != nil || !inXML(rune(n)) {
			return nil
		}
		return ref
	})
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

// stillBusy tells a device that has a request but didn't answer in time from one
// that can't be reached.
func stillBusy(err error) bool {
	var op *net.OpError
	return errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &op) && op.Op == "dial")
}

// switchedOff tells a device that nothing reaches from one that is slow, or whose
// server is only just starting.
func switchedOff(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial" && !errors.Is(err, syscall.ECONNREFUSED)
}

// xmlText escapes the text of an element. Quotes stay as they are, since some
// Samsung TVs refuse the description of a song when they are escaped.
func xmlText(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return strings.NewReplacer("&#34;", `"`, "&#39;", "'").Replace(b.String())
}

// call runs one action with pairs of argument names and values, and returns
// what the device answered.
func (s upnpService) call(ctx context.Context, action string, args ...string) (map[string]string, error) {
	limit := upnpTimeout
	if strings.Contains(s.typ, ":"+svcTransport+":") && !strings.HasPrefix(action, "Get") {
		limit = orderTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var b bytes.Buffer
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="utf-8"?>`+
		`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">`+
		`<s:Body><u:%s xmlns:u="%s">`, action, s.typ)
	for i := 0; i+1 < len(args); i += 2 {
		b.WriteString("<" + args[i] + ">")
		b.WriteString(xmlText(args[i+1]))
		b.WriteString("</" + args[i] + ">")
	}
	fmt.Fprintf(&b, `</u:%s></s:Body></s:Envelope>`, action)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.control, &b)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header["SOAPACTION"] = []string{`"` + s.typ + "#" + action + `"`} // some devices match its case
	status, body, err := upnpDo(req, maxUPnPBody)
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

// lanNetworks are this computer's IPv4 addresses on networks that can have
// renderers.
func lanNetworks() (networks []netip.Prefix) {
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		addrs, _ := i.Addrs()
		networks = append(networks, networksOf(i.Flags, addrs)...)
	}
	return networks
}

// networksOf picks one address for each network of an interface.
func networksOf(flags net.Flags, addrs []net.Addr) (networks []netip.Prefix) {
	if flags&net.FlagUp == 0 || flags&net.FlagMulticast == 0 || flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
		return nil
	}
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err != nil || !p.Addr().Is4() || !onLAN(p.Addr()) {
			continue
		}
		if !slices.ContainsFunc(networks, func(o netip.Prefix) bool { return o.Masked() == p.Masked() }) {
			networks = append(networks, p)
		}
	}
	return networks
}

func onLAN(a netip.Addr) bool { return a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLoopback() }

// parseSearchAnswer returns where the device that sent an answer describes
// itself. The sender can be made up, so the address has to be on it and in the
// network that was searched. Many answers aren't proper HTTP, so only two lines
// are read.
func parseSearchAnswer(data []byte, from netip.Addr, network netip.Prefix) (location string, ok bool) {
	first, headers, _ := strings.Cut(string(data), "\n")
	if status := strings.Fields(first); len(status) < 2 || !strings.HasPrefix(status[0], "HTTP/") || status[1] != "200" || !onLAN(from) || !network.Contains(from) {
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
	unusable bool // err is about what the description says
}

// groupUnknown says whether a speaker has yet to tell its group.
func (a searchAnswer) groupUnknown() bool {
	if a.dev == nil || !a.dev.sonos || a.group != nil {
		return false
	}
	_, grouped := a.dev.services[svcTopology]
	return grouped
}

type foundDevice struct {
	searchAnswer
	host   string
	order  int // when it was first read with this id
	round  int // the last one it answered in
	read   int // the last one its description was read in, usable or not
	tries  int // to read it in this round
	fails  int // to read it since it last worked
	empty  int // of those, how many descriptions were unusable
	asking bool
	copyOf string // the address on the same server that already stands for this device
}

// foundDevices are the devices that answered.
type foundDevices struct {
	at          map[string]*foundDevice // by the address of the description
	reads       map[string]int          // of new addresses in this round, by host
	early, late int                     // the same over all hosts
}

func newFoundDevices() *foundDevices {
	return &foundDevices{at: map[string]*foundDevice{}, reads: map[string]int{}}
}

// due says whether the description is to be read after an answer. Sonos groups
// change often, the rest hardly ever. A device that is still starting may not
// describe its player yet, so an unusable description gets a second look soon.
func (e *foundDevice) due(round int) bool {
	if e.copyOf != "" {
		return false
	}
	wait := rereadAfter
	if e.dev == nil && e.empty == 1 || e.dev != nil && e.dev.sonos {
		wait = 1
	}
	return e.read == 0 || round-e.read >= wait || e.groupUnknown()
}

// hasReads says whether a new address on a host may be read in this round.
func (f *foundDevices) hasReads(host string) bool {
	if n := f.reads[host]; n >= 2 {
		return n < maxHostReads && f.late < maxLateReads
	}
	return f.early < maxEarlyReads
}

// ask notes that an entry is about to be read, unless it can't be now.
func (f *foundDevices) ask(e *foundDevice) bool {
	if e.asking || e.tries >= 3 || e.dev == nil && !f.hasReads(e.host) {
		return false
	}
	if e.dev == nil {
		if f.reads[e.host] < 2 {
			f.early++
		} else {
			f.late++
		}
		f.reads[e.host]++
	}
	e.asking = true
	e.tries++
	return true
}

// answered notes that a device answered in a round, nil when there is no room.
func (f *foundDevices) answered(location string, round int) *foundDevice {
	e := f.at[location]
	if e == nil {
		host := hostOf(location)
		if !f.hasReads(host) {
			return nil
		}
		unread, onHost := 0, 0
		var failed, failedOnHost *foundDevice
		for _, o := range f.at {
			if o.host == host {
				onHost++
			}
			if o.dev != nil {
				continue
			}
			unread++
			if !o.asking {
				failed = o
				if o.host == host {
					failedOnHost = o
				}
			}
		}
		full, replace := unread >= maxUnread, failed
		if onHost >= maxPerHost {
			full, replace = true, failedOnHost
		}
		if full && replace == nil {
			return nil
		}
		if full {
			delete(f.at, replace.location)
		}
		e = &foundDevice{searchAnswer: searchAnswer{location: location}, host: host}
		f.at[location] = e
	}
	e.round = round
	return e
}

// described takes in a description that was read, and returns the entries to
// read again because of it: a device can come back at another address, and a
// broken one can have the id of another. The one found first counts for as long
// as it still answers.
func (f *foundDevices) described(a searchAnswer, round int) (check []*foundDevice) {
	e := f.at[a.location]
	if e == nil {
		return nil // gone meanwhile
	}
	e.asking = false
	if a.err == nil && e.dev == nil {
		if o := f.sameServer(e, a.dev.id); o != nil {
			e.copyOf = o.location
			a.err, a.unusable = fmt.Errorf("the same device as %s", o.location), true
		} else if len(f.listed()) >= maxRenderers {
			a.err, a.unusable = errors.New("too many devices"), true
		}
	}
	if a.unusable {
		e.read = round
		e.empty++
	}
	if a.err != nil {
		debugf("renderers: %s: %.*v", a.location, maxLogged, a.err)
		e.fails++
		if len(f.others(e)) == 0 {
			return nil // it stays until it no longer answers searches
		}
		var op *net.OpError
		if e.fails > 1 || errors.As(a.err, &op) && op.Op == "dial" {
			f.remove(e)
			return nil
		}
		return []*foundDevice{e}
	}
	if e.dev == nil || e.dev.id != a.dev.id {
		e.order = 0
		for _, o := range f.at {
			e.order = max(e.order, o.order+1)
		}
		for _, o := range f.at {
			if o.copyOf == e.location { // of the device that was here before
				o.copyOf, o.read = "", 0
			}
		}
		e.dev = a.dev
		check = slices.DeleteFunc(f.others(e), func(o *foundDevice) bool { return o.dev == nil })
	}
	e.dev, e.group, e.read, e.fails, e.empty = a.dev, a.group, round, 0, 0
	return check
}

// sameServer finds the entry of a device that one server describes at several
// addresses. A made up answer only has to add something to a real address, so
// such a device takes a single place.
func (f *foundDevices) sameServer(e *foundDevice, id string) *foundDevice {
	for _, o := range f.at {
		if o != e && o.host == e.host && o.dev != nil && o.dev.id == id && serverOf(o.location) == serverOf(e.location) {
			return o
		}
	}
	return nil
}

// others are the entries with the same id at other addresses.
func (f *foundDevices) others(e *foundDevice) (others []*foundDevice) {
	for _, o := range f.at {
		if o != e && e.dev != nil && (o.copyOf == e.location || o.dev != nil && o.dev.id == e.dev.id) {
			others = append(others, o)
		}
	}
	return others
}

// remove forgets an entry. Another address on its server takes its place, and
// is read with its next answer, as more may have changed than the address.
func (f *foundDevices) remove(e *foundDevice) {
	delete(f.at, e.location)
	var next *foundDevice
	for _, o := range f.at {
		if o.copyOf == e.location && (next == nil || o.round > next.round) {
			next = o
		}
	}
	if next == nil {
		return
	}
	for _, o := range f.at {
		if o.copyOf == e.location {
			o.copyOf = next.location
		}
	}
	next.copyOf = ""
	next.dev, next.group, next.order, next.read, next.fails = e.dev, e.group, e.order, 0, 0
}

// endRound forgets what hasn't answered for a while, and returns the entries
// that were silent while another address of theirs answered.
func (f *foundDevices) endRound(round int) (check []*foundDevice) {
	for _, e := range slices.Collect(maps.Values(f.at)) {
		if round-e.round >= forgetAfter {
			f.remove(e)
		} else if e.round != round && slices.ContainsFunc(f.others(e), func(o *foundDevice) bool { return o.round == round }) {
			check = append(check, e)
		}
	}
	f.allowReads()
	return check
}

// allowReads starts counting them anew.
func (f *foundDevices) allowReads() {
	clear(f.reads)
	f.early, f.late = 0, 0
	for _, e := range f.at {
		e.tries = 0
	}
}

// retry is for a start that waits for its device, which may have just come up.
func (f *foundDevices) retry() {
	for _, e := range f.at {
		e.tries = 0
		if e.dev == nil {
			e.read = 0
		}
	}
}

// moved forgets the devices of networks this computer has left. Without any
// network it may only be between two access points.
func (f *foundDevices) moved(networks []netip.Prefix) {
	f.allowReads()
	if len(networks) == 0 {
		return
	}
	maps.DeleteFunc(f.at, func(_ string, e *foundDevice) bool {
		host, err := netip.ParseAddr(e.host)
		return err != nil || !slices.ContainsFunc(networks, func(n netip.Prefix) bool { return n.Contains(host) })
	})
}

// listed are the entries with a description, the one found first at the front.
func (f *foundDevices) listed() (known []searchAnswer) {
	entries := slices.SortedFunc(maps.Values(f.at), func(a, b *foundDevice) int { return cmp.Compare(a.order, b.order) })
	for _, e := range entries {
		if e.dev != nil {
			known = append(known, e.searchAnswer)
		}
	}
	return known
}

// serverOf is the host and port of an http address.
func serverOf(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return ""
	}
	return u.Hostname() + ":" + cmp.Or(u.Port(), "80")
}

func hostOf(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// searchRenderers reports the renderers and speakers on the network on every
// change until ctx ends. again starts a new round at once.
func searchRenderers(ctx context.Context, s searchSettings, again <-chan struct{}, onChange func([]device)) {
	found := newFoundDevices()
	answers := make(chan searchAnswer, maxRenderers)
	last := []device{}
	report := func() {
		if devs := renderers(found.listed()); !reflect.DeepEqual(devs, last) {
			last = devs
			onChange(devs)
		}
	}
	var reading sync.WaitGroup
	defer reading.Wait()
	read := func(entries ...*foundDevice) {
		for _, e := range entries {
			if !found.ask(e) {
				continue
			}
			was := e.searchAnswer
			reading.Go(func() {
				a := describe(ctx, was)
				select {
				case answers <- a:
				case <-ctx.Done():
				}
			})
		}
	}
	end := time.Now().Add(s.every)
	for round := 1; ctx.Err() == nil; {
		from := s.from()
		roundCtx, cancel := context.WithDeadline(ctx, end)
		wait := search(roundCtx, s, from, answers)
		check := time.NewTicker(networkCheck)
		cut := false
		for roundCtx.Err() == nil && !cut {
			select {
			case <-roundCtx.Done():
			case <-again: // in the same round, or starts could keep it from ever ending
				cut = true
				found.retry()
			case <-check.C:
				if now := s.from(); !slices.Equal(now, from) {
					cut, end = true, time.Now().Add(s.every)
					found.moved(now)
					report()
				}
			case a := <-answers:
				if a.dev == nil && a.err == nil {
					if e := found.answered(a.location, round); e != nil && e.due(round) {
						read(e)
					}
					continue
				}
				read(found.described(a, round)...)
				report()
			}
		}
		check.Stop()
		cancel()
		wait()
		if cut {
			continue
		}
		read(found.endRound(round)...)
		report()
		round++
		end = time.Now().Add(s.every)
	}
}

// describe reads what was found at an address, again when it is known already.
func describe(ctx context.Context, was searchAnswer) searchAnswer {
	a := searchAnswer{location: was.location}
	data, err := upnpRead(ctx, a.location, maxDescBody)
	if err != nil {
		a.err = err
		return a
	}
	if a.dev, a.err = parseDescription(a.location, data); a.err != nil {
		a.unusable = true
	} else if a.dev.sonos {
		if was.dev != nil && was.dev.id == a.dev.id {
			a.group = was.group
		}
		a.group = readGroup(ctx, a.dev, a.group)
	}
	return a
}

// search asks in every network and passes the answers on until ctx ends. wait
// returns once its ports are free again.
func search(ctx context.Context, s searchSettings, networks []netip.Prefix, answers chan<- searchAnswer) (wait func()) {
	var running sync.WaitGroup
	to, err := net.ResolveUDPAddr("udp4", s.addr)
	if err != nil {
		return running.Wait
	}
	for _, network := range networks {
		// The address picks the network the search goes out on.
		ip := network.Addr().AsSlice()
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: s.port})
		if err != nil {
			debugf("renderers: searching from another port, which a firewall may block: %v", err)
			conn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: ip})
		}
		if err != nil {
			debugf("renderers: %v", err)
			continue
		}
		running.Go(func() {
			defer conn.Close()
			for range 2 { // UDP gets lost
				for _, target := range ssdpTargets {
					conn.WriteToUDP(fmt.Appendf(nil, "M-SEARCH * HTTP/1.1\r\nHOST: %s\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: %s\r\n\r\n", s.addr, target), to)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(s.every / 10):
				}
			}
			<-ctx.Done()
		})
		running.Go(func() {
			buf := make([]byte, 8<<10)
			for {
				n, from, err := conn.ReadFromUDPAddrPort(buf)
				if err != nil {
					return
				}
				location, ok := parseSearchAnswer(buf[:n], from.Addr().Unmap(), network)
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
	return running.Wait
}

// renderers turns the descriptions into the entries of the device list, one
// per group of Sonos speakers. Of several with the same id only the first counts.
func renderers(found []searchAnswer) []device {
	devs := []device{}
	seen := map[string]bool{}
	for _, f := range found {
		d := device{Name: f.dev.name, Model: f.dev.model, Protocol: "dlna", Host: f.dev.host, upnp: f.dev}
		if f.dev.sonos {
			d.Protocol = "sonos"
		}
		d.ID, d.Protocols = d.Protocol+":"+f.dev.id, []string{d.Protocol}
		if seen[d.ID] {
			continue
		}
		seen[d.ID] = true
		if f.dev.sonos {
			switch g := f.group; {
			case f.groupUnknown(), g != nil && g.coordinator != f.dev.id:
				continue // its group isn't known yet, or it follows another speaker
			case g != nil:
				d.Name, d.Speakers = g.name, g.speakers
			}
		}
		devs = append(devs, d)
	}
	return devs
}
