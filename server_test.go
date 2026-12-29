package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// dialFrom opens a connection to the file server from one address of loopback.
func dialFrom(t *testing.T, from, addr string) net.Conn {
	t.Helper()
	c, err := (&net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(from)}}).Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(30 * time.Second))
	return c
}

func getOn(c net.Conn, r *bufio.Reader, link string) (*http.Response, error) {
	req, _ := http.NewRequest(http.MethodGet, link, nil)
	if err := req.Write(c); err != nil {
		return nil, err
	}
	return http.ReadResponse(r, req)
}

// The links can carry a login, so the device loses them with the cast.
func TestNothingIsServedAfterTheCast(t *testing.T) {
	done := make(chan struct{})
	endless := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for r.Context().Err() == nil {
			select {
			case <-done:
				return
			default:
			}
			w.Write(make([]byte, 1000))
			w.(http.Flusher).Flush()
			time.Sleep(5 * time.Millisecond)
		}
	}))
	defer endless.Close()
	defer close(done)
	s, err := newServer("127.0.0.1:0", "127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	file, stream := s.addBytes("a.mp3", []byte("sound"), "audio/mpeg"), s.relay("b.mp3", endless.URL, "audio/mpeg", &origin{})

	kept := dialFrom(t, "127.0.0.1", s.ln.Addr().String())
	keptReader := bufio.NewReader(kept)
	resp, err := getOn(kept, keptReader, file)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	running := dialFrom(t, "127.0.0.1", s.ln.Addr().String())
	resp, err = getOn(running, bufio.NewReader(running), stream)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 5000)); err != nil {
		t.Fatal(err)
	}

	s.close()

	if resp, err := getOn(kept, keptReader, file); err == nil {
		t.Errorf("a kept connection still answers: %s", resp.Status)
	}
	if n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 10<<20)); err == nil || os.IsTimeout(err) {
		t.Errorf("the stream went on: %d bytes, %v", n, err)
	}
}

func TestOnlyTheDeviceReachesTheFileServer(t *testing.T) {
	was := serverHeaderTime
	serverHeaderTime = time.Second
	t.Cleanup(func() { serverHeaderTime = was })
	s, err := newServer("127.0.0.1:0", "127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	link := s.addBytes("a.mp3", []byte("sound"), "audio/mpeg")

	other := dialFrom(t, "127.0.0.2", s.ln.Addr().String())
	if _, err := other.Read(make([]byte, 1)); err != io.EOF && !strings.Contains(fmt.Sprint(err), "reset") {
		t.Errorf("another computer keeps its connection: %v", err)
	}
	silent := dialFrom(t, "127.0.0.1", s.ln.Addr().String())
	if _, err := io.ReadAll(silent); os.IsTimeout(err) {
		t.Error("a connection that asks for nothing stays open")
	}
	device := dialFrom(t, "127.0.0.1", s.ln.Addr().String())
	if resp, err := getOn(device, bufio.NewReader(device), link); err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("the device got %v %v", resp, err)
	}
}

// silentServer sends a first byte and then nothing, and counts who waits.
func silentServer(t *testing.T) (link string, open *atomic.Int32) {
	open = &atomic.Int32{}
	done := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		open.Add(1)
		defer open.Add(-1)
		if r.URL.Path != "/mute" {
			w.Write([]byte("x"))
			w.(http.Flusher).Flush()
		}
		select {
		case <-done:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(done); up.Close() })
	return up.URL, open
}

// The file server doesn't notice that a connection is gone while more of it
// waits to be read.
func TestNothingOfALinkIsOpenAfterTheCast(t *testing.T) {
	up, open := silentServer(t)
	s, err := newServer("127.0.0.1:0", "127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	link := s.relay("a.mp3", up, "audio/mpeg", &origin{})
	for range 10 {
		c := dialFrom(t, "127.0.0.1", s.ln.Addr().String())
		if resp, err := getOn(c, bufio.NewReader(c), link); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%v %v", resp, err)
		}
		io.WriteString(c, "GET / HTTP/1.1\r\n")
		c.Close()
	}
	s.close()
	eventually(t, "every link is closed", func() bool { return open.Load() == 0 })
}

func TestASecondCloseReturnsAtOnce(t *testing.T) {
	s, err := newServer("127.0.0.1:0", "127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.close()
	began := time.Now()
	for range 30 {
		s.close()
	}
	if took := time.Since(began); took > 15*time.Second {
		t.Errorf("30 more took %v", took)
	}
}

func TestTheCloseWaitsForItsRequestsForLinks(t *testing.T) {
	up, open := silentServer(t)
	was := silentTime
	for range 5 {
		s, err := newServer("127.0.0.1:0", "127.0.0.1", nil)
		if err != nil {
			t.Fatal(err)
		}
		link := s.relay("a.mp3", up, "audio/mpeg", &origin{})
		for range maxRelays {
			go func() {
				if resp, err := http.Get(link); err == nil {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}()
		}
		eventually(t, "every link is open", func() bool { return open.Load() == maxRelays })
		s.close()
		silentTime = was // the race detector complains when one of them still runs
		eventually(t, "every link is closed", func() bool { return open.Load() == 0 })
	}
}

func TestADeviceCantFloodTheServerOfALink(t *testing.T) {
	up, open := silentServer(t)
	s, err := newServer("127.0.0.1:0", "127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	link := s.relay("a.mp3", up, "audio/mpeg", &origin{})
	client := &http.Client{Transport: &http.Transport{}, Timeout: 30 * time.Second}
	defer client.CloseIdleConnections()
	answers := make(chan *http.Response, 40)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	for range 40 {
		go func() {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
			resp, _ := client.Do(req)
			answers <- resp
		}()
	}
	got := map[int]int{}
	for range 40 {
		if resp := <-answers; resp != nil {
			defer resp.Body.Close()
			got[resp.StatusCode]++
		}
	}
	if got[http.StatusOK] != maxRelays || got[http.StatusServiceUnavailable] != 40-maxRelays || open.Load() != maxRelays {
		t.Errorf("answers %v, %d connections to the link's server", got, open.Load())
	}
	stop()
	eventually(t, "room for more", func() bool {
		resp, err := http.Get(link)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
}

func TestALinksServerThatFallsSilent(t *testing.T) {
	up, _ := silentServer(t)
	set(t, &silentTime, 50*time.Millisecond)
	s, err := newServer("127.0.0.1:0", "127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	link := s.relay("a.mp3", up, "audio/mpeg", &origin{})
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Get(link)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil || os.IsTimeout(err) || !s.brokeOff(link) {
		t.Errorf("%v, broke off: %v", err, s.brokeOff(link))
	}
}

// A Sonos speaker waits about 10 s for an answer. Others wait longer, and so
// does the helper before the device is told of a link: disks have to wake up.
func TestHowLongALinksServerMayTake(t *testing.T) {
	for name, c := range map[string]struct {
		dev      *upnpDevice
		min, max time.Duration
	}{"Sonos": {&upnpDevice{sonos: true}, 8 * time.Second, 9500 * time.Millisecond}, "DLNA": {&upnpDevice{}, 25 * time.Second, time.Minute}, "Chromecast": {nil, 25 * time.Second, time.Minute}} {
		m := newMediaSession(newHelper(), device{Host: "127.0.0.1", upnp: c.dev}, asSources("/a.mp3"), 0, queueOptions{})
		if _, err := m.startServer(); err != nil {
			t.Fatal(err)
		}
		m.srv.close()
		if m.srv.wait < c.min || m.srv.wait > c.max || answerTime < 25*time.Second {
			t.Errorf("%s waits %v", name, m.srv.wait)
		}
	}

	isolate(t)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.Header().Set("Content-Type", "audio/mpeg")
		io.WriteString(w, "sound")
	}))
	defer slow.Close()
	m := newMediaSession(newHelper(), device{Host: "127.0.0.1", upnp: &upnpDevice{}}, asSources(slow.URL), 0, queueOptions{})
	if _, err := m.startServer(); err != nil {
		t.Fatal(err)
	}
	defer m.srv.close()
	m.srv.wait = 50 * time.Millisecond
	if err := m.prepare(t.Context(), m.items[0]); err != nil {
		t.Errorf("not ready although nobody waits for it yet: %v", err)
	}
}

func TestALinksServerThatDoesntAnswerInTime(t *testing.T) {
	set(t, &answerTime, 200*time.Millisecond)
	mute, _ := silentServer(t)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		http.Redirect(w, r, "/again", http.StatusFound)
	}))
	defer slow.Close()
	s, err := newServer("127.0.0.1:0", "127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	for name, link := range map[string]string{"no answer": mute + "/mute", "one redirect after the other": slow.URL} {
		if _, err := askLink(t.Context(), link, &origin{}); err != errNoAnswer {
			t.Errorf("%s: %v", name, err)
		}
		served := s.relay("a.mp3", link, "audio/mpeg", &origin{})
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(served)
		if err != nil {
			t.Errorf("%s: the device got %v", name, err)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway || !s.brokeOff(served) {
			t.Errorf("%s: the device got %s, broke off: %v", name, resp.Status, s.brokeOff(served))
		}
	}
}

func TestAskingAboutALinkDoesntReadIt(t *testing.T) {
	up, open := silentServer(t)
	s, err := newServer("127.0.0.1:0", "127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	resp, err := http.Head(s.relay("a.mp3", up, "audio/mpeg", &origin{}))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%v %v", resp, err)
	}
	resp.Body.Close()
	eventually(t, "the link is closed again", func() bool { return open.Load() == 0 })
}

func TestACrashOfTheFileServerIsLogged(t *testing.T) {
	logs := &syncBuffer{}
	orig, was := log.Writer(), debug.Load()
	log.SetOutput(logs)
	debug.Store(false)
	t.Cleanup(func() { log.SetOutput(orig); debug.Store(was) })
	s, err := newServer("127.0.0.1:0", "127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	s.routes[s.prefix+"x"] = func(http.ResponseWriter, *http.Request) { panic("a bug") }
	http.Get(s.url("x"))
	eventually(t, "it is logged", func() bool { return strings.Contains(logs.String(), "a bug") })
	s.http.ErrorLog.Print("http: TLS handshake error")
	if got := logs.String(); strings.Contains(got, "TLS") {
		t.Errorf("log: %s", got)
	}
}

// A connection accepted while the server closes can still bring a request.
func TestARequestDuringTheCloseGetsNothing(t *testing.T) {
	s, err := newServer("127.0.0.1:0", "127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	link := s.addBytes("a.mp3", []byte("sound"), "audio/mpeg")
	s.close()
	w := httptest.NewRecorder()
	defer func() {
		if recover() != http.ErrAbortHandler || w.Body.Len() > 0 || s.fetched.Load() {
			t.Errorf("answered %d %q", w.Code, w.Body)
		}
	}()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, link, nil))
}
