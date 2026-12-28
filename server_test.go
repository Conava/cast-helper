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
	wasAnswer, wasSilent := answerTime, silentTime
	t.Cleanup(func() { answerTime, silentTime = wasAnswer, wasSilent })
	s, err := newServer("127.0.0.1:0", "127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()

	silentTime = 50 * time.Millisecond
	link := s.relay("a.mp3", up, "audio/mpeg", &origin{})
	resp, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil || !s.brokeOff(link) {
		t.Errorf("in the middle: %v, broke off: %v", err, s.brokeOff(link))
	}

	answerTime = 50 * time.Millisecond
	link = s.relay("b.mp3", up+"/mute", "audio/mpeg", &origin{})
	resp, err = http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || !s.brokeOff(link) {
		t.Errorf("at the start: %s, broke off: %v", resp.Status, s.brokeOff(link))
	}
	if _, err := linkType(t.Context(), up+"/mute", &origin{}); err != errNoAnswer {
		t.Errorf("asked for its type: %v", err)
	}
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
