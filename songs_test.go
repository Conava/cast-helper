package main

import (
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFormatsForConvertedSongs(t *testing.T) {
	const gb = 1 << 30
	for name, c := range map[string]struct {
		sink          string
		seconds, free float64
		want          string // empty: refused
	}{
		"a song":                         {"audio/mpeg audio/flac audio/wav", 240, 100 * gb, "flacenc"},
		"of unknown length":              {"audio/mpeg audio/flac audio/wav", 0, 100 * gb, "flacenc"},
		"ten hours":                      {"audio/mpeg audio/flac audio/wav", 36000, 100 * gb, "lamemp3enc"},
		"ten hours as FLAC only":         {"audio/flac", 36000, 100 * gb, "flacenc"},
		"ten hours as WAV only":          {"audio/wav", 36000, 100 * gb, ""},
		"little space left, but for MP3": {"audio/mpeg audio/flac", 3000, 0.7 * gb, "lamemp3enc"},
		"no space left":                  {"audio/mpeg audio/flac audio/wav", 240, 0.4 * gb, ""},
		"none of them":                   {"audio/x-ms-wma", 240, 100 * gb, ""},
	} {
		r := &renderer{sink: strings.Fields(c.sink)}
		f, _, err := r.pickFormat(c.seconds, c.free)
		if got, _, _ := strings.Cut(f.encoder, " "); got != c.want || (err != nil) != (c.want == "") {
			t.Errorf("%s: %q %v, want %q", name, got, err, c.want)
		}
	}
}

// A song of a server in a format the device can't play.
func TestALinkInAnotherFormatIsConverted(t *testing.T) {
	isolate(t)
	ogg := filepath.Join(t.TempDir(), "song.ogg")
	if err := runGst(t.Context(), "audiotestsrc num-buffers=200 ! audio/x-raw,rate=48000 ! audioconvert ! opusenc ! oggmux ! filesink name=sink",
		map[string]map[string]string{"sink": {"location": ogg}}, nil); err != nil || !hasElement("flacenc") {
		t.Skip("needs GStreamer with oggmux, opusenc and flacenc: ", err)
	}
	if s := songSeconds(ogg); math.Abs(s-200*1024/48000.0) > 0.2 {
		t.Errorf("the song is %v s long", s)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/ogg")
		http.ServeFile(w, r, ogg)
	}))
	defer srv.Close()
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, queueSource{Source: srv.URL + "/stream?t=secret", Title: "Song"})
	cast.playing(t, 0)
	cast.wait(t, "fetch", func(map[string]any) bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.fetched) == 1 })
	f.set(func() {
		if got := f.fetched[0]; got.contentType != "audio/x-flac" || !strings.HasPrefix(got.body, "fLaC") {
			t.Errorf("fetched %s, %.20q", got.contentType, got.body)
		}
	})
	cast.Stop()
	cast.waitEnd(t)
	if left, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_CACHE_HOME"), "dms", "cast", "[0-9]*")); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

func TestAFailedDownloadLeavesNoFile(t *testing.T) {
	isolate(t)
	was := maxDownload
	maxDownload = 1 << 20
	t.Cleanup(func() { maxDownload = was })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stated":
			w.Header().Set("Content-Length", "2097152")
		case "/broken":
			w.Header().Set("Content-Length", "1000")
			w.Write([]byte("part"))
			return
		case "/refused":
			http.Error(w, "no", http.StatusForbidden)
			return
		case "/ok":
			w.Write([]byte("song"))
			return
		}
		w.(http.Flusher).Flush()
		w.Write(make([]byte, 2<<20))
	}))
	defer srv.Close()
	m := newMediaSession(newHelper(), device{}, asSources(srv.URL), 0, queueOptions{})
	files := func() []string {
		left, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_CACHE_HOME"), "dms", "cast", "*"))
		return left
	}
	for _, path := range []string{"/stated", "/endless", "/broken", "/refused"} {
		if _, err := m.download(srv.URL+path, trail{}); err == nil || len(files()) > 0 {
			t.Errorf("%s: %v, left %v", path, err, files())
		}
	}
	if file, err := m.download(srv.URL+"/ok", trail{}); err != nil || len(files()) != 1 || files()[0] != file {
		t.Errorf("%s %v, files %v", file, err, files())
	}
}
