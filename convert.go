package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The TV decodes up to 4K in H.264, HEVC, VP9 and VP8. Anything beyond that
// (an 8K phone video, AV1, MPEG-2) is converted first, to 4K HEVC on the GPU or
// to 1080p H.264 on the CPU; everything else is sent untouched.
const maxPixels = 3840 * 2160

var tvCodecs = []string{"video/x-h264", "video/x-h265", "video/x-vp9", "video/x-vp8"}

type videoInfo struct {
	width, height int
	codec         string // caps media type, e.g. video/x-h265
	audio         bool
}

func (v videoInfo) needsConvert() bool {
	known := false
	for _, c := range tvCodecs {
		known = known || v.codec == c
	}
	return v.width*v.height > maxPixels || !known
}

// target fits the video into 4K, keeping its aspect ratio and even sizes.
func (v videoInfo) target() (w, h int) {
	w, h = v.width, v.height
	if w*h > maxPixels {
		scale := min(3840/float64(max(w, h)), 2160/float64(min(w, h)))
		w, h = int(float64(w)*scale), int(float64(h)*scale)
	}
	return w &^ 1, h &^ 1
}

// cpuTarget is target for the CPU, which gets at most 1080p, or 1080x1920 for
// portrait videos.
func (v videoInfo) cpuTarget() (w, h int) {
	w, h = v.width, v.height
	if scale := min(cpuMaxWidth/float64(max(w, h)), cpuMaxHeight/float64(min(w, h))); scale < 1 {
		w, h = int(float64(w)*scale), int(float64(h)*scale)
	}
	return w &^ 1, h &^ 1
}

var (
	discovererNew           func(timeout uint64, gerr unsafe.Pointer) uintptr
	discovererDiscoverURI   func(d uintptr, uri string, gerr unsafe.Pointer) uintptr
	discovererVideoStreams  func(info uintptr) *gList
	discovererAudioStreams  func(info uintptr) *gList
	discovererVideoWidth    func(vinfo uintptr) uint32
	discovererVideoHeight   func(vinfo uintptr) uint32
	discovererStreamCaps    func(sinfo uintptr) uintptr
	discovererListFree      func(list *gList)
	gstCapsGetStructure     func(caps uintptr, index uint32) uintptr
	gstStructureGetName     func(s uintptr) *byte
	gstElementQueryPosition func(el uintptr, format int32, cur *int64) bool
	gstElementQueryDuration func(el uintptr, format int32, dur *int64) bool
	gObjectUnref            func(obj uintptr)
)

var loadDiscoverer = loadOnce(func() error {
	if err := loadGst(); err != nil {
		return err
	}
	for name, fns := range map[string]map[string]any{
		"libgstpbutils-1.0.so.0": {
			"gst_discoverer_new": &discovererNew, "gst_discoverer_discover_uri": &discovererDiscoverURI,
			"gst_discoverer_info_get_video_streams": &discovererVideoStreams,
			"gst_discoverer_info_get_audio_streams": &discovererAudioStreams,
			"gst_discoverer_video_info_get_width":   &discovererVideoWidth,
			"gst_discoverer_video_info_get_height":  &discovererVideoHeight,
			"gst_discoverer_stream_info_get_caps":   &discovererStreamCaps,
			"gst_discoverer_stream_info_list_free":  &discovererListFree,
		},
		"libgstreamer-1.0.so.0": {
			"gst_caps_get_structure": &gstCapsGetStructure, "gst_structure_get_name": &gstStructureGetName,
			"gst_element_query_position": &gstElementQueryPosition,
			"gst_element_query_duration": &gstElementQueryDuration,
		},
		"libgobject-2.0.so.0": {"g_object_unref": &gObjectUnref},
	} {
		lib, err := purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return err
		}
		for sym, fn := range fns {
			purego.RegisterLibFunc(fn, lib, sym)
		}
	}
	return nil
})

// probeVideo reads the first video stream's size and codec.
func probeVideo(file string) (videoInfo, error) {
	if err := loadDiscoverer(); err != nil {
		return videoInfo{}, err
	}
	defer useGst()()
	var gerr *gError
	d := discovererNew(uint64(10*time.Second), unsafe.Pointer(&gerr))
	if d == 0 {
		return videoInfo{}, fmt.Errorf("discoverer: %s", gerrorMessage(gerr))
	}
	defer gObjectUnref(d)
	info := discovererDiscoverURI(d, (&url.URL{Scheme: "file", Path: file}).String(), unsafe.Pointer(&gerr))
	if info == 0 {
		return videoInfo{}, fmt.Errorf("probe: %s", gerrorMessage(gerr))
	}
	defer gObjectUnref(info)

	var v videoInfo
	videos := discovererVideoStreams(info)
	if videos == nil {
		return v, fmt.Errorf("no video stream")
	}
	defer discovererListFree(videos)
	first := videos.data
	v.width, v.height = int(discovererVideoWidth(first)), int(discovererVideoHeight(first))
	if caps := discovererStreamCaps(first); caps != 0 {
		v.codec = cString(gstStructureGetName(gstCapsGetStructure(caps, 0)))
		gstMiniObjectUnref(caps)
	}
	if audios := discovererAudioStreams(info); audios != nil {
		v.audio = true
		discovererListFree(audios)
	}
	return v, nil
}

// convertPipeline is the VA-API conversion, where the picture stays on the GPU.
// The caller of this and systemPipeline sets the file locations on src, sink and
// mux.
func convertPipeline(v videoInfo) string {
	w, h := v.target()
	postproc, enc, _ := vaElements("hevc")
	return muxed(v, fmt.Sprintf("%s ! video/x-raw(memory:VAMemory),width=%d,height=%d ! "+
		"%s rate-control=cbr bitrate=30000 key-int-max=60 b-frames=0 ! h265parse ! video/x-h265,stream-format=hvc1", postproc, w, h, enc))
}

// size is what e converts v to.
func (v videoInfo) size(e videoEncoder) (w, h int) {
	if e.kind == kindCPU {
		return v.cpuTarget()
	}
	return v.target()
}

// systemPipeline is the conversion with NVENC or a CPU encoder, which take the
// picture from system memory.
func systemPipeline(v videoInfo, e videoEncoder) string {
	w, h := v.size(e)
	var enc string
	switch {
	case e.element == "x264enc":
		enc = fmt.Sprintf("speed-preset=veryfast bitrate=12000 key-int-max=60 bframes=0 threads=%d", convertThreads(runtime.NumCPU()))
	case e.element == "openh264enc":
		enc = fmt.Sprintf("rate-control=bitrate bitrate=%d gop-size=60 multi-thread=%d slice-mode=auto",
			12000*e.bitrateScale, convertThreads(runtime.NumCPU()))
	default:
		rate := "rc-mode"
		if strings.HasPrefix(e.element, "nvcuda") { // GStreamer 1.24
			rate = "rate-control"
		}
		enc = "preset=p4 tune=high-quality " + rate + "=cbr bitrate=30000 gop-size=60"
	}
	stream := "h265parse ! video/x-h265,stream-format=hvc1"
	if e.codec == "h264" {
		stream = "h264parse ! video/x-h264,stream-format=avc"
		enc += " ! video/x-h264,profile=main"
	}
	// NVENC refuses interlaced frames, and OpenH264 encodes them combed.
	return muxed(v, fmt.Sprintf("videoconvertscale n-threads=4 ! video/x-raw,format=%s,width=%d,height=%d ! deinterlace fields=top ! %s %s ! %s",
		e.format, w, h, e.element, enc, stream))
}

// muxed puts the chain that converts the picture into an MP4 pipeline.
func muxed(v videoInfo, video string) string {
	desc := "filesrc name=src ! decodebin name=d d. ! queue ! " + video + " ! mux.video_0 "
	if v.audio {
		desc += "d. ! queue ! audioconvert ! audioresample ! avenc_aac bitrate=256000 ! aacparse ! mux.audio_0 "
	}
	return desc + "mp4mux name=mux faststart=true ! filesink name=sink"
}

// convertThreads is for the encoder. It is higher than encoderThreads, because
// nothing here runs in real time.
func convertThreads(cpus int) int { return min(max(cpus/2, 1), 8) }

// convertCPU lists the CPU encoders. Tests replace it.
var convertCPU = func() []videoEncoder { return chooseCPU(hasElement) }

// conversionEncoder picks HEVC on the GPU, else H.264 on the CPU. The CPU also
// stands in where VA-API only encodes H.264.
func conversionEncoder(ctx context.Context) (videoEncoder, error) {
	var failed []string
	for _, e := range append(pickEncoders("hevc"), convertCPU()...) {
		if e.kind != kindVAAPI {
			if err := encoderWorks(ctx, e); err != nil {
				if ctx.Err() != nil {
					return videoEncoder{}, ctx.Err()
				}
				failed = append(failed, err.Error())
				continue
			}
		}
		return e, nil
	}
	msg := "no working encoder to convert with"
	if len(failed) > 0 {
		msg += ": " + strings.Join(failed, "; ")
	}
	return videoEncoder{}, errors.New(msg)
}

// convertVideo re-encodes file into an MP4 the TV plays, reporting progress
// from 0 to 1.
func convertVideo(ctx context.Context, file string, v videoInfo, progress func(float64)) (string, error) {
	e, err := conversionEncoder(ctx)
	if err != nil {
		return "", err
	}
	var desc string
	if e.kind == kindVAAPI {
		desc = convertPipeline(v)
	} else {
		desc = systemPipeline(v, e)
	}
	w, h := v.size(e)
	out, err := newCacheFile("conv.mp4")
	if err != nil {
		return "", err
	}
	start := time.Now()
	codec := map[string]string{"h264": "H.264", "hevc": "HEVC"}[e.codec]
	log.Printf("converting %dx%d %s to %dx%d %s with %s (%s): %s", v.width, v.height, v.codec, w, h, codec, e.element, e.kind, desc)
	err = runGst(ctx, desc, map[string]map[string]string{
		"src":  {"location": file},
		"sink": {"location": out},
		"mux":  {"faststart-file": out + ".part"},
	}, progress)
	if err != nil {
		// CUDA can break after its test passed, by a suspend for example.
		if e.kind == kindNVENC && ctx.Err() == nil {
			forgetTests()
		}
		return out, err
	}
	if progress != nil {
		progress(1) // runGst only reports twice a second
	}
	log.Printf("converted in %s", time.Since(start).Round(time.Millisecond))
	return out, nil
}

// cacheFile names a temporary file in the helper's cache directory; stale
// ones are removed at startup.
func cacheFile(suffix string) (string, error) {
	dir, err := cacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("%d-%s", os.Getpid(), suffix)), nil
}

// newCacheFile is cacheFile with a name no other call returns, for outputs
// that several queue items produce.
func newCacheFile(suffix string) (string, error) {
	dir, err := cacheDir()
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, fmt.Sprintf("%d-*-%s", os.Getpid(), suffix))
	if err != nil {
		return "", err
	}
	f.Close()
	return f.Name(), nil
}

func cacheDir() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "dms", "cast")
	return dir, os.MkdirAll(dir, 0o700)
}

type gList struct{ data, next, prev uintptr }

func cString(p *byte) string {
	if p == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return strings.Clone(string(unsafe.Slice(p, n)))
}
