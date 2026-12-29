package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Many renderers can't open https, and a signed link in a device would be
// readable by everybody on the network. So links reach a renderer through the
// file server, which fetches them. A Chromecast opens links itself, except for
// those on this computer that no other device can reach.

func (m *mediaSession) relays(link string) bool {
	return isLink(link) && (m.dev.upnp != nil || onThisComputer(hostOf(link)) && !emulated(m.dev.Host))
}

// emulated says whether a device runs on this computer, where it can open every
// link itself. Tests replace it.
var emulated = func(host string) bool { return net.ParseIP(host).IsLoopback() }

// onThisComputer recognizes the names and addresses of this computer that no
// other device can reach.
func onThisComputer(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	ip := net.ParseIP(host)
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || ip.IsLoopback() || ip.IsUnspecified()
}

// reach is how far inside the network an address is.
type reach int

const (
	internet reach = iota
	home
	thisComputer
)

var (
	homeNets = []netip.Prefix{
		netip.MustParsePrefix("100.64.0.0/10"), // carrier NAT, also Tailscale
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("fec0::/10"), // private in old IPv6 networks
		homeNAT64,
	}
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	homeNAT64 = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour = netip.MustParsePrefix("2002::/16")
	oldMapped = netip.MustParsePrefix("::/96")
)

// embedded is the IPv4 address a gateway takes out of an IPv6 address and
// connects to. A private one leads into the home network.
func embedded(ip netip.Addr) (v4 netip.Addr, ok bool) {
	b := ip.As16()
	switch {
	case !ip.Is6():
		return v4, false
	case nat64.Contains(ip), oldMapped.Contains(ip), homeNAT64.Contains(ip):
		return netip.AddrFrom4([4]byte(b[12:])), true
	case sixToFour.Contains(ip):
		return netip.AddrFrom4([4]byte(b[2:6])), true
	}
	return v4, false
}

var reachOf = func(ip netip.Addr) reach {
	ip = ip.Unmap().WithZone("")
	r := nearness(ip)
	if v4, ok := embedded(ip); ok {
		r = max(r, nearness(v4))
	}
	return r
}

func nearness(ip netip.Addr) reach {
	if ip.IsLoopback() || ip.IsUnspecified() {
		return thisComputer
	}
	r := internet
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() || slices.ContainsFunc(homeNets, func(p netip.Prefix) bool { return p.Contains(ip) }) {
		r = home
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			r = max(r, beside(p, ip))
		}
	}
	return r
}

// beside compares an address with one of this computer. A home network can have
// public IPv6 addresses. It has 64 bits of them, also when the address is set
// alone, as /128.
func beside(own netip.Prefix, ip netip.Addr) reach {
	if own.Addr() == ip {
		return thisComputer
	}
	if own.Addr().Is6() {
		own = netip.PrefixFrom(own.Addr(), min(own.Bits(), 64))
	}
	if own.Contains(ip) {
		return home
	}
	return internet
}

// linkProblem is an error whose text never holds a link.
type linkProblem string

func (p linkProblem) Error() string { return string(p) }

const (
	errFurtherIn   = linkProblem("the link now leads to an address on this computer or in the home network")
	errRedirects   = linkProblem("too many redirects")
	errNoAnswer    = linkProblem("the server of the link doesn't answer")
	errAddressList = linkProblem("playlists and the parts of a segmented stream can't be passed on")
	errSilent      = linkProblem("the server of the link stopped sending")
	errNoAddress   = linkProblem("the link isn't a valid address")
	errUnclear     = linkProblem("the server of the link sent something that can't be read")
)

// linkError keeps links out of an error. net/http puts the link itself into its
// errors, or an address its server sent, with a login or a signature.
func linkError(err error) error {
	var problem linkProblem
	var network *net.OpError
	var name *net.DNSError
	var certificate *tls.CertificateVerificationError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &problem):
		return problem
	case errors.As(err, &network):
		return network
	case errors.As(err, &name):
		return name
	case errors.As(err, &certificate):
		return certificate
	}
	for _, known := range []error{context.Canceled, context.DeadlineExceeded, io.ErrUnexpectedEOF, io.EOF, http.ErrSchemeMismatch} {
		if errors.Is(err, known) {
			return known
		}
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return context.DeadlineExceeded
	}
	return errUnclear
}

// origin remembers how far inside a link's own server was when it first
// answered. Its name must not lead further in later on.
type origin struct {
	mu    sync.Mutex
	known bool
	at    reach

	unknown map[string]bool // hosts nobody here knows, see lookUp
}

// answered notes where the link's server was. Of several first requests at the
// same time, those that came further in than another are refused.
func (o *origin) answered(at reach) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.known && at > o.at {
		return errFurtherIn
	}
	if !o.known {
		o.known, o.at = true, at
	}
	return nil
}

func (o *origin) trail() *trail {
	o.mu.Lock()
	defer o.mu.Unlock()
	return &trail{of: o, at: o.at, held: o.known}
}

// trail follows one request through its redirects. None may lead further inside
// than the server that sent it, or a server on the internet could have the
// relay open pages of this computer and the home network.
type trail struct {
	of         *origin
	first, at  reach // of the link's own server and the last one
	held       bool  // it may not go further in than at
	redirected bool
	proxied    bool // the connection goes to a proxy, which looks up the server
}

type trailKey struct{}

func (t *trail) allows(to reach) error {
	if t.held && to > t.at {
		return errFurtherIn
	}
	return nil
}

func (t *trail) reached(at reach) {
	t.at = at
	if !t.redirected {
		t.first = at
	}
}

// dialLink checks the address that is connected to, since a name can stand for any.
func dialLink(ctx context.Context, network, addr string) (net.Conn, error) {
	t := ctx.Value(trailKey{}).(*trail)
	d := net.Dialer{Timeout: 30 * time.Second}
	if t.proxied {
		return d.DialContext(ctx, network, addr)
	}
	// Not every resolver knows the names below localhost.
	if host, port, err := net.SplitHostPort(addr); err == nil && net.ParseIP(host) == nil && onThisComputer(host) {
		addr = net.JoinHostPort("localhost", port)
	}
	limit := *t // a second attempt can still run when the first has connected and changes t
	d.Control = func(_, address string, _ syscall.RawConn) error {
		to, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		return limit.allows(reachOf(to.Addr()))
	}
	c, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	t.reached(reachOf(c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr()))
	return c, nil
}

var (
	proxyFor   = http.ProxyFromEnvironment // tests replace both
	lookUpHost = func(ctx context.Context, host string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}
)

// lookUp finds the addresses of a host. Where only the proxy looks up names,
// asking takes its full time, so a name that isn't found is remembered for the
// link. Found later, it could lead further in than the link may go by then.
func (o *origin) lookUp(ctx context.Context, host string) []netip.Addr {
	o.mu.Lock()
	unknown := o.unknown[host]
	o.mu.Unlock()
	if unknown {
		return nil
	}
	asking, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	ips, err := lookUpHost(asking, host)
	if err != nil && ctx.Err() == nil {
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.unknown == nil {
			o.unknown = map[string]bool{}
		}
		o.unknown[host] = true
	}
	return ips
}

// shortIP matches the odd ways to write an IPv4 address, such as 127.1. Go
// doesn't take them, but a proxy can.
var shortIP = regexp.MustCompile(`(^|\.)([0-9]+|0[xX][0-9a-fA-F]*)\.?$`)

// reachThroughProxy is how far inside the server is that a proxy will connect to.
// The proxy looks up names itself, so one that isn't known here is up to it.
func (o *origin) reachThroughProxy(ctx context.Context, host string) reach {
	if ip, err := netip.ParseAddr(host); err == nil {
		return reachOf(ip)
	}
	if onThisComputer(host) || shortIP.MatchString(host) {
		return thisComputer
	}
	r := internet
	for _, ip := range o.lookUp(ctx, host) {
		r = max(r, reachOf(ip))
	}
	return r
}

var relayClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableCompression = true // the device needs the size of what it gets
	t.DisableKeepAlives = true  // a kept connection would skip dialLink
	t.DialContext = dialLink
	t.Proxy = func(req *http.Request) (*url.URL, error) {
		proxy, err := proxyFor(req)
		t := req.Context().Value(trailKey{}).(*trail)
		t.proxied = proxy != nil
		if err != nil || proxy == nil {
			return nil, err
		}
		to := t.of.reachThroughProxy(req.Context(), req.URL.Hostname())
		if err := t.allows(to); err != nil {
			return nil, err
		}
		t.reached(to)
		return proxy, nil
	}
	return &http.Client{Transport: t, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		t := req.Context().Value(trailKey{}).(*trail)
		t.redirected, t.held = true, true
		req.Header.Del("Referer") // has the link
		if len(via) >= 10 {
			return errRedirects
		}
		return nil
	}}
}()

const sonosWait = 9 * time.Second // a Sonos speaker gives up after about 10 s

// Tests shorten both.
var (
	answerTime = 30 * time.Second // disks take a while to wake up, and some servers convert first
	silentTime = time.Minute      // of a server in the middle of a file
)

// openLink sends a request for a link and waits that long for its answer, whose
// body has to be closed.
func openLink(ctx context.Context, wait time.Duration, method, link string, ask http.Header, o *origin) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	late := time.AfterFunc(wait, func() { cancel(errNoAnswer) })
	t := o.trail()
	resp, err := func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(context.WithValue(ctx, trailKey{}, t), method, link, nil)
		if err != nil || req.URL.Host == "" {
			return nil, errNoAddress
		}
		for _, k := range []string{"Range", "If-Range"} {
			if v := ask.Get(k); v != "" {
				req.Header.Set(k, v)
			}
		}
		return relayClient.Do(req)
	}()
	late.Stop()
	if err == nil {
		if err = o.answered(t.first); err != nil {
			resp.Body.Close()
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		cancel(nil)
		return nil, linkError(err)
	}
	resp.Body = &upstream{body: resp.Body, ctx: ctx, cancel: cancel}
	return resp, nil
}

// upstream is the body of a link's answer. It ends when its server falls silent,
// which only the time of a read shows: a device that pauses blocks the writes.
type upstream struct {
	body   io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	err    error // why it ended before its end
}

func (u *upstream) Read(p []byte) (int, error) {
	silent := time.AfterFunc(silentTime, func() { u.cancel(errSilent) })
	n, err := u.body.Read(p)
	silent.Stop()
	if err != nil && err != io.EOF {
		if u.ctx.Err() != nil {
			err = context.Cause(u.ctx)
		}
		err = linkError(err)
		u.err = err
	}
	return n, err
}

func (u *upstream) Close() error {
	u.cancel(nil)
	return u.body.Close()
}

// prepareRelay makes a link ready: the device gets it from the file server.
func (m *mediaSession) prepareRelay(ctx context.Context, it *queueItem) error {
	l, err := askLink(ctx, it.source, &it.origin)
	if err != nil {
		it.code = "loadFailed"
		return err
	}
	ct, err := m.relayedType(it.source, l)
	if err != nil {
		it.code = "loadFailed"
		if err == errAddressList {
			it.code = "unsupportedLink"
		}
		return err
	}
	name, ok := m.renderer.accepts(ct)
	ok = ok && it.refused == nil
	media := mediaInfo{contentType: name, title: it.title}
	switch {
	case !ok && !isSong(ct):
		return fmt.Errorf("%s doesn't play %s", m.dev.Name, ct)
	case !ok && l.radio:
		it.code = "unsupportedLink"
		return fmt.Errorf("%s doesn't play %s, and a stream without an end can't be converted", m.dev.Name, ct)
	case m.dev.upnp != nil && isSong(ct) && !l.radio && (!ok || l.size < 0 || m.tooFine(headSound(l.head))):
		// Speakers need the length of a song, so it is only passed on without one
		// when it may be a live stream.
		maybeLive := ok && l.size < 0
		file, err := m.download(ctx, it.source, &it.origin, maybeLive)
		if maybeLive && (err == errTooSlow || err == errTooLarge) {
			break
		}
		if err != nil {
			it.code = "loadFailed"
			return err
		}
		it.files = append(it.files, file)
		out, name, err := m.fitRenderer(ctx, it, file, ct)
		if err != nil {
			return err
		}
		if out != file {
			os.Remove(file)
		}
		media.contentType = name
		media.url = m.server().add(fmt.Sprintf("%p%s", it, extByType(name)), out, name)
	}
	if media.url == "" {
		media.url = m.server().relay(fmt.Sprintf("%p%s", it, extByType(name)), it.source, name, &it.origin)
	}
	m.describeSong(it, &media)
	m.mu.Lock()
	it.media = media
	m.mu.Unlock()
	return nil
}

// describeSong adds what the client said about an item, whose kind can be
// unknown. Subtitles have no common way to a renderer.
func (m *mediaSession) describeSong(it *queueItem, media *mediaInfo) {
	media.subURL = ""
	if media.artist == "" {
		media.artist = it.artist
	}
	if media.album == "" {
		media.album = it.album
	}
	if media.coverURL == "" {
		media.coverURL = m.artURL(it)
	}
	if it.kind == "audio" || it.kind == "video" {
		media.seconds = probeSound(it.source).seconds
	}
}

const maxRelays = 16 // requests for links at the same time; a device needs a few

// relay serves a link under name. Without a contentType it is a cover, which has
// to be an image.
func (s *server) relay(name, link, contentType string, o *origin) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[s.prefix+name] = func(w http.ResponseWriter, r *http.Request) {
		select {
		case s.relays <- struct{}{}:
			defer func() { <-s.relays }()
		default:
			s.note(name, true)
			http.Error(w, "too many requests at once", http.StatusServiceUnavailable)
			return
		}
		resp, err := openLink(r.Context(), s.wait, http.MethodGet, link, r.Header, o)
		if err != nil {
			if r.Context().Err() == nil {
				debugf("relay %s: %v", name, err)
				s.note(name, true)
			}
			http.Error(w, "unreachable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		hd := w.Header()
		for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "Etag"} {
			if v := resp.Header.Get(k); v != "" {
				hd.Set(k, v)
			}
		}
		contentType := cmp.Or(contentType, imageType(link, resp.Header))
		if contentType == "" {
			debugf("relay %s: not an image", name)
			http.Error(w, "not an image", http.StatusBadGateway)
			return
		}
		switch resp.StatusCode {
		case http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
			s.describe(w, contentType)
			if _, stated := hd["Content-Range"]; !stated && resp.StatusCode != http.StatusOK {
				hd["Content-Range"] = nil // for addSent; nothing is sent for it
			}
			if resp.ContentLength < 0 && s.dlna != nil {
				hd.Set("Transfer-Encoding", "identity") // many TVs can't read chunks
			}
			w.WriteHeader(resp.StatusCode)
			if r.Method == http.MethodHead {
				return
			}
			s.note(name, false)
			http.NewResponseController(w).Flush() // the device may not wait for a slow stream's first bytes
			io.Copy(w, resp.Body)
			if err := resp.Body.(*upstream).err; err != nil {
				if r.Context().Err() == nil {
					debugf("relay %s: %v", name, err)
					s.note(name, true)
				}
				panic(http.ErrAbortHandler) // so that the device doesn't take it for the end
			}
		default:
			debugf("relay %s: HTTP %d", name, resp.StatusCode)
			s.note(name, true)
			for _, k := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "Etag"} {
				hd.Del(k)
			}
			http.Error(w, "the server refused", http.StatusBadGateway)
		}
	}
	return s.url(name)
}

func sentType(h http.Header) string {
	ct, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	return strings.ToLower(strings.TrimSpace(ct))
}

// untyped is what storage servers send when they don't know a file's type.
func untyped(ct string) bool {
	return ct == "" || ct == "application/octet-stream" || ct == "binary/octet-stream"
}

func pathOf(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return ""
	}
	return u.Path
}

// imageType is the type of a cover, "" when its server sends something else.
func imageType(link string, h http.Header) string {
	ct := sentType(h)
	if untyped(ct) {
		ct = typeByExt(pathOf(link))
	}
	if !strings.HasPrefix(ct, "image/") {
		return ""
	}
	return ct
}

// linkInfo is what the server of a link says about it.
type linkInfo struct {
	contentType string
	size        int64 // -1 when it doesn't say
	radio       bool
	head        []byte // the first bytes
}

// askLink asks the server of a link for its media type, since a stream address
// rarely ends in one, and for a look at the start.
func askLink(ctx context.Context, link string, o *origin) (l linkInfo, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*answerTime)
	defer cancel()
	resp, err := openLink(ctx, answerTime, http.MethodGet, link, http.Header{"Range": {fmt.Sprintf("bytes=0-%d", headSize-1)}}, o)
	if err != nil {
		return l, err
	}
	defer resp.Body.Close()
	l = linkInfo{contentType: sentType(resp.Header), size: -1}
	switch resp.StatusCode {
	case http.StatusOK:
		l.size = resp.ContentLength
	case http.StatusPartialContent:
		_, total, _ := strings.Cut(resp.Header.Get("Content-Range"), "/")
		if n, err := strconv.ParseInt(total, 10, 64); err == nil {
			l.size = n
		}
	default:
		return l, fmt.Errorf("the server of the link answered HTTP %d", resp.StatusCode)
	}
	for k := range resp.Header { // Icy-Name and others, from SHOUTcast and Icecast
		l.radio = l.radio || strings.HasPrefix(k, "Icy-")
	}
	l.head = make([]byte, headSize)
	n, _ := io.ReadFull(resp.Body, l.head)
	l.head = l.head[:n]
	return l, nil
}

var mediaType = regexp.MustCompile(`^(audio|video|image|application)/[a-z0-9][a-z0-9.+-]*$`)

func isMediaType(ct string) bool {
	return mediaType.MatchString(ct) && ct != "application/octet-stream" && ct != "application/json"
}

// playable leaves the types under application/ that are songs.
func playable(ct string) bool {
	return isMediaType(ct) && (isSong(ct) || !strings.HasPrefix(ct, "application/"))
}

func isSong(ct string) bool {
	return strings.HasPrefix(ct, "audio/") || ct == "application/ogg" || ct == "application/flac" || ct == "application/x-flac"
}

// addressLists are the types of playlists and manifests. The device can't open
// the links in them, or would have to get those with their logins.
var addressLists = []string{"mpegurl", "dash+xml", "sstr+xml", "pls", "xspf", "x-ms-asx", "x-ms-wax", "x-ms-wvx", "x-ms-wmx", "ms-wpl", "smil"}

func listsAddresses(ct string) bool {
	return slices.ContainsFunc(addressLists, func(list string) bool { return strings.Contains(ct, list) })
}

// listStarts are how the text of such a list begins, whatever type it is sent as.
var listStarts = []string{"#ext", "[playlist]", "<asx", "<smil", "<mpd", "<playlist", "<?xml", "[reference]", "http://", "https://", "rtsp://", "pnm://"}

func startsAList(head []byte) bool {
	text := strings.ToLower(strings.TrimLeft(string(head), "\ufeff \t\r\n"))
	return slices.ContainsFunc(listStarts, func(start string) bool { return strings.HasPrefix(text, start) })
}

// relayedType is the media type a device is told for a link.
func (m *mediaSession) relayedType(link string, l linkInfo) (string, error) {
	sent, byExt := l.contentType, typeByExt(pathOf(link))
	if !playable(sent) {
		sent = ""
	}
	ct := cmp.Or(sent, byExt)
	if m.dev.upnp == nil { // told the same as for a link it opens itself, see remoteType
		ct = cmp.Or(byExt, sent)
		if ct == "" && untyped(l.contentType) {
			ct = "video/mp4"
		}
	}
	switch {
	case listsAddresses(l.contentType) || listsAddresses(byExt),
		startsAList(l.head) && !strings.HasPrefix(ct, "image/"): // an SVG is XML too
		return "", errAddressList
	case ct == "":
		return "", fmt.Errorf("the server of the link sends %q", cleanText(l.contentType))
	case m.dev.upnp != nil:
		ct = exactType(ct, pathOf(link), l.head)
	}
	return ct, nil
}

var loggedLink = regexp.MustCompile(`(?i)https?:(?:\\.|[^"\\])*`)

// withoutLinks is JSON for the log without its links, which can carry a login
// or a signature.
func withoutLinks(b []byte) []byte { return loggedLink.ReplaceAll(b, []byte("<link>")) }

// loggedCommand is a command line for the log, cut short. It is decoded for
// that, since JSON can spell a link in many ways and a client can send
// something that isn't quite one.
func loggedCommand(line []byte) []byte {
	var c any
	in := json.NewDecoder(bytes.NewReader(line))
	in.UseNumber()
	if in.Decode(&c) != nil {
		return fmt.Appendf(nil, "%d bytes", len(line))
	}
	hideSecrets(c)
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.Encode(c)
	line = bytes.TrimSpace(withoutLinks(out.Bytes()))
	return line[:min(len(line), maxLogged)]
}

func hideSecrets(v any) {
	switch v := v.(type) {
	case []any:
		for _, e := range v {
			hideSecrets(e)
		}
	case map[string]any:
		for k, e := range v {
			text, _ := e.(string)
			switch strings.ToLower(k) {
			case "url":
				v[k] = "<link>"
			case "path", "art":
				if text != "" && (!filepath.IsAbs(text) || strings.HasPrefix(text, "//")) {
					v[k] = "<link>"
				}
			case "pin", "restoretoken":
				v[k] = "<secret>"
			}
			hideSecrets(e)
		}
	}
}
