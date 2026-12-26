package main

import (
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestARedirectDoesntPassTheLinkOn(t *testing.T) {
	var referer string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		referer = r.Header.Get("Referer")
		w.Header().Set("Content-Type", "audio/mpeg")
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/loop" {
			http.Redirect(w, r, "/loop", http.StatusFound)
			return
		}
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer server.Close()
	if ct, _, err := linkType(t.Context(), server.URL+"/stream?t=secret", trail{}); err != nil || ct != "audio/mpeg" {
		t.Fatalf("%q %v", ct, err)
	}
	if referer != "" {
		t.Errorf("the next server got %q", referer)
	}
	if _, _, err := linkType(t.Context(), server.URL+"/loop", trail{}); err == nil {
		t.Error("followed a loop to an answer")
	}
}

// A link a Chromecast opens itself is asked for its type only.
func TestARedirectDoesntPassAChromecastsLinkOn(t *testing.T) {
	var referer string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		referer = r.Header.Get("Referer")
		w.Header().Set("Content-Type", "audio/mpeg")
	}))
	defer target.Close()
	server := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusFound))
	defer server.Close()
	if ct := remoteType(t.Context(), server.URL+"/stream?t=secret"); ct != "audio/mpeg" || referer != "" {
		t.Errorf("type %q, the next server got %q", ct, referer)
	}
}

func TestDetailedLogsOfAChromecastHaveNoLinks(t *testing.T) {
	isolate(t)
	logs := &syncBuffer{}
	orig, was := log.Writer(), debug.Load()
	log.SetOutput(logs)
	debug.Store(true)
	t.Cleanup(func() { log.SetOutput(orig); debug.Store(was) })
	c := startCast(t, queueOptions{}, 0, linkA+"?t=secret", linkB+"?t=secret")
	c.playing(t)
	if got := logs.String(); strings.Contains(got, "secret") || !strings.Contains(got, `"LOAD"`) {
		t.Errorf("log: %s", got)
	}
}

// A player can serve its streams on this computer only.
func TestALinkOnThisComputerReachesAChromecast(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mp4")
		w.Write([]byte("sound"))
	}))
	defer local.Close()
	tv := device{ID: "tv", Host: "10.0.0.5", Protocols: []string{"chromecast"}}
	m := newMediaSession(newHelper(), tv, asSources(local.URL+"/token/id.m4a", "http://10.0.0.7/b.mp4"), 0, queueOptions{})
	srv, err := newServer("127.0.0.1:0", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.close()
	m.srv = srv
	for _, it := range m.items {
		if err := m.prepare(it); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := http.Get(m.items[0].media.url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(m.items[0].media.url, srv.prefix) || string(b) != "sound" || m.items[0].media.contentType != "audio/mp4" {
		t.Errorf("the TV was told %+v and gets %q", m.items[0].media, b)
	}
	if got := m.items[1].media.url; got != "http://10.0.0.7/b.mp4" {
		t.Errorf("a link the TV can open became %s", got)
	}
}

func serveOn(t *testing.T, ip string, h http.HandlerFunc) string {
	t.Helper()
	ln, err := net.Listen("tcp", ip+":0")
	if err != nil {
		t.Skip("needs all of 127.0.0.0/8: ", err)
	}
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: h}}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL
}

// A server can't make this computer open its own pages, or those of the home
// network from outside, and pass them on to the device.
func TestALinkIsntRedirectedFurtherIn(t *testing.T) {
	was := reachOf
	t.Cleanup(func() { reachOf = was })
	reachOf = func(ip netip.Addr) reach {
		switch ip.String() {
		case "127.0.0.2", "127.0.0.3":
			return internet
		case "127.0.0.4", "127.0.0.5":
			return home
		}
		return was(ip)
	}
	hop := func(w http.ResponseWriter, r *http.Request) {
		if next := r.URL.Query()["to"]; len(next) > 0 {
			u := next[0] + "/?x"
			for _, n := range next[1:] {
				u += "&to=" + n
			}
			http.Redirect(w, r, u, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		io.WriteString(w, "sound")
	}
	here, internetA, internetB := serveOn(t, "127.0.0.1", hop), serveOn(t, "127.0.0.2", hop), serveOn(t, "127.0.0.3", hop)
	homeA, homeB := serveOn(t, "127.0.0.4", hop), serveOn(t, "127.0.0.5", hop)
	named := strings.Replace(here, "127.0.0.1", "localhost", 1)
	for name, c := range map[string]struct {
		hops []string
		ok   bool
	}{
		"within this computer":                {[]string{here, here}, true},
		"to its name":                         {[]string{here, named}, true},
		"within a home server":                {[]string{homeA, homeA}, true},
		"to another home server":              {[]string{homeA, homeB}, true},
		"between servers on the internet":     {[]string{internetA, internetB}, true},
		"from home to the internet":           {[]string{homeA, internetA}, true},
		"from home to this computer":          {[]string{homeA, here}, false},
		"from the internet to this computer":  {[]string{internetA, here}, false},
		"to a name of this computer":          {[]string{internetA, named}, false},
		"from the internet to the home":       {[]string{internetA, homeA}, false},
		"to this computer after the internet": {[]string{here, internetA, here}, false},
	} {
		t.Run(name, func(t *testing.T) {
			// A connection from before must not serve as a way around.
			if _, _, err := linkType(t.Context(), here, trail{}); err != nil {
				t.Fatal(err)
			}
			_, _, err := linkType(t.Context(), c.hops[0]+"/?to="+strings.Join(c.hops[1:], "&to="), trail{})
			if (err == nil) != c.ok {
				t.Errorf("got %v", err)
			}
		})
	}
}

// The name of a link can stand for another address at every request.
func TestALinksNameDoesntMoveFurtherIn(t *testing.T) {
	isolate(t)
	was, outside := reachOf, atomic.Bool{}
	t.Cleanup(func() { reachOf = was })
	reachOf = func(ip netip.Addr) reach {
		if outside.Load() {
			return internet
		}
		return was(ip)
	}
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mp4")
		io.WriteString(w, "page")
	}))
	defer local.Close()
	link := strings.Replace(local.URL, "127.0.0.1", "localhost", 1) + "/song"
	m := newMediaSession(newHelper(), device{ID: "tv", Host: "10.0.0.5", Protocols: []string{"chromecast"}}, asSources(link), 0, queueOptions{})
	srv, err := newServer("127.0.0.1:0", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.close()
	m.srv = srv
	it := m.items[0]
	fetch := func() string {
		resp, err := http.Get(it.media.url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	outside.Store(true)
	if err := m.prepare(it); err != nil {
		t.Fatal(err)
	}
	if got := fetch(); got != "page" {
		t.Errorf("the server that stayed outside sent %q", got)
	}
	outside.Store(false)
	if got := fetch(); got == "page" {
		t.Error("the device got a page of this computer")
	}
	if _, err := m.download(link, it.trail); err == nil {
		t.Error("downloaded a page of this computer")
	}
	if err := m.prepare(it); err == nil {
		t.Error("prepared again from this computer")
	}
}

func TestReachOfAnAddress(t *testing.T) {
	for ip, want := range map[string]reach{
		"127.0.0.1": thisComputer, "127.8.9.1": thisComputer, "::1": thisComputer, "0.0.0.0": thisComputer, "::": thisComputer,
		"::ffff:127.0.0.1": thisComputer,
		"10.255.254.253":   home, "192.168.254.253": home, "169.254.169.254": home, "fe80::1234": home, "fd12::1": home, "100.100.1.1": home,
		"::ffff:10.255.254.253": home,
		"1.1.1.1":               internet, "2606:4700::1111": internet, "100.128.0.1": internet,
	} {
		if got := reachOf(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: %d, want %d", ip, got, want)
		}
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ip, _ := netip.ParsePrefix(a.String()); ip.IsValid() && reachOf(ip.Addr()) != thisComputer {
			t.Errorf("an address of this computer is %d", reachOf(ip.Addr()))
		}
	}
}

// With a firewall that blocks the port, nothing of a relayed link arrives.
func TestAChromecastThatCantReachARelayedLink(t *testing.T) {
	isolate(t)
	was := unreachableAfter
	unreachableAfter = 200 * time.Millisecond
	t.Cleanup(func() { unreachableAfter = was })
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mp4")
	}))
	defer local.Close()
	// Reaches the fake TV like 127.0.0.1, but doesn't count as this computer.
	h, tv := newHelper(), newFakeTV(t)
	m := newMediaSession(h, device{ID: "tv", Host: "0.0.0.0", Port: tv.port, Protocols: []string{"chromecast"}}, asSources(local.URL+"/a.m4a"), 0, queueOptions{})
	h.sess = m
	ended := make(chan string, 1)
	go func() { code, _ := m.run(); ended <- code }()
	t.Cleanup(func() { m.Stop(); m.Wait(5 * time.Second) })
	select {
	case code := <-ended:
		if code != "serverUnreachable" {
			t.Errorf("ended with %q", code)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("no end, state %v", m.status())
	}
}
