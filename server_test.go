package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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
	c.SetDeadline(time.Now().Add(5 * time.Second))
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
	serverHeaderTime = 100 * time.Millisecond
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
