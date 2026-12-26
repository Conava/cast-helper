package main

import (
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
