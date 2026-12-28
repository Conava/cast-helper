package main

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Songs a DLNA or Sonos device can't play, converted to a format it can. The
// whole song is converted before it plays.

type songFormat struct {
	contentType, ext, encoder string
	rate                      float64 // bytes a second at most
}

var (
	flac = songFormat{"audio/flac", ".flac", "flacenc", 192_000}
	mp3  = songFormat{"audio/mpeg", ".mp3", "lamemp3enc target=bitrate cbr=true bitrate=320", 40_000}
	wav  = songFormat{"audio/wav", ".wav", "wavenc", 192_000}
)

const (
	longSong  = 3600      // seconds from which a small format counts more
	maxWAV    = 1<<32 - 1 // its header can't state more
	spaceKept = 500 << 20 // free space a conversion leaves
)

// How long a song may take to download. Tests change these.
var (
	downloading = 3 * time.Minute
	// A song without a stated length may be a stream without an end. After this
	// time it counts as one, unless more has arrived than a live one sends.
	unknownWait       = 30 * time.Second
	liveBytes   int64 = 8 << 20 // uncompressed CD sound comes to 5.3 million
)

const (
	errTooSlow  = linkProblem("the song takes too long to download")
	errTooLarge = linkProblem("the song is too large to download")
)

// Tests change these too.
var (
	maxDownload float64 = 500 << 20 // of a link
	sizeSlack   float64 = 1 << 30   // that a converted song may be off its planned size
	sizeCheck           = time.Second
	idleTime            = time.Minute // without a new byte, which some broken files lead to
)

// pickFormat finds what to convert a song of that length to, within the free space.
func (r *renderer) pickFormat(seconds, free float64) (f songFormat, name string, err error) {
	order := []songFormat{flac, mp3, wav}
	if seconds > longSong {
		order = []songFormat{mp3, flac, wav}
	}
	if seconds == 0 { // not known
		seconds = longSong
	}
	err = errors.New("the device plays none of the formats songs are converted to")
	for _, f := range order {
		name, ok := r.accepts(f.contentType)
		if !ok {
			continue
		}
		size := seconds * f.rate
		if size+spaceKept <= free && (f != wav || size <= maxWAV) {
			return f, name, nil
		}
		err = errors.New("the song is too long to convert into the free space")
	}
	return songFormat{}, "", err
}

var freeSpace = func(dir string) float64 {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0
	}
	return float64(st.Bavail) * float64(st.Bsize)
}

var (
	discovererInfoDuration  func(info uintptr) uint64
	discovererAudioRate     func(stream uintptr) uint32
	discovererAudioChannels func(stream uintptr) uint32
)

var loadSound = loadOnce(func() error {
	if err := loadDiscoverer(); err != nil {
		return err
	}
	return loadSymbols(map[string]map[string]any{"libgstpbutils-1.0.so.0": {
		"gst_discoverer_info_get_duration":          &discovererInfoDuration,
		"gst_discoverer_audio_info_get_sample_rate": &discovererAudioRate,
		"gst_discoverer_audio_info_get_channels":    &discovererAudioChannels,
	}})
})

// convertSong converts a file for the device, and returns the name the device
// has for the new type.
func (m *mediaSession) convertSong(ctx context.Context, it *queueItem, file string) (out, name string, err error) {
	if err := need("files"); err != nil {
		return "", "", err
	}
	dir, err := cacheDir()
	if err != nil {
		return "", "", err
	}
	probed := probeSound(file)
	f, name, err := m.renderer.pickFormat(probed.seconds, freeSpace(dir))
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", m.dev.Name, err)
	}
	element, _, _ := strings.Cut(f.encoder, " ")
	const good = "gst-plugins-good"
	if !hasElement(element) {
		rescan()
	}
	if !hasElement(element) || faked(good) {
		return "", "", &missingError{feature: "convert", missing: []string{good}}
	}
	out, err = newCacheFile("song" + f.ext)
	if err != nil {
		return "", "", err
	}
	it.files = append(it.files, out)
	limit := 2*cmp.Or(probed.seconds, longSong)*f.rate + sizeSlack
	convert := func() error {
		ctx, stop := guardSize(ctx, out, limit)
		defer stop()
		err := runGst(ctx, "filesrc name=src ! decodebin ! audioconvert ! audioresample ! "+
			"audio/x-raw,format=S16LE,channels=[1,2],rate={44100,48000} ! "+f.encoder+" ! filesink name=sink",
			map[string]map[string]string{"src": {"location": file}, "sink": {"location": out}}, m.setItemProgress(it))
		if sizeOf(out) > limit {
			return errTooLong
		}
		if ctx.Err() != nil && err != nil {
			return context.Cause(ctx)
		}
		return err
	}
	err = convert()
	var noPlugin noPluginError
	switch {
	case errors.As(err, &noPlugin) && noSongs.MatchString(noPlugin.Error()):
		err = errNoSong
	// With a second track, a missing decoder leaves the pipeline waiting.
	case (noPlugin != "" || err == errStuck && probed.channels > 0) && !hasElement("avenc_aac"):
		if err = needPackage("convert", "gst-libav"); err == nil { // installed meanwhile
			err = convert()
		}
	}
	if err != nil {
		os.Remove(out)
	}
	return out, name, err
}

var (
	errTooLong = errors.New("the song is much longer than it says")
	errNoSpace = errors.New("there is too little free space to go on converting the song")
	errStuck   = errors.New("nothing more came out of the song")
	errNoSong  = errors.New("the file is a page or a playlist, not a song")
)

// noSongs are the types GStreamer names when it has nothing to open a page or a
// playlist with, see keepClosed. No package helps then.
var noSongs = regexp.MustCompile(`\((text/|application/(x-hls|dash\+xml|vnd\.ms-sstr\+xml|sdp|xml|smil|xges))`)

func sizeOf(file string) float64 {
	st, err := os.Stat(file)
	if err != nil {
		return 0
	}
	return float64(st.Size())
}

// guardSize ends the context once a file grows over the limit, fills the disk or
// stops growing. A small song can state a length of seconds and go on for days.
func guardSize(ctx context.Context, file string, limit float64) (guarded context.Context, stop func()) {
	guarded, cancel := context.WithCancelCause(ctx)
	tick, done := time.NewTicker(sizeCheck), make(chan struct{})
	go func() {
		defer close(done)
		defer tick.Stop()
		last, since := 0.0, time.Now()
		for {
			select {
			case <-guarded.Done():
				return
			case <-tick.C:
				size := sizeOf(file)
				if size > last {
					last, since = size, time.Now()
				}
				if size > limit {
					cancel(errTooLong)
				}
				if time.Since(since) > idleTime {
					cancel(errStuck)
				}
				if freeSpace(filepath.Dir(file)) < spaceKept {
					cancel(errNoSpace)
				}
			}
		}
	}()
	return guarded, func() { cancel(nil); <-done }
}

// download fetches a song that can't be passed on as it is. It gives up early
// on what may be a live stream.
func (m *mediaSession) download(ctx context.Context, link string, o *origin, maybeLive bool) (file string, err error) {
	ctx, cancel := context.WithTimeoutCause(ctx, downloading, errTooSlow)
	defer cancel()
	ctx, giveUp := context.WithCancelCause(ctx)
	defer giveUp(nil)
	resp, err := openLink(ctx, answerTime, http.MethodGet, link, nil, o)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the server of the link answered HTTP %d", resp.StatusCode)
	}
	dir, err := cacheDir()
	if err != nil {
		return "", err
	}
	limit := int64(min(maxDownload, freeSpace(dir)-spaceKept))
	if limit <= 0 || resp.ContentLength > limit {
		return "", errTooLarge
	}
	out, err := newCacheFile("download")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.Remove(out)
		}
	}()
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	var got byteCount
	if enough := liveBytes; maybeLive {
		defer time.AfterFunc(unknownWait, func() {
			if got.Load() < enough {
				giveUp(errTooSlow)
			}
		}).Stop()
	}
	n, err := io.Copy(io.MultiWriter(f, &got), io.LimitReader(resp.Body, limit+1))
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err == nil && n > limit {
		err = errTooLarge
	}
	return out, err
}

// byteCount counts what is written to it.
type byteCount struct{ atomic.Int64 }

func (c *byteCount) Write(p []byte) (int, error) {
	c.Add(int64(len(p)))
	return len(p), nil
}

// sound is what is known about a song, 0 for what isn't.
type sound struct {
	seconds        float64
	rate, channels int
}

// tooFine says whether a Sonos speaker refuses a song for its quality.
func (m *mediaSession) tooFine(s sound) bool {
	return m.dev.upnp.sonos && (s.rate > 48000 || s.channels > 2)
}

func probeSound(file string) (s sound) {
	if loadSound() != nil {
		return s
	}
	probeFile(file, func(info uintptr) {
		if ns := discovererInfoDuration(info); ns <= uint64(1000*time.Hour) { // GStreamer's "unknown" is the largest number
			s.seconds = time.Duration(ns).Seconds()
		}
		if streams := discovererAudioStreams(info); streams != nil {
			s.rate, s.channels = int(discovererAudioRate(streams.data)), int(discovererAudioChannels(streams.data))
			discovererListFree(streams)
		}
	})
	return s
}

const headSize = 64 // enough for exactType and headSound

func headOf(file string) []byte {
	f, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	b := make([]byte, headSize)
	n, _ := io.ReadFull(f, b)
	return b[:n]
}

func headHas(head []byte, at int, text string) bool {
	return len(head) >= at+len(text) && string(head[at:at+len(text)]) == text
}

// exactType tells formats apart that share a name but not every device: Opus
// from Vorbis in an Ogg file, and AAC in an MP4 file from AAC as it is.
func exactType(ct, name string, head []byte) string {
	is := func(format string) bool { return slices.Contains(namesOf(format), ct) }
	adts := len(head) > 1 && head[0] == 0xff && head[1]&0xf6 == 0xf0
	switch {
	case is("audio/ogg") && headHas(head, 28, "OpusHead"):
		return "audio/opus"
	case is("audio/aac") && headHas(head, 4, "ftyp"):
		return "audio/mp4"
	case is("audio/mp4") && (adts || strings.EqualFold(path.Ext(name), ".aac") && !headHas(head, 4, "ftyp")):
		return "audio/aac"
	}
	return ct
}

// headSound reads the quality from the start of a FLAC, WAV or Ogg Vorbis file.
func headSound(head []byte) (s sound) {
	if len(head) < 44 {
		return s
	}
	le := binary.LittleEndian
	switch {
	case headHas(head, 0, "fLaC"):
		packed := binary.BigEndian.Uint32(head[18:])
		s.rate, s.channels = int(packed>>12), int(packed>>9&7)+1
	case headHas(head, 8, "WAVEfmt "):
		s.rate, s.channels = int(le.Uint32(head[24:])), int(le.Uint16(head[22:]))
	case headHas(head, 28, "\x01vorbis"):
		s.rate, s.channels = int(le.Uint32(head[40:])), int(head[39])
	}
	return s
}
