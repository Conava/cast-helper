package main

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
	if ct, err := linkType(t.Context(), server.URL+"/stream?t=secret"); err != nil || ct != "audio/mpeg" {
		t.Fatalf("%q %v", ct, err)
	}
	if referer != "" {
		t.Errorf("the next server got %q", referer)
	}
	if _, err := linkType(t.Context(), server.URL+"/loop"); err == nil {
		t.Error("followed a loop to an answer")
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
