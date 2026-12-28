package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
	cast.Wait(30 * time.Second)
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
		if _, err := m.download(t.Context(), srv.URL+path, &origin{}, false); err == nil || len(files()) > 0 {
			t.Errorf("%s: %v, left %v", path, err, files())
		}
	}
	if file, err := m.download(t.Context(), srv.URL+"/ok", &origin{}, false); err != nil || len(files()) != 1 || files()[0] != file {
		t.Errorf("%s %v, files %v", file, err, files())
	}
}

// makeSong writes a song of the pipeline's kind, or skips the test.
func makeSong(t *testing.T, name, pipeline string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), name)
	if err := runGst(t.Context(), pipeline+" ! filesink name=sink", map[string]map[string]string{"sink": {"location": file}}, nil); err != nil || !hasElement("flacenc") {
		t.Skip("needs GStreamer with the elements of ", pipeline, ": ", err)
	}
	return file
}

func cachedFiles() []string {
	left, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_CACHE_HOME"), "dms", "cast", "[0-9]*"))
	return left
}

// Sonos plays Vorbis but not Opus, both in Ogg files, and nothing above 48 kHz
// or with more than two channels.
func TestSongsADeviceDoesntPlayAreConverted(t *testing.T) {
	const sonos = "http-get:*:audio/mpeg:*,http-get:*:application/ogg:*,http-get:*:audio/flac:*,http-get:*:audio/wav:*,http-get:*:audio/mp4:*,http-get:*:audio/aac:*"
	tone := "audiotestsrc num-buffers=30 ! audio/x-raw,rate=%s,channels=%s ! audioconvert ! "
	for name, c := range map[string]struct {
		file, rate, channels, encoder string
		sink                          string
		dlna                          bool // else Sonos
		want                          string
	}{
		"Opus":            {"a.opus", "48000", "2", "opusenc ! oggmux", sonos, false, "converted"},
		"Opus named .ogg": {"a.ogg", "48000", "2", "opusenc ! oggmux", sonos, false, "converted"},
		"Vorbis on a device with Opus in Ogg only": {"a.ogg", "44100", "2", "vorbisenc ! oggmux", `http-get:*:audio/ogg;codecs=opus:*,http-get:*:audio/flac:*`, true, "converted"},
		"Vorbis":                          {"a.ogg", "44100", "2", "vorbisenc ! oggmux", sonos, false, "application/ogg"},
		"Opus on a device that lists it":  {"a.opus", "48000", "2", "opusenc ! oggmux", "http-get:*:audio/opus:*,http-get:*:audio/flac:*", true, "audio/opus"},
		"Opus listed as a codec":          {"a.opus", "48000", "2", "opusenc ! oggmux", `http-get:*:audio/x-ogg;codecs=OPUS:*,http-get:*:audio/flac:*`, true, "audio/x-ogg"},
		"Opus on a device without a list": {"a.opus", "48000", "2", "opusenc ! oggmux", "", true, "audio/ogg"},
		"AAC":                             {"a.aac", "44100", "2", "avenc_aac ! aacparse ! audio/mpeg,stream-format=adts", sonos, false, "audio/aac"},
		"AAC on a device with MP4 only":   {"a.aac", "44100", "2", "avenc_aac ! aacparse ! audio/mpeg,stream-format=adts", "http-get:*:audio/mp4:*,http-get:*:audio/flac:*", true, "converted"},
		"FLAC":                            {"a.flac", "48000", "2", "flacenc", sonos, false, "audio/flac"},
		"FLAC at 96 kHz":                  {"a.flac", "96000", "2", "flacenc", sonos, false, "converted"},
		"FLAC at 96 kHz on DLNA":          {"a.flac", "96000", "2", "flacenc", sonos, true, "audio/flac"},
		"FLAC with six channels":          {"a.flac", "48000", "6", "flacenc", sonos, false, "converted"},
		"WAV at 96 kHz":                   {"a.wav", "96000", "2", "wavenc", sonos, false, "converted"},
		"ALAC at 96 kHz":                  {"a.m4a", "96000", "2", "avenc_alac ! mp4mux", sonos, false, "converted"},
	} {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			file := makeSong(t, c.file, fmt.Sprintf(tone, c.rate, c.channels)+c.encoder)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", typeByExt(c.file))
				http.ServeFile(w, r, file)
			}))
			defer up.Close()
			s, err := newServer("127.0.0.1:0", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			for _, source := range []string{file, up.URL + "/" + c.file} {
				if name == "ALAC at 96 kHz" && isLink(source) {
					continue // its quality isn't at the start of the file
				}
				m := newMediaSession(newHelper(), device{Name: "Den", upnp: &upnpDevice{sonos: !c.dlna}}, asSources(source), 0, queueOptions{})
				m.srv, m.renderer = s, &renderer{sink: playableTypes(c.sink)}
				if err := m.prepare(t.Context(), m.items[0]); err != nil {
					t.Fatal(err)
				}
				got := m.items[0].media.contentType
				if len(m.items[0].files) > 0 {
					got = "converted"
					if out := probeSound(m.items[0].files[len(m.items[0].files)-1]); out.rate > 48000 || out.channels > 2 {
						t.Errorf("%s: converted to %+v", source, out)
					}
				}
				if got != c.want {
					t.Errorf("%s: %s, want %s", source, got, c.want)
				}
			}
		})
	}
}

func TestSoundFromTheStartOfASong(t *testing.T) {
	for name, encoder := range map[string]string{"a.flac": "flacenc", "a.wav": "wavenc", "a.ogg": "vorbisenc ! oggmux"} {
		t.Run(name, func(t *testing.T) {
			file := makeSong(t, name, "audiotestsrc num-buffers=20 ! audio/x-raw,rate=88200,channels=2 ! audioconvert ! "+encoder)
			if got := headSound(headOf(file)); got.rate != 88200 || got.channels != 2 {
				t.Errorf("read %+v", got)
			}
			if got := probeSound(file); got.rate != 88200 || got.channels != 2 {
				t.Errorf("GStreamer says %+v", got)
			}
		})
	}
	for n := range headSize { // cut short
		headSound(append([]byte("fLaC"), make([]byte, n)...))
		exactType("audio/ogg", "", make([]byte, n))
	}
}

// A film is no song for a speaker, but some WebM files are songs.
func TestAWebMFilmOnASpeaker(t *testing.T) {
	isolate(t)
	film := makeSong(t, "film.webm", "videotestsrc num-buffers=5 ! video/x-raw,width=64,height=64 ! vp8enc ! webmmux")
	cast := castTo(t, newFakeRenderer(t, "Study", false), queueOptions{}, 0, queueSource{Source: film})
	if code := cast.waitEnd(t); code != "unsupportedFile" || !strings.Contains(fmt.Sprint(cast.err), "video/webm") {
		t.Errorf("ended with %q %v", code, cast.err)
	}
}

func TestAnMKVThatTheDevicePlays(t *testing.T) {
	isolate(t)
	film := makeSong(t, "film.mkv", "videotestsrc num-buffers=5 ! video/x-raw,width=64,height=64 ! vp8enc ! matroskamux")
	f := newFakeRenderer(t, "Study", false)
	f.sink = "http-get:*:video/x-mkv:*"
	cast := castTo(t, f, queueOptions{}, 0, queueSource{Source: film})
	cast.playing(t, 0)
	cast.wait(t, "fetch", func(map[string]any) bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.fetched) == 1 })
	want, _ := os.ReadFile(film)
	f.set(func() {
		if f.fetched[0].contentType != "video/x-mkv" || f.fetched[0].body != string(want) || len(cachedFiles()) > 0 {
			t.Errorf("fetched %s, %d bytes, files %v", f.fetched[0].contentType, len(f.fetched[0].body), cachedFiles())
		}
	})
}

func TestASlowDownloadEnds(t *testing.T) {
	isolate(t)
	was := downloading
	downloading = 100 * time.Millisecond
	t.Cleanup(func() { downloading = was })
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/ogg")
		w.Header().Set("Content-Length", "1000")
		w.Write(make([]byte, 100))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer up.Close()
	cast := castTo(t, newFakeRenderer(t, "Study", false), queueOptions{}, 0, queueSource{Source: up.URL + "/a.ogg"})
	if code := cast.waitEnd(t); code != "loadFailed" || cast.err != errTooSlow || len(cachedFiles()) > 0 {
		t.Errorf("ended with %q %v, files %v", code, cast.err, cachedFiles())
	}
}

func TestASongWithoutItsEncoder(t *testing.T) {
	isolate(t)
	song := makeSong(t, "a.ogg", "audiotestsrc num-buffers=20 ! vorbisenc ! oggmux")
	rescans := 0
	set(t, &rescan, func() { rescans++ })
	convert := func() string {
		f := newFakeRenderer(t, "Study", false)
		cast := castTo(t, f, queueOptions{}, 0, queueSource{Source: song})
		cast.waitEnd(t)
		var missing *missingError
		errors.As(cast.err, &missing)
		return fmt.Sprintf("%s %+v", cast.code, missing)
	}
	want := fmt.Sprintf("missingDependency %+v", &missingError{feature: "convert", missing: []string{"gst-plugins-good"}})
	set(t, &fakeMissing, "gst-plugins-good")
	if got := convert(); got != want {
		t.Errorf("pretended: %s", got)
	}
	set(t, &fakeMissing, "")
	set(t, &flac, songFormat{"audio/flac", ".flac", "nosuch", 192_000})
	rescans = 0
	if got := convert(); got != want || rescans != 1 {
		t.Errorf("not there: %s after %d rescans", got, rescans)
	}
}

// Decoders for AAC and a few others come with gst-libav.
func TestASongWithoutItsDecoder(t *testing.T) {
	if dir := os.Getenv("CAST_DECODER_DIR"); dir != "" {
		sizeCheck, idleTime = 20*time.Millisecond, time.Second
		for file, want := range map[string]string{"song.m4a": "[gst-libav]", "with-text.m4a": "[gst-libav]", "no-song.m4a": ""} {
			m := newMediaSession(newHelper(), device{}, asSources("/a"), 0, queueOptions{})
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			out, _, err := m.convertSong(ctx, m.items[0], filepath.Join(dir, file))
			cancel()
			var missing *missingError
			if named := errors.As(err, &missing); named != (want != "") || named && (missing.feature != "convert" || fmt.Sprint(missing.missing) != want) || err == nil || sizeOf(out) > 0 {
				t.Errorf("%s: %v", file, err)
			}
		}
		return
	}
	song := makeSong(t, "song.m4a", "audiotestsrc num-buffers=20 ! audioconvert ! avenc_aac ! aacparse ! mp4mux")
	dir := filepath.Dir(song)
	os.WriteFile(filepath.Join(dir, "no-song.m4a"), []byte("<SAMI><BODY></BODY></SAMI>"), 0o600)
	os.WriteFile(filepath.Join(dir, "text.srt"), []byte("1\n00:00:00,000 --> 00:00:01,000\nline\n\n"), 0o600)
	if err := runGst(t.Context(), "audiotestsrc num-buffers=200 ! audioconvert ! avenc_aac ! aacparse ! mp4mux name=mux ! filesink name=sink filesrc name=text ! subparse ! text/x-raw,format=utf8 ! mux.",
		map[string]map[string]string{"sink": {"location": filepath.Join(dir, "with-text.m4a")}, "text": {"location": filepath.Join(dir, "text.srt")}}, nil); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(dir, "plugins"), 0o700)
	plugins, _ := filepath.Glob("/usr/lib*/gstreamer-1.0/*.so")
	for _, p := range plugins {
		if name := filepath.Base(p); !slices.Contains([]string{"libgstlibav.so", "libgstfdkaac.so", "libgstfaad.so", "libgstva.so", "libgstnvcodec.so"}, name) {
			os.Symlink(p, filepath.Join(dir, "plugins", name))
		}
	}
	if len(plugins) == 0 {
		t.Skip("needs the plugins of GStreamer in /usr/lib")
	}
	runChild(t, "CAST_DECODER_DIR="+dir, "XDG_CACHE_HOME="+dir+"/cache", "GST_REGISTRY="+dir+"/reg", "GST_PLUGIN_SYSTEM_PATH="+dir+"/plugins")
}

// A few kilobytes can state one second and hold days of silence.
func TestASongThatIsMuchLongerThanItSays(t *testing.T) {
	isolate(t)
	song := makeSong(t, "a.flac", "audiotestsrc wave=silence num-buffers=2600 ! audio/x-raw,format=S16LE,rate=44100,channels=2 ! flacenc")
	b, err := os.ReadFile(song)
	if err != nil {
		t.Fatal(err)
	}
	b[21] &= 0xf0 // the number of samples: one second of the minute there is
	binary.BigEndian.PutUint32(b[22:], 44100)
	os.WriteFile(song, b, 0o600)
	set(t, &sizeSlack, 1<<20)
	for name, c := range map[string]struct {
		slack float64
		want  error
	}{"far off": {1 << 20, errTooLong}, "within reason": {1 << 30, nil}} {
		sizeSlack = c.slack
		m := newMediaSession(newHelper(), device{}, asSources(song), 0, queueOptions{})
		m.renderer = &renderer{sink: []string{"audio/wav"}}
		if out, _, err := m.convertSong(t.Context(), m.items[0], song); err != c.want || (sizeOf(out) > 0) != (err == nil) {
			t.Errorf("%s: %v, %v bytes", name, err, sizeOf(out))
		}
	}
}

func TestAConversionEndsBeforeItFillsTheDisk(t *testing.T) {
	set(t, &sizeCheck, 5*time.Millisecond)
	free := atomic.Int64{}
	set(t, &freeSpace, func(string) float64 { return float64(free.Load()) })
	file := filepath.Join(t.TempDir(), "song.wav")
	os.WriteFile(file, make([]byte, 1000), 0o600)
	for name, c := range map[string]struct {
		free  int64
		limit float64
		want  error
	}{"too large": {1 << 40, 999, errTooLong}, "too little space": {spaceKept - 1, 1000, errNoSpace}} {
		free.Store(c.free)
		ctx, stop := guardSize(t.Context(), file, c.limit)
		select {
		case <-ctx.Done():
		case <-time.After(30 * time.Second):
		}
		if got := context.Cause(ctx); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
		stop()
	}
	free.Store(spaceKept)
	set(t, &idleTime, 20*time.Millisecond)
	ctx, stop := guardSize(t.Context(), file, 1000)
	select {
	case <-ctx.Done():
	case <-time.After(30 * time.Second):
	}
	if got := context.Cause(ctx); got != errStuck {
		t.Errorf("not growing: %v", got)
	}
	stop()
	set(t, &idleTime, time.Minute)
	ctx, stop = guardSize(t.Context(), file, 1000)
	time.Sleep(20 * sizeCheck)
	if ctx.Err() != nil {
		t.Errorf("ended for no reason: %v", context.Cause(ctx))
	}
	stop()
}

// GStreamer takes the first of these for subtitles and then waits for ever.
func TestFilesThatAreNoSongs(t *testing.T) {
	isolate(t)
	if !hasElement("flacenc") {
		t.Skip("needs GStreamer with flacenc")
	}
	set(t, &sizeCheck, 20*time.Millisecond)
	set(t, &idleTime, 500*time.Millisecond)
	for content, want := range map[string]error{
		"<SAMI><BODY></BODY></SAMI>": errStuck,
		"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:12\n#EXTINF:10,\nhttp://127.0.0.1:1/a\n#EXT-X-ENDLIST\n":            errNoSong,
		`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"></MPD>`:                                errNoSong,
		`<?xml version="1.0"?><SmoothStreamingMedia MajorVersion="2" MinorVersion="0" Duration="100"></SmoothStreamingMedia>`: errNoSong,
		`<?xml version="1.0"?><playlist version="1"></playlist>`:                                                              errNoSong,
		"v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=x\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 45678 RTP/AVP 0\r\n":                errNoSong,
		"http://127.0.0.1:1/a\nhttp://127.0.0.1:1/b\n":                                                                        errNoSong,
		"<!doctype html><html><body>an error page</body></html>":                                                              errNoSong,
	} {
		file := filepath.Join(t.TempDir(), "a.ogg")
		os.WriteFile(file, []byte(content), 0o600)
		m := newMediaSession(newHelper(), device{}, asSources(file), 0, queueOptions{})
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		if _, _, err := m.convertSong(ctx, m.items[0], file); err != want {
			t.Errorf("%.40q: %v", content, err)
		}
		cancel()
	}
}

// A photo that shrinks too slowly is still a photo. A cast that ends is no reason
// to send it.
func TestAPhotoThatIsNeverShrunk(t *testing.T) {
	isolate(t)
	if need("photos") != nil {
		t.Skip("needs GStreamer for photos")
	}
	set(t, &photoTime, 500*time.Millisecond)
	file := filepath.Join(t.TempDir(), "a.png")
	os.WriteFile(file, append([]byte("<SAMI><BODY></BODY></SAMI>"), make([]byte, 5<<20)...), 0o600)
	m := newMediaSession(newHelper(), device{}, asSources(file), 0, queueOptions{ShrinkPhotos: true})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if sent, ct, err := m.prepareImage(ctx, m.items[0]); sent != file || ct != "image/png" || err != nil || len(cachedFiles()) > 0 {
		t.Errorf("%s %s %v, files %v", sent, ct, err, cachedFiles())
	}
	stopped, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	set(t, &photoTime, time.Minute)
	if sent, _, err := m.prepareImage(stopped, m.items[0]); err == nil {
		t.Errorf("sent %s after the cast", sent)
	}
}

// CD sound as it is has to stay below the limit for a live stream.
func TestALiveStreamStaysBelowTheLimit(t *testing.T) {
	if cd := 44100 * 2 * 2 * unknownWait.Seconds(); float64(liveBytes) < 1.2*cd {
		t.Errorf("%d bytes, CD sound comes to %v", liveBytes, cd)
	}
}
