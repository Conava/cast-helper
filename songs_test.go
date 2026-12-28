package main

import (
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
	if s := probeSound(ogg).seconds; math.Abs(s-200*1024/48000.0) > 0.2 {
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

// A server decides what its song contains. A playlist in it could name any
// address or file of this computer.
func TestAFileOpensNothingElse(t *testing.T) {
	isolate(t)
	if !hasElement("hlsdemux") && !hasElement("hlsdemux2") || !hasElement("flacenc") {
		t.Skip("needs GStreamer with hlsdemux and flacenc")
	}
	private := filepath.Join(t.TempDir(), "private.flac")
	if err := runGst(t.Context(), "audiotestsrc num-buffers=400 ! flacenc ! filesink name=sink", map[string]map[string]string{"sink": {"location": private}}, nil); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	here := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked.Add(1); http.ServeFile(w, r, private) }))
	defer here.Close()
	hls := func(entry string) string {
		return "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:12\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:10,\n" + entry + "\n#EXT-X-ENDLIST\n"
	}
	id3 := "ID3\x04\x00\x00\x00\x00\x00\x0aTIT2\x00\x00\x00\x00\x00\x00"
	for name, content := range map[string]string{
		"a playlist with an address": hls(here.URL + "/admin?reboot=1"),
		"a playlist with a file":     hls("file://" + private),
		"a playlist behind a tag":    id3 + hls(here.URL+"/admin"),
		"a DASH manifest": `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT10S" minBufferTime="PT2S" profiles="urn:mpeg:dash:profile:isoff-on-demand:2011">` +
			`<Period><AdaptationSet mimeType="audio/mp4"><Representation id="1" bandwidth="1000" codecs="mp4a.40.2"><BaseURL>` + here.URL + `/a</BaseURL><SegmentList duration="10"><SegmentURL media="b"/></SegmentList></Representation></AdaptationSet></Period></MPD>`,
		"an editing project": `<ges version='0.7'><project><ressources><asset id='` + here.URL + `/a' extractable-type-name='GESUriClip'/></ressources><timeline/></project></ges>`,
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "song.ogg")
			if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			m := newMediaSession(newHelper(), device{}, asSources(file), 0, queueOptions{})
			if out, _, err := m.convertSong(t.Context(), m.items[0], file); err == nil {
				st, _ := os.Stat(out)
				t.Errorf("converted to %d bytes", st.Size())
			}
			probeSong(file)
			probeVideo(file)
			if n := asked.Swap(0); n > 0 {
				t.Errorf("%d requests to this computer", n)
			}
		})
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
		if _, err := m.download(t.Context(), srv.URL+path, &origin{}, time.Minute); err == nil || len(files()) > 0 {
			t.Errorf("%s: %v, left %v", path, err, files())
		}
	}
	if file, err := m.download(t.Context(), srv.URL+"/ok", &origin{}, time.Minute); err != nil || len(files()) != 1 || files()[0] != file {
		t.Errorf("%s %v, files %v", file, err, files())
	}
}
