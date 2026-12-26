package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Many renderers can't open https, and a signed link in a device would be
// readable by everybody on the network. So links reach a renderer through the
// file server, which fetches them. A Chromecast opens links itself, except for
// those on this computer that no other device can reach.

func (m *mediaSession) relays(link string) bool {
	return isLink(link) && (m.dev.upnp != nil || onThisComputer(hostOf(link)) && !onThisComputer(m.dev.Host))
}

func onThisComputer(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// reach is how far inside the network an address is.
type reach int

const (
	internet reach = iota
	home
	thisComputer
)

var carrierNAT = netip.MustParsePrefix("100.64.0.0/10") // Tailscale uses it

var reachOf = func(ip netip.Addr) reach {
	ip = ip.Unmap().WithZone("")
	r := internet
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() || carrierNAT.Contains(ip) {
		r = home
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		switch {
		case err != nil:
		case p.Addr() == ip:
			return thisComputer
		case p.Contains(ip): // a home network with public IPv6 addresses
			r = home
		}
	}
	if ip.IsLoopback() || ip.IsUnspecified() {
		return thisComputer
	}
	return r
}

// trail follows one link through its redirects. None may lead further inside
// than the server that sent it, or a server on the internet could have the
// relay open pages of this computer and the home network. Nor may the link's
// own name, once its first server is known.
type trail struct {
	first, at  reach // of the link's own server and the last one
	known      bool  // at is the first server of an earlier request
	redirected bool
	proxied    bool // the connection goes to a proxy, which looks up the server
}

type trailKey struct{}

// dialLink checks the address that is connected to, since a name can stand for any.
func dialLink(ctx context.Context, network, addr string) (net.Conn, error) {
	t := ctx.Value(trailKey{}).(*trail)
	d := net.Dialer{Timeout: 30 * time.Second}
	if from := t.at; (t.known || t.redirected) && !t.proxied {
		d.Control = func(_, address string, _ syscall.RawConn) error {
			to, err := netip.ParseAddrPort(address)
			if err == nil && reachOf(to.Addr()) > from {
				err = errors.New("the link now leads to an address on this computer or in the home network")
			}
			return err
		}
	}
	c, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	t.at = internet
	if !t.proxied {
		t.at = reachOf(c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr())
	}
	if !t.redirected {
		t.first = t.at
	}
	return c, nil
}

var relayClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 15 * time.Second
	t.DisableCompression = true // the device needs the size of what it gets
	t.DisableKeepAlives = true  // a kept connection would skip dialLink
	t.DialContext = dialLink
	t.Proxy = func(req *http.Request) (*url.URL, error) {
		proxy, err := http.ProxyFromEnvironment(req)
		req.Context().Value(trailKey{}).(*trail).proxied = proxy != nil
		return proxy, err
	}
	return &http.Client{Transport: t, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		req.Context().Value(trailKey{}).(*trail).redirected = true
		return checkRedirect(req, via)
	}}
}()

func checkRedirect(req *http.Request, via []*http.Request) error {
	req.Header.Del("Referer") // has the link
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return nil
}

// withoutLink drops the address that net/http puts into its errors.
func withoutLink(err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		return u.Err
	}
	return err
}

func openLink(ctx context.Context, link string, ask http.Header, t *trail) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.WithValue(ctx, trailKey{}, t), http.MethodGet, link, nil)
	if err != nil {
		return nil, withoutLink(err)
	}
	for _, k := range []string{"Range", "If-Range"} {
		if v := ask.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := relayClient.Do(req)
	return resp, withoutLink(err)
}

// upstream notes a stream that ends before its end.
type upstream struct {
	io.Reader
	err error
}

func (u *upstream) Read(p []byte) (int, error) {
	n, err := u.Reader.Read(p)
	if err != nil && err != io.EOF {
		u.err = err
	}
	return n, err
}

// relay serves a link under name, with the server's own content type when
// contentType is empty.
func (s *server) relay(name, link, contentType string, start trail) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[s.prefix+name] = func(w http.ResponseWriter, r *http.Request) {
		t := start
		resp, err := openLink(r.Context(), link, r.Header, &t)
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
		if contentType != "" {
			hd.Set("Content-Type", contentType)
		}
		switch resp.StatusCode {
		case http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
			w.WriteHeader(resp.StatusCode)
			if r.Method == http.MethodHead {
				return
			}
			s.note(name, false)
			body := &upstream{Reader: resp.Body}
			io.Copy(w, body)
			if body.err != nil && r.Context().Err() == nil {
				debugf("relay %s: %v", name, withoutLink(body.err))
				s.note(name, true)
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

// linkType asks the server of a link for its media type, since a stream
// address rarely ends in one. Later requests for the link start with next.
func linkType(ctx context.Context, link string, start trail) (ct string, next trail, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	t := start
	resp, err := openLink(ctx, link, http.Header{"Range": {"bytes=0-0"}}, &t)
	if err != nil {
		return "", start, err
	}
	resp.Body.Close()
	next = trail{at: t.first, known: true}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return "", next, fmt.Errorf("the server of the link answered HTTP %d", resp.StatusCode)
	}
	ct, _, _ = strings.Cut(resp.Header.Get("Content-Type"), ";")
	ct = strings.ToLower(strings.TrimSpace(ct))
	if isMediaType(ct) {
		return ct, next, nil
	}
	if u, err := url.Parse(link); err == nil {
		if byExt := typeByExt(u.Path); byExt != "" {
			return byExt, next, nil
		}
	}
	return "", next, fmt.Errorf("the server of the link sends %q", cleanText(ct))
}

var mediaType = regexp.MustCompile(`^(audio|video|image|application)/[a-z0-9][a-z0-9.+-]*$`)

func isMediaType(ct string) bool {
	return mediaType.MatchString(ct) && ct != "application/octet-stream" && ct != "application/json"
}

var loggedLink = regexp.MustCompile(`(?i)https?:[^"]*`)

// withoutLinks is JSON for the log without its links, which can carry a login
// or a signature.
func withoutLinks(b []byte) []byte { return loggedLink.ReplaceAll(b, []byte("<link>")) }

// loggedCommand is a command line for the log, cut short.
func loggedCommand(line []byte) []byte { return withoutLinks(line[:min(len(line), maxLogged)]) }
