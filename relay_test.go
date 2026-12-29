package main

import (
	"cmp"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
	if l, err := askLink(t.Context(), server.URL+"/stream?t=secret", &origin{}); err != nil || l.contentType != "audio/mpeg" {
		t.Fatalf("%q %v", l.contentType, err)
	}
	if referer != "" {
		t.Errorf("the next server got %q", referer)
	}
	if _, err := askLink(t.Context(), server.URL+"/loop", &origin{}); err == nil {
		t.Error("followed a loop to an answer")
	}
}

// A link a Chromecast opens itself is asked for its type only.
func TestARedirectDoesntPassAChromecastsLinkOn(t *testing.T) {
	var referer, method string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		referer, method = r.Header.Get("Referer"), r.Method
		w.Header().Set("Content-Type", "audio/mpeg")
	}))
	defer target.Close()
	server := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusFound))
	defer server.Close()
	if ct := remoteType(t.Context(), server.URL+"/stream?t=secret", &origin{}); method != http.MethodHead || ct != "audio/mpeg" || referer != "" {
		t.Errorf("type %q, the next server got %s and %q", ct, method, referer)
	}
}

func TestTheTypeOfALinkComesFromASuccessfulAnswer(t *testing.T) {
	const page = "text/html; charset=utf-8"
	for name, c := range map[string]struct {
		head, get         int
		headType, getType string
		want, asked       string
	}{
		"HEAD works":                          {200, 200, "audio/mpeg", page, "audio/mpeg", "HEAD"},
		"HEAD isn't allowed":                  {405, 200, page, "audio/mpeg", "audio/mpeg", "HEAD GET"},
		"HEAD isn't built in":                 {501, 200, page, "audio/flac", "audio/flac", "HEAD GET"},
		"HEAD is refused under the song type": {403, 200, "audio/mpeg", "audio/ogg", "audio/ogg", "HEAD GET"},
		"GET sends no type":                   {405, 200, page, "application/octet-stream", "video/mp4", "HEAD GET"},
		"HEAD sends no type":                  {200, 200, "application/octet-stream", page, "video/mp4", "HEAD"},
		"both fail":                           {404, 404, page, page, "video/mp4", "HEAD GET"},
	} {
		t.Run(name, func(t *testing.T) {
			var asked []string
			closed := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked = append(asked, r.Method)
				if r.Method == http.MethodHead {
					w.Header().Set("Content-Type", c.headType)
					w.WriteHeader(c.head)
					return
				}
				w.Header().Set("Content-Type", c.getType)
				w.WriteHeader(c.get)
				w.(http.Flusher).Flush()
				<-r.Context().Done() // a stream without an end
				close(closed)
			}))
			defer server.Close()
			if ct := remoteType(t.Context(), server.URL+"/stream", &origin{}); ct != c.want {
				t.Errorf("type %q, want %q", ct, c.want)
			}
			if strings.Contains(c.asked, "GET") {
				select {
				case <-closed:
				case <-time.After(10 * time.Second):
					t.Fatal("the GET wasn't closed, or never came")
				}
			}
			if got := strings.Join(asked, " "); got != c.asked {
				t.Errorf("asked with %s, want %s", got, c.asked)
			}
		})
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

const elsewhere = "http://10.0.0.7/b.mp4" // a link the TV opens itself

// startRealCast casts to the fake TV as to one that isn't on this computer.
func startRealCast(t *testing.T, opts queueOptions, items ...queueSource) *testCast {
	t.Helper()
	isolate(t)
	was := emulated
	emulated = func(string) bool { return false }
	t.Cleanup(func() { emulated = was })
	tv, h := newFakeTV(t), newHelper()
	c := &testCast{tv: tv, events: &testEvents{}, ended: make(chan struct{})}
	h.clients[newClient(c.events, nil)] = true
	c.mediaSession = newMediaSession(h, device{ID: "tv", Host: "127.0.0.1", Port: tv.port, Protocols: []string{"chromecast"}}, items, 0, opts)
	h.sess = c.mediaSession
	go func() {
		defer close(c.ended)
		c.code, _ = c.run()
	}()
	t.Cleanup(func() { c.Stop(); c.Wait(5 * time.Second) })
	return c
}

func (c *testCast) media(i int) mediaInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.items[i].media
}

// A player can serve its streams on this computer only.
func TestALinkOnThisComputerReachesAChromecast(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mp4")
		http.ServeContent(w, r, "", time.Unix(1e9, 0), strings.NewReader("streamed sound"))
	}))
	defer local.Close()
	c := startRealCast(t, queueOptions{}, asSources(local.URL+"/token/id.m4a", elsewhere)...)
	c.playing(t)
	c.wait(t, "second item", func() bool { return c.media(1).url != "" })
	if got := c.media(1).url; got != elsewhere {
		t.Errorf("a link the TV can open became %s", got)
	}
	link := c.media(0)
	if !strings.Contains(link.url, c.srv.prefix) || link.contentType != "audio/mp4" || strings.Contains(link.url, "token") {
		t.Errorf("the TV was told %+v", link)
	}
	for _, ask := range []struct {
		method, part, body string
		status             int
		length             int64
	}{{"GET", "", "streamed sound", 200, 14}, {"HEAD", "", "", 200, 14}, {"GET", "bytes=9-", "sound", 206, 5}, {"GET", "bytes=0-3", "stre", 206, 4}, {"GET", "bytes=99-", "", 416, -2}} {
		req, _ := http.NewRequest(ask.method, link.url, nil)
		if ask.part != "" {
			req.Header.Set("Range", ask.part)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != ask.status || ask.length > 0 && (string(b) != ask.body || resp.ContentLength != ask.length) {
			t.Errorf("%s %s: %s, %d bytes, %q", ask.method, ask.part, resp.Status, resp.ContentLength, b)
		}
	}
}

func TestALinkForACoverOnly(t *testing.T) {
	local := typedServer(t, "cover")
	c := startRealCast(t, queueOptions{}, queueSource{Source: elsewhere, Art: local + "/art?ct=image/png"})
	c.playing(t)
	resp, err := http.Get(c.media(0).coverURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "cover" || c.media(0).url != elsewhere {
		t.Errorf("the TV gets %q, told %+v", b, c.media(0))
	}
}

func TestACastDoesntFailForACover(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	port := taken.Addr().(*net.TCPAddr).Port
	for name, art := range map[string]string{"a link": "http://127.0.0.1:1/cover", "a file": mediaFile(t, "a.jpg")} {
		t.Run(name, func(t *testing.T) {
			c := startRealCast(t, queueOptions{Port: port}, queueSource{Source: elsewhere, Art: art})
			c.playing(t)
			if got := c.media(0).coverURL; got != "" {
				t.Errorf("the TV was told of the cover %s", got)
			}
			// What needs the file server still says why it can't be played.
			c.control(command{Cmd: "edit", sources: asSources(mediaFile(t, "b.mp4"))})
			c.wait(t, "error", func() bool { return len(c.events.errors()) > 0 })
			if got := c.events.errors(); got[0] != "portInUse" {
				t.Errorf("errors %v", got)
			}
		})
	}
}

func TestTheUsualPortIsTriedFirst(t *testing.T) {
	usual := net.JoinHostPort("127.0.0.1", strconv.Itoa(filePort))
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	named := free.Addr().(*net.TCPAddr).Port
	free.Close()
	serve := func(port int) (addr, code string) {
		m := newMediaSession(newHelper(), device{Host: "127.0.0.1"}, asSources("/a.mp3"), 0, queueOptions{Port: port})
		code, err := m.serveFiles(m.sources())
		if (err != nil) != (code != "") {
			t.Errorf("port %d: %q %v", port, code, err)
		}
		if m.srv == nil {
			return "", code
		}
		defer m.srv.close()
		return m.srv.ln.Addr().String(), code
	}
	if addr, _ := serve(0); addr != usual {
		t.Errorf("free: %s", addr)
	}
	if addr, _ := serve(named); addr != net.JoinHostPort("127.0.0.1", strconv.Itoa(named)) {
		t.Errorf("another one named: %s", addr)
	}
	taken, err := net.Listen("tcp", usual)
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	if addr, code := serve(0); addr == "" || addr == usual || code != "" {
		t.Errorf("taken: %q %s", addr, code)
	}
	if addr, code := serve(filePort); addr != "" || code != "portInUse" {
		t.Errorf("taken and named: %q %s", addr, code)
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
	fakeReach(t, map[string]reach{"127.0.0.2": internet, "127.0.0.3": internet, "127.0.0.4": home, "127.0.0.5": home})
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
			if _, err := askLink(t.Context(), here, &origin{}); err != nil {
				t.Fatal(err)
			}
			_, err := askLink(t.Context(), c.hops[0]+"/?to="+strings.Join(c.hops[1:], "&to="), &origin{})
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
		w.Header().Set("Content-Type", map[bool]string{true: "image/png", false: "audio/mp4"}[r.URL.Path == "/art"])
		io.WriteString(w, "page")
	}))
	defer local.Close()
	link := strings.Replace(local.URL, "127.0.0.1", "localhost", 1) + "/song"
	art := strings.TrimSuffix(link, "/song") + "/art"
	m := newMediaSession(newHelper(), device{ID: "tv", Host: "10.0.0.5", Protocols: []string{"chromecast"}}, []queueSource{{Source: link, Art: art}}, 0, queueOptions{})
	srv, err := newServer("127.0.0.1:0", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.close()
	m.srv = srv
	it := m.items[0]
	fetch := func(link string) string {
		resp, err := http.Get(link)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	outside.Store(true)
	if err := m.prepare(t.Context(), it); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{it.media.url, it.media.coverURL} {
		if got := fetch(link); got != "page" {
			t.Errorf("the server that stayed outside sent %q", got)
		}
	}
	outside.Store(false)
	for _, link := range []string{it.media.url, it.media.coverURL, m.artURL(it)} {
		if got := fetch(link); got == "page" {
			t.Errorf("the device got a page of this computer from %s", path.Base(link))
		}
	}
	if _, err := m.download(t.Context(), link, &it.origin, false); err == nil {
		t.Error("downloaded a page of this computer")
	}
	if err := m.prepare(t.Context(), it); err == nil {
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
		"0.1.2.3": home, "fec0::1": home,
		// What a gateway for IPv4 would connect to.
		"64:ff9b::7f00:1": thisComputer, "64:ff9b::c0a8:101": home, "64:ff9b::808:808": internet,
		"64:ff9b:1::7f00:1": thisComputer, "64:ff9b:1::808:808": home,
		"2002:7f00:1::1": thisComputer, "2002:c0a8:101::1": home, "2002:808:808::1": internet, "::127.0.0.1": thisComputer, "::192.168.1.1": home,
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

func TestAnIPv6NeighbourIsAtHome(t *testing.T) {
	for own, want := range map[string]reach{"2001:db8:1::5/128": home, "2001:db8:1::5/64": home, "2001:db8:1::5/48": home, "2001:db8:2::5/128": internet, "2001:db8:1::7/128": thisComputer} {
		if got := beside(netip.MustParsePrefix(own), netip.MustParseAddr("2001:db8:1::7")); got != want {
			t.Errorf("with %s: %d, want %d", own, got, want)
		}
	}
	if got := beside(netip.MustParsePrefix("198.51.100.5/32"), netip.MustParseAddr("198.51.100.7")); got != internet {
		t.Errorf("an IPv4 address next to a single one: %d", got)
	}
}

// Of requests at the same time, one can find the name elsewhere than the rest.
func TestAnOriginKeepsItsFirstPlace(t *testing.T) {
	var o origin
	for _, c := range []struct {
		at reach
		ok bool
	}{{home, true}, {thisComputer, false}, {internet, true}, {home, true}} {
		if err := o.answered(c.at); (err == nil) != c.ok {
			t.Errorf("an answer from %d: %v", c.at, err)
		}
	}
}

func fakeReach(t *testing.T, at map[string]reach) {
	was := reachOf
	t.Cleanup(func() { reachOf = was })
	reachOf = func(ip netip.Addr) reach {
		if r, ok := at[ip.String()]; ok {
			return r
		}
		return was(ip)
	}
}

func TestACoverHasToBeAnImage(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", r.URL.Query().Get("ct"))
		io.WriteString(w, "content")
	}))
	defer up.Close()
	s, err := newServer("127.0.0.1:0", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	for path, want := range map[string]string{
		"/art?ct=image/webp":                           "image/webp",
		"/art?ct=Image/JPEG%3Bq=1":                     "image/jpeg",
		"/art.jpg?ct=binary/octet-stream":              "image/jpeg",
		"/art.png?ct=application/octet-stream":         "image/png",
		"/art?ct=text/html":                            "",
		"/art.jpg?ct=text/html":                        "",
		"/art?ct=binary/octet-stream":                  "",
		"/a.mp3?ct=audio/mpeg":                         "",
		"/art?ct=application/vnd.apple.mpegurl&x=.jpg": "",
	} {
		resp, err := http.Get(s.relay("art", up.URL+path, "", &origin{}))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if ok := resp.StatusCode == http.StatusOK && string(b) == "content"; ok != (want != "") || ok && resp.Header.Get("Content-Type") != want {
			t.Errorf("%s: %s, %s, %q", path, resp.Status, resp.Header.Get("Content-Type"), b)
		}
	}
}

// Asking for a type follows redirects like the relay does.
func TestAskingForATypeDoesntOpenPagesOfThisComputer(t *testing.T) {
	fakeReach(t, map[string]reach{"127.0.0.2": internet})
	var asked atomic.Int32
	here := serveOn(t, "127.0.0.1", func(w http.ResponseWriter, r *http.Request) { asked.Add(1) })
	var refused atomic.Int32
	out := serveOn(t, "127.0.0.2", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nohead" && r.Method == http.MethodHead {
			refused.Add(1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		http.Redirect(w, r, here+"/admin?reboot=1", http.StatusFound)
	})
	if ct := remoteType(t.Context(), out+"/nohead", &origin{}); ct != "video/mp4" || asked.Load() > 0 || refused.Load() != 1 {
		t.Errorf("HEAD refused: type %q, asked %d times", ct, asked.Load())
	}
	if ct := remoteType(t.Context(), out+"/stream", &origin{}); ct != "video/mp4" || asked.Load() > 0 {
		t.Errorf("type %s, %d requests to this computer", ct, asked.Load())
	}
}

// A proxy looks up the servers itself, and can be in the home network too.
func TestRedirectsThroughAProxy(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	proxy := serveOn(t, "127.0.0.1", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Host)
		mu.Unlock()
		if to := r.URL.Query().Get("to"); to != "" {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
	})
	atHome := serveOn(t, "127.0.0.4", func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Content-Type", "audio/mpeg") })
	fakeReach(t, map[string]reach{"127.0.0.4": home})
	wasProxy, wasLookUp := proxyFor, lookUpHost
	t.Cleanup(func() { proxyFor, lookUpHost = wasProxy, wasLookUp })
	proxyFor = func(r *http.Request) (*url.URL, error) {
		if r.URL.Hostname() == "127.0.0.4" { // as a link with https and a proxy for http only
			return nil, nil
		}
		return url.Parse(proxy)
	}
	lookUpHost = func(_ context.Context, host string) ([]netip.Addr, error) {
		if ip, ok := map[string]string{"music.example": "198.51.100.1", "cdn.example": "198.51.100.2", "nas.example": "192.168.1.5"}[host]; ok {
			return []netip.Addr{netip.MustParseAddr(ip), netip.MustParseAddr("198.51.100.3")}, nil
		}
		return nil, errors.New("no such host")
	}
	for name, c := range map[string]struct {
		from, to string
		ok       bool
	}{
		"to another server":                      {"music.example", "http://cdn.example/a", true},
		"to a server only the proxy knows":       {"music.example", "http://hidden.example/a", true},
		"to an address at home":                  {"music.example", "http://192.168.1.1/admin", false},
		"to a name at home":                      {"music.example", "http://nas.example/admin", false},
		"to the proxy's own computer":            {"music.example", "http://0.0.0.0:631/admin", false},
		"in another spelling":                    {"music.example", "http://127.1:631/admin", false},
		"in hexadecimal":                         {"music.example", "http://0x7f000001/admin", false},
		"in a home server":                       {"nas.example", "http://192.168.1.5/a", true},
		"from a home server to it without proxy": {"nas.example", atHome + "/a", true},
		"out of the proxy to the home":           {"music.example", atHome + "/a", false},
	} {
		t.Run(name, func(t *testing.T) {
			asked = nil
			_, err := askLink(t.Context(), "http://"+c.from+"/?to="+url.QueryEscape(c.to), &origin{})
			if (err == nil) != c.ok {
				t.Errorf("got %v", err)
			}
			if !c.ok && len(asked) != 1 {
				t.Errorf("the proxy was asked for %v", asked)
			}
		})
	}
}

func TestLinksThatNeedTheRelay(t *testing.T) {
	tv := &mediaSession{dev: device{Host: "10.0.0.5"}}
	for link, want := range map[string]bool{
		"http://localhost:1/a": true, "http://LOCALHOST:1/a": true, "http://localhost.:1/a": true, "http://player.localhost:1/a": true,
		"http://127.0.0.1:1/a": true, "http://127.0.1.1:1/a": true, "http://0.0.0.0:1/a": true, "http://[::1]:1/a": true, "http://[::]:1/a": true,
		"http://10.0.0.7/a": false, "http://notlocalhost/a": false, "http://localhost.example/a": false, "/a": false,
	} {
		if got := tv.relays(link); got != want {
			t.Errorf("%s: %v", link, got)
		}
	}
}

// Releases look up names with Go's own resolver, which asks a server on the
// network for names below localhost. These tests can use the one of the system.
func TestNamesOfThisComputerNeedNoServer(t *testing.T) {
	if os.Getenv("CAST_GO_RESOLVER") == "" {
		runChild(t, "CAST_GO_RESOLVER=1", "GODEBUG=netdns=go")
		return
	}
	here := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Content-Type", "audio/mpeg") }))
	defer here.Close()
	for _, name := range []string{"0.0.0.0", "LocalHost.", "player.localhost"} {
		link := strings.Replace(here.URL, "127.0.0.1", name, 1)
		if l, err := askLink(t.Context(), link, &origin{}); l.contentType != "audio/mpeg" {
			t.Errorf("%s: %q %v", name, l.contentType, err)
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

func TestErrorsDontHoldTheLink(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/odd" {
			c, _, _ := w.(http.Hijacker).Hijack()
			io.WriteString(c, "HTTP/1.1 200 OK\r\nLocation SECRET\r\n\r\n")
			c.Close()
			return
		}
		w.Header().Set("Location", r.URL.Query().Get("to"))
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	for name, link := range map[string]string{
		"a redirect that can't be read":   srv.URL + "/?to=" + url.QueryEscape("https://cdn.example/Song 100%.mp3?Signature=SECRET"),
		"without a server":                srv.URL + "/?to=" + url.QueryEscape("/Song 100%.mp3?Signature=SECRET"),
		"a redirect to no web server":     srv.URL + "/?to=" + url.QueryEscape("ftp://user:SECRET@h/"),
		"a broken header":                 srv.URL + "/odd",
		"a password in place of the port": "http://user:SECRET#1@h.example/x.mp3",
		"a link without a server":         "https:///stream?token=SECRET",
		"a server that is off":            "http://user:SECRET@127.0.0.1:1/?token=SECRET",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := askLink(t.Context(), link, &origin{}); err == nil || strings.Contains(err.Error(), "SECRET") {
				t.Errorf("got %v", err)
			}
		})
	}
}

func TestCommandsAreLoggedWithoutLinks(t *testing.T) {
	for _, line := range []string{
		`{"cmd":"play","url":"https://h/a?name=\"x\"&token=SECRET"}`,
		`{"cmd":"play","url":"https:\/\/h\/a?token=SECRET"}`,
		`{"cmd":"play","url":"\u0068ttps://h/a?token=SECRET"}`,
		`{"cmd":"play","URL":"rtsp://u:SECRET@cam/x"}`,
		`{"cmd":"play","url":"h/a?token=SECRET"}`,
		`{"cmd":"play","url":"/a?token=SECRET","art":"//h/SECRET"}`,
		`{"cmd":"play","path":"smb://u:SECRET@nas/x"}`,
		`{"cmd":"queue","items":[{"url":"h/SECRET"},{"path":"/a","art":"h/SECRET","title":"\u0068ttps://h/SECRET"}]}`,
		`{"cmd":"play","url":"h/a?token=SECRET`,
		`{"cmd":"play","port":"x","url":"h/SECRET"}`,
		`{"cmd":"pair","pin":"SECRET","port":"x"}`,
	} {
		if got := string(loggedCommand([]byte(line))); strings.Contains(got, "SECRET") {
			t.Errorf("%s is logged as %s", line, got)
		}
	}
	if got := string(loggedCommand([]byte(`{"cmd":"queue","items":[{"path":"/music/a.mp3"},{"url":"http://h/b"}],"index":12345678901234567890}`))); got != `{"cmd":"queue","index":12345678901234567890,"items":[{"path":"/music/a.mp3"},{"url":"<link>"}]}` {
		t.Errorf("logged %s", got)
	}
	if got := loggedCommand([]byte(`{"cmd":"` + strings.Repeat("x", 5000) + `"}`)); len(got) != maxLogged {
		t.Errorf("logged %d bytes", len(got))
	}
	for _, c := range [][2]string{{"", "HTTPS://user:SECRET@h/a"}, {"", "rtsp://user:SECRET@h/a"}, {"smb://user:SECRET@h/a", ""}} {
		if _, err := source(c[0], c[1]); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%v: %v", c, err)
		}
	}
}

func TestAReceiverMessageHasNoLinksInTheLog(t *testing.T) {
	logs := &syncBuffer{}
	orig := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(orig) })
	var st playerStatus
	st.update([]byte(`{"type":"QUEUE_CHANGE","media":"https://h/a?q=\"x\"&token=SECRET"}`))
	if got := logs.String(); strings.Contains(got, "SECRET") || !strings.Contains(got, "QUEUE_CHANGE") {
		t.Errorf("log: %s", got)
	}
}

func TestADeviceCantWriteLinesIntoTheLog(t *testing.T) {
	logs := &syncBuffer{}
	orig, was := log.Writer(), debug.Load()
	log.SetOutput(logs)
	debug.Store(true)
	t.Cleanup(func() { log.SetOutput(orig); debug.Store(was) })
	s, err := newServer("127.0.0.1:0", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	resp, err := http.Get(s.url("x%0A12:00:00 a forged line"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := logs.String(); strings.Contains(got, "\n12:00:00") || !strings.Contains(got, "a forged line") {
		t.Errorf("log: %q", got)
	}
}

// A stream without an end must not keep the rest of the queue waiting.
func TestTheQueueGoesOnPastALinkWithoutAnEnd(t *testing.T) {
	var streaming atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/song" {
			w.Header().Set("Content-Type", "audio/mpeg")
			io.WriteString(w, "song")
			return
		}
		w.Header().Set("Content-Type", "audio/ogg")
		if r.Header.Get("Range") == "" {
			streaming.Add(1)
			defer streaming.Add(-1)
		}
		for r.Context().Err() == nil {
			w.Write(make([]byte, 1000))
			w.(http.Flusher).Flush()
			time.Sleep(5 * time.Millisecond)
		}
	}))
	defer up.Close()
	radio, tune := queueSource{Source: up.URL + "/radio", Title: "Radio"}, queueSource{Source: up.URL + "/song", Title: "Song"}
	for name, leave := range map[string]command{
		"with a step":     {Cmd: "next"},
		"when it is gone": {Cmd: "edit", sources: []queueSource{tune}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			cast := castTo(t, f, queueOptions{}, 0, radio, tune)
			files := func() []string {
				left, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_CACHE_HOME"), "dms", "cast", "[0-9]*"))
				return left
			}
			cast.wait(t, "download", func(map[string]any) bool { return streaming.Load() == 1 && len(files()) == 1 })
			cast.control(leave)
			cast.wait(t, "song", func(st map[string]any) bool { return st["title"] == "Song" && st["playerState"] == "PLAYING" })
			cast.wait(t, "end of the download", func(map[string]any) bool { return streaming.Load() == 0 && len(files()) == 0 })
			if st := cast.status()["queue"].([]map[string]any)[0]; leave.Cmd == "next" && st["status"] != "waiting" {
				t.Errorf("the stream is %v", st)
			}
			if got := cast.events.errors(); len(got) > 0 {
				t.Errorf("errors %v", got)
			}
		})
	}
}

// typedServer answers with the type in the query.
func typedServer(t *testing.T, body string) string {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header()["Content-Type"] = nil // no guess
		if ct := r.URL.Query().Get("ct"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		io.WriteString(w, body)
	}))
	t.Cleanup(up.Close)
	return up.URL
}

func TestTypesOfRelayedLinks(t *testing.T) {
	up := typedServer(t, "content")
	for path, want := range map[string]struct{ chromecast, renderer string }{
		"/a?ct=audio/mpeg%3Bq=1":             {"audio/mpeg", "audio/mpeg"},
		"/film.mov?ct=video/quicktime":       {"video/mp4", "video/quicktime"},
		"/a.m4a?ct=audio/x-m4a":              {"audio/mp4", "audio/x-m4a"},
		"/film?ct=application/octet-stream":  {"video/mp4", ""},
		"/film?ct=binary/octet-stream":       {"video/mp4", ""},
		"/film":                              {"video/mp4", ""},
		"/a.mp3?ct=application/octet-stream": {"audio/mpeg", "audio/mpeg"},
		"/a.mp3?ct=text/html":                {"audio/mpeg", "audio/mpeg"},
		"/a?ct=text/html":                    {"", ""},
		"/a?ct=application/pdf":              {"", ""},
		"/a?ct=application/ogg":              {"application/ogg", "application/ogg"},
		"/a.aac?ct=audio/mp4":                {"audio/mp4", "audio/aac"},
		"/a.aac":                             {"audio/mp4", "audio/aac"},
	} {
		for proto, want := range map[string]string{"chromecast": want.chromecast, "dlna": want.renderer} {
			m := &mediaSession{}
			if proto == "dlna" {
				m.dev.upnp = &upnpDevice{}
			}
			l, err := askLink(t.Context(), up+path, &origin{})
			if err != nil {
				t.Fatal(err)
			}
			got, err := m.relayedType(up+path, l)
			if got != want || (err != nil) != (want == "") {
				t.Errorf("%s for %s: %q %v, want %q", path, proto, got, err, want)
			}
			// The same link by an address the Chromecast opens itself.
			if direct := remoteType(t.Context(), up+path, &origin{}); proto == "chromecast" && want != "" && direct != want {
				t.Errorf("%s: %q when it isn't passed on", path, direct)
			}
		}
	}
}

// The addresses in a playlist can have a login, and those of a segmented stream
// lead nowhere from the file server.
func TestSegmentedLinksAreRefused(t *testing.T) {
	isolate(t)
	up := typedServer(t, "content")
	s, err := newServer("127.0.0.1:0", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	for _, path := range []string{"/a?ct=application/vnd.apple.mpegurl", "/a?ct=audio/x-mpegurl", "/a.m3u8?ct=text/plain", "/a?ct=application/dash%2Bxml", "/a.mpd?ct=application/xml", "/a.mpd",
		"/a?ct=audio/x-pls", "/a?ct=audio/pls", "/a.m3u8?ct=audio/mpeg", "/a.mpd?ct=audio/mp4",
		"/a?ct=audio/x-scpls", "/a.mp3?ct=audio/x-scpls", "/a?ct=application/xspf%2Bxml", "/a?ct=video/x-ms-asx", "/a?ct=audio/x-ms-wax", "/a?ct=video/x-ms-wvx", "/a?ct=application/vnd.ms-wpl", "/a?ct=application/smil%2Bxml"} {
		for _, dev := range []device{{ID: "tv", Host: "10.0.0.5"}, {ID: "tv", Host: "10.0.0.5", upnp: &upnpDevice{}}} {
			m := newMediaSession(newHelper(), dev, asSources(up+path), 0, queueOptions{})
			m.srv = s
			if err := m.prepare(t.Context(), m.items[0]); err == nil || m.items[0].code != "unsupportedLink" {
				t.Errorf("%s: %v, code %q", path, err, m.items[0].code)
			}
		}
	}
}

func TestALinkItsServerRefuses(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", http.StatusForbidden) }))
	defer up.Close()
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, queueSource{Source: up.URL + "/a.mp3"})
	if code := cast.waitEnd(t); code != "loadFailed" || len(f.did()) > 0 {
		t.Errorf("ended with %q, the device did %v", code, f.did())
	}
}

func TestARelayedLinkHasTheDevicesNameForIt(t *testing.T) {
	up := typedServer(t, "flac")
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, queueSource{Source: up + "/stream?ct=audio/flac"})
	cast.playing(t, 0)
	cast.wait(t, "fetch", func(map[string]any) bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.fetched) == 1 })
	f.set(func() {
		if !strings.HasSuffix(f.uri, ".flac") || !strings.Contains(f.meta, "http-get:*:audio/x-flac:") || f.fetched[0].contentType != "audio/x-flac" || f.fetched[0].features != dlnaFeatures {
			t.Errorf("told %s %s, fetched %+v", f.uri, f.meta, f.fetched[0])
		}
	})
}

// A device compares these with what it was told about an item.
func TestHowTheFileServerDescribesItsAnswers(t *testing.T) {
	up := typedServer(t, "content")
	photo, film := mediaFile(t, "a.jpg"), mediaFile(t, "a.mp4")
	for name, sink := range map[string]string{"with the MP3 profile": "http-get:*:audio/mpeg:DLNA.ORG_PN=MP3", "without it": "http-get:*:audio/mpeg:*", "Chromecast": ""} {
		t.Run(name, func(t *testing.T) {
			m := &mediaSession{dev: device{Host: "127.0.0.1"}}
			if sink != "" {
				f := newFakeRenderer(t, "TV", false)
				f.sink = sink
				m.dev = f.device()
				m.renderer = newRenderer(m.dev.upnp)
				m.renderer.learn(t.Context())
			}
			s, err := m.newServer("127.0.0.1")
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			song := dlnaFeatures
			if name == "with the MP3 profile" {
				song = dlnaMP3 + dlnaFeatures
			}
			for link, want := range map[string][2]string{
				s.add("a.jpg", photo, "image/jpeg"):                  {"Interactive", dlnaPhoto},
				s.add("a.mp4", film, "video/mp4"):                    {"Streaming", dlnaFeatures},
				s.addBytes("cover", []byte("cover"), "image/png"):    {"Interactive", dlnaPhoto},
				s.addBytes("a.mp3", []byte("song"), "audio/mpeg"):    {"Streaming", song},
				s.relay("b.mp3", up+"/b", "audio/mpeg", &origin{}):   {"Streaming", song},
				s.relay("b.jpg", up+"/b", "image/jpeg", &origin{}):   {"Interactive", dlnaPhoto},
				s.relay("art", up+"/b?ct=image/webp", "", &origin{}): {"Interactive", dlnaPhoto},
			} {
				if sink == "" {
					want = [2]string{}
				}
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					req, _ := http.NewRequest(method, link, nil)
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					resp.Body.Close()
					if got := [2]string{resp.Header.Get("transferMode.dlna.org"), resp.Header.Get("contentFeatures.dlna.org")}; got != want || resp.StatusCode != http.StatusOK {
						t.Errorf("%s %s: %s, %v, want %v", method, path.Base(link), resp.Status, got, want)
					}
				}
			}
		})
	}
}

// The loop takes a short item that was sent for played.
func TestARefusedAnswerDoesntCountAsSent(t *testing.T) {
	refused := httptest.NewServer(http.NotFoundHandler())
	defer refused.Close()
	s, err := newServer("127.0.0.1:0", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	file := mediaFile(t, "a.mp3")
	gone := s.add("gone.mp3", file+".gone", "audio/mpeg")
	for link, want := range map[string]bool{
		s.relay("a.mp3", refused.URL, "audio/mpeg", &origin{}):            false,
		s.relay("b.mp3", "http://127.0.0.1:1/", "audio/mpeg", &origin{}):  false,
		s.relay("c.mp3", typedServer(t, "song"), "audio/mpeg", &origin{}): true,
		gone:                               false,
		s.add("d.mp3", file, "audio/mpeg"): true,
	} {
		for range 2 { // the first is over once the second is answered
			resp, err := http.Get(link)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		if s.wasSent(link) != want || s.brokeOff(link) == want {
			t.Errorf("%s: sent %v, broke off %v", path.Base(link), s.wasSent(link), s.brokeOff(link))
		}
	}
}

// radioServer sends without an end, or breaks off, and never says how much.
func radioServer(t *testing.T) string {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/icy") {
			w.Header()["icy-name"] = []string{"Radio"}
		}
		w.Header().Set("Content-Type", "audio/"+path.Ext(r.URL.Path)[1:])
		w.Write([]byte("sound"))
		w.(http.Flusher).Flush()
		if strings.Contains(r.URL.Path, "broken") {
			panic(http.ErrAbortHandler)
		}
		for !strings.Contains(r.URL.Path, "song") && r.Context().Err() == nil {
			w.Write(make([]byte, 100))
			w.(http.Flusher).Flush()
			time.Sleep(2 * time.Millisecond)
		}
	}))
	t.Cleanup(up.Close)
	return up.URL
}

// Speakers need the length of a song, and many TVs can't read a stream in chunks.
func TestLinksWithoutALength(t *testing.T) {
	up := radioServer(t)
	for name, c := range map[string]struct {
		path, code string
		length     int64
		wait       time.Duration
		largest    float64
	}{
		"a song":                                 {path: "/song.mpeg", length: 5},
		"a radio station":                        {path: "/icy.mpeg", length: -1, wait: time.Minute},
		"a radio station that doesn't say so":    {path: "/live.mpeg", length: -1},
		"a radio station that sends a lot":       {path: "/live.mpeg", length: -1, wait: time.Minute, largest: 10_000},
		"a radio station in a format to convert": {path: "/icy.ogg", code: "unsupportedLink"},
		"a song that breaks off":                 {path: "/broken.mpeg", code: "loadFailed"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			f.deaf = true // the test fetches
			set(t, &unknownWait, cmp.Or(c.wait, 200*time.Millisecond))
			set(t, &maxDownload, cmp.Or(c.largest, maxDownload))
			cast := castTo(t, f, queueOptions{}, 0, queueSource{Source: up + c.path})
			if c.code != "" {
				if code := cast.waitEnd(t); code != c.code {
					t.Errorf("ended with %q", code)
				}
				return
			}
			cast.playing(t, 0)
			resp, err := http.Get(f.uri)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b := make([]byte, 5)
			io.ReadFull(resp.Body, b)
			if resp.ContentLength != c.length || len(resp.TransferEncoding) > 0 || string(b) != "sound" {
				t.Errorf("%d bytes, encoded %v, starts with %q", resp.ContentLength, resp.TransferEncoding, b)
			}
			if left, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_CACHE_HOME"), "dms", "cast", "[0-9]*")); (len(left) > 0) != (c.length > 0) {
				t.Errorf("files %v", left)
			}
		})
	}
}

func TestAStreamWithoutALengthBreaksOff(t *testing.T) {
	up := radioServer(t)
	for _, dlna := range []func(string) string{nil, (&renderer{}).features} {
		s, err := newServer("127.0.0.1:0", "", dlna)
		if err != nil {
			t.Fatal(err)
		}
		link := s.relay("a.mp3", up+"/broken.mpeg", "audio/mpeg", &origin{})
		resp, err := http.Get(link)
		if err == nil {
			_, err = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		s.close()
		if !s.brokeOff(link) || dlna == nil && err == nil {
			t.Errorf("ended with %v, broke off: %v", err, s.brokeOff(link))
		}
	}
}

// A song on a slow server arrives in time, but only its speed tells it from a
// live stream.
func TestASlowSongWithoutALength(t *testing.T) {
	isolate(t)
	set(t, &unknownWait, 500*time.Millisecond)
	set(t, &liveBytes, 1000)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write(make([]byte, 2000))
		w.(http.Flusher).Flush()
		if r.Header.Get("Range") == "" {
			time.Sleep(3 * unknownWait)
		}
		w.Write(make([]byte, 500))
	}))
	defer up.Close()
	m := newMediaSession(newHelper(), device{upnp: &upnpDevice{}}, asSources(up.URL), 0, queueOptions{})
	s, err := newServer("127.0.0.1:0", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	m.srv, m.renderer = s, &renderer{}
	if err := m.prepare(t.Context(), m.items[0]); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(m.items[0].media.url)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.ContentLength != 2500 {
		t.Errorf("the device is told of %d bytes", resp.ContentLength)
	}
}

// With a proxy only the proxy may know the names, so each lookup takes its time.
func TestAnUnknownNameIsLookedUpOnceForALink(t *testing.T) {
	asked, found := 0, false
	set(t, &lookUpHost, func(ctx context.Context, host string) ([]netip.Addr, error) {
		asked++
		if by, ok := ctx.Deadline(); !ok || time.Until(by) > time.Second {
			t.Errorf("waits until %v", by)
		}
		if found || host == "known.example" {
			return []netip.Addr{netip.MustParseAddr("192.168.1.5")}, nil
		}
		return nil, errors.New("no answer")
	})
	playing := &origin{}
	look := func(name string, o *origin, host string, want reach, times int) {
		t.Helper()
		asked = 0
		for range 2 {
			if r := o.reachThroughProxy(t.Context(), host); r != want {
				t.Errorf("%s is %d, want %d", name, r, want)
			}
		}
		if asked != times {
			t.Errorf("%s: asked %d times, want %d", name, asked, times)
		}
	}
	look("an unknown name", playing, "nas.example", internet, 1)
	look("a known one, which can change", playing, "known.example", home, 2)
	// The link that plays must not be refused because its name is found again.
	found = true
	look("the name found again, for the same link", playing, "nas.example", internet, 0)
	look("for another link", &origin{}, "nas.example", home, 2)

	// A cast that ends says nothing about the name.
	found = false
	ctx, stop := context.WithCancel(t.Context())
	stop()
	o := &origin{}
	o.reachThroughProxy(ctx, "nas.example")
	look("a name asked for as the cast ended", o, "nas.example", internet, 1)
}

// Only the race detector sees it: localhost is ::1 and 127.0.0.1, and the check
// of the first can still run when the second has connected.
func TestTwoAttemptsToConnectAtOnce(t *testing.T) {
	if os.Getenv("CAST_TWO_ATTEMPTS") == "" {
		runChild(t, "CAST_TWO_ATTEMPTS=1") // reachOf can't be put back while the first runs
		return
	}
	ips, _ := net.DefaultResolver.LookupNetIP(t.Context(), "ip", "localhost")
	if len(ips) < 2 {
		t.Skip("localhost has one address")
	}
	was := reachOf
	reachOf = func(ip netip.Addr) reach {
		if ip.Is6() {
			time.Sleep(700 * time.Millisecond) // the second attempt starts after 300 ms
		}
		return was(ip)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := dialLink(context.WithValue(t.Context(), trailKey{}, &trail{held: true, at: thisComputer}), "tcp", strings.Replace(ln.Addr().String(), "127.0.0.1", "localhost", 1))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	time.Sleep(time.Second) // for the first
}

// A server can call a playlist a song.
func TestAPlaylistSentAsASong(t *testing.T) {
	dlna, tv := &mediaSession{dev: device{upnp: &upnpDevice{}}}, &mediaSession{}
	for head, list := range map[string]bool{
		"#EXTM3U\n#EXTINF:1,a": true, "\ufeff#EXTM3U\n": true, "\r\n#EXTINF:1,a": true, "[Playlist]\nFile1=http": true, "<ASX version": true, "<smil>": true,
		`<?xml version="1.0"?>`: true, "rtsp://radio.example/live.ra": true, "pnm://radio.example/live": true, "[Reference]\r\nRef1=http": true, "<MPD xmlns": true, "https://radio.example/live?t=SECRET": true,
		"ID3\x04\x00": false, ".ra\xfd\x00": false, ".RMF\x00": false, "fLaC\x00": false, "RIFF....WAVEfmt ": false, "OggS": false, "\xff\xfb\x90": false, "\x00\x00\x00\x20ftypM4A ": false, "": false,
	} {
		for _, m := range []*mediaSession{dlna, tv} {
			_, err := m.relayedType("http://h/a", linkInfo{contentType: "audio/x-pn-realaudio", size: 10, head: []byte(head)})
			if list && err != errAddressList || !list && err != nil {
				t.Errorf("%q: %v", head, err)
			}
		}
	}
}

// An item can leave the queue in the moment its file is ready.
func TestAFileForAnItemThatIsGone(t *testing.T) {
	isolate(t)
	asked, send := make(chan bool, 1), make(chan bool)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.(http.Flusher).Flush() // no length, so it is downloaded
		if r.Header.Get("Range") == "" {
			asked <- true
			<-send
		}
		io.WriteString(w, "sound")
	}))
	defer up.Close()
	m := newMediaSession(newHelper(), device{upnp: &upnpDevice{}}, asSources(up.URL), 0, queueOptions{})
	s, err := newServer("127.0.0.1:0", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	m.srv, m.renderer = s, &renderer{}
	it := m.items[0]
	m.prepareAhead()
	<-asked
	m.edit(asSources("http://127.0.0.1:1/a.mp3"), 0)
	send <- true
	m.prep.Wait()
	if left := cachedFiles(); len(left) > 0 || it.status != "waiting" || it.err != nil {
		t.Errorf("left %v, the item is %s: %v", left, it.status, it.err)
	}
}

// Some TVs look at the first or last bytes long before they play a song.
func TestOnlyAWholeFileCountsAsSent(t *testing.T) {
	body := strings.Repeat("0123456789", 100)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bare" { // without saying how much there is
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		http.ServeContent(w, r, "", time.Unix(1e9, 0), strings.NewReader(body))
	}))
	defer up.Close()
	s, err := newServer("127.0.0.1:0", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	file := filepath.Join(t.TempDir(), "a.mp3")
	os.WriteFile(file, []byte(body), 0o600)
	get := func(link string, parts ...string) {
		// The answer to a part is over once that to the next request has come.
		for _, ask := range append(parts, "after the last one") {
			req, _ := http.NewRequest(http.MethodGet, link, nil)
			switch ask {
			case "after the last one":
				req.URL.Path += "x"
			case "all":
			default:
				req.Header.Set("Range", "bytes="+ask)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}
	for _, c := range []struct {
		parts string
		want  bool
	}{
		{"all", true}, {"0-", true}, {"0-999", true}, {"0-1", false}, {"0-998", false}, {"5000-", false},
		{"-128", false}, {"500-", false}, {"-1 0-1", false},
		{"0-499 500-", true}, {"-128 0-1 0-", true}, {"-128 0-871", true}, {"all 0-1", true}, {"5000- 0-499 500-999", true},
	} {
		for kind, link := range map[string]string{"file": s.add("a.mp3", file, "audio/mpeg"), "bytes": s.addBytes("b.mp3", []byte(body), "audio/mpeg"), "link": s.relay("c.mp3", up.URL, "audio/mpeg", &origin{})} {
			s.forget(link)
			if get(link, strings.Fields(c.parts)...); s.wasSent(link) != c.want {
				t.Errorf("%s, %s: sent %v", kind, c.parts, !c.want)
			}
		}
	}
	again := s.add("again.mp3", file, "audio/mpeg")
	get(again, "0-499")
	s.forget(again)
	if get(again, "500-"); s.wasSent(again) {
		t.Error("half of it counts from before it is played again")
	}
	// Whatever a link's server states.
	for _, stated := range []string{"bytes 0-18446744073709551615/18446744073709551615", "bytes 5-1/10", "bytes 0-9/5", "bytes -5-9/10", "bytes 0-9/*", "x"} {
		s.addSent("odd", http.Header{"Content-Range": {stated}})
	}
	if s.sent["odd"] != 0 {
		t.Errorf("%d bytes of nothing", s.sent["odd"])
	}
	bare := s.relay("d.mp3", up.URL+"/bare", "audio/mpeg", &origin{})
	if get(bare, "5000-"); s.wasSent(bare) {
		t.Error("nothing at all counts as sent")
	}

	busy := s.relay("e.mp3", up.URL, "audio/mpeg", &origin{})
	for range maxRelays {
		s.relays <- struct{}{}
	}
	get(busy, "all")
	for range maxRelays {
		<-s.relays
	}
	if s.wasSent(busy) || !s.brokeOff(busy) {
		t.Errorf("too many requests: sent %v, broke off %v", s.wasSent(busy), s.brokeOff(busy))
	}
}
