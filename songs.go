package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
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

const downloading = 3 * time.Minute // ends an endless stream too

var maxDownload float64 = 500 << 20 // of a link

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

func freeSpace(dir string) float64 {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0
	}
	return float64(st.Bavail) * float64(st.Bsize)
}

var discovererInfoDuration func(info uintptr) uint64

var loadDuration = loadOnce(func() error {
	if err := loadDiscoverer(); err != nil {
		return err
	}
	lib, err := purego.Dlopen("libgstpbutils-1.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return err
	}
	purego.RegisterLibFunc(&discovererInfoDuration, lib, "gst_discoverer_info_get_duration")
	return nil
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
	f, name, err := m.renderer.pickFormat(songSeconds(file), freeSpace(dir))
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", m.dev.Name, err)
	}
	element, _, _ := strings.Cut(f.encoder, " ")
	if !hasElement(element) {
		return "", "", &missingError{feature: "convert", missing: []string{"gst-plugins-good"}}
	}
	out, err = newCacheFile("song" + f.ext)
	if err != nil {
		return "", "", err
	}
	it.files = append(it.files, out)
	err = runGst(ctx, "filesrc name=src ! decodebin ! audioconvert ! audioresample ! "+
		"audio/x-raw,format=S16LE,channels=[1,2],rate={44100,48000} ! "+f.encoder+" ! filesink name=sink",
		map[string]map[string]string{"src": {"location": file}, "sink": {"location": out}}, m.setItemProgress(it))
	if err != nil {
		os.Remove(out)
	}
	return out, name, err
}

// download fetches a song that has to be converted.
func (m *mediaSession) download(ctx context.Context, link string, o *origin) (file string, err error) {
	ctx, cancel := context.WithTimeout(ctx, downloading)
	defer cancel()
	resp, err := openLink(ctx, http.MethodGet, link, nil, o)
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
	tooLarge := errors.New("the song is too large to convert")
	limit := int64(min(maxDownload, freeSpace(dir)-spaceKept))
	if limit <= 0 || resp.ContentLength > limit {
		return "", tooLarge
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
	n, err := io.Copy(f, io.LimitReader(resp.Body, limit+1))
	err = errors.Join(err, f.Close())
	if err == nil && n > limit {
		err = tooLarge
	}
	return out, err
}

// songSeconds is a song's length, 0 when it can't be told.
func songSeconds(file string) float64 {
	if loadDuration() != nil {
		return 0
	}
	defer useGst()()
	var gerr *gError
	d := discovererNew(uint64(10*time.Second), unsafe.Pointer(&gerr))
	if d == 0 {
		return 0
	}
	defer gObjectUnref(d)
	info := discovererDiscoverURI(d, (&url.URL{Scheme: "file", Path: file}).String(), unsafe.Pointer(&gerr))
	if info == 0 {
		return 0
	}
	defer gObjectUnref(info)
	ns := discovererInfoDuration(info)
	if ns > uint64(1000*time.Hour) { // GStreamer's "unknown" is the largest number
		return 0
	}
	return time.Duration(ns).Seconds()
}
