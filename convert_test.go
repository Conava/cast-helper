package main

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestNeedsConvert(t *testing.T) {
	for _, c := range []struct {
		v      videoInfo
		want   bool
		tw, th int
	}{
		{videoInfo{width: 7680, height: 4320, codec: "video/x-h265"}, true, 3840, 2160},
		{videoInfo{width: 4320, height: 7680, codec: "video/x-h265"}, true, 2160, 3840},
		{videoInfo{width: 3840, height: 2160, codec: "video/x-h265"}, false, 3840, 2160},
		{videoInfo{width: 1920, height: 1080, codec: "video/x-av1"}, true, 1920, 1080},
		{videoInfo{width: 5760, height: 2880, codec: "video/x-h264"}, true, 3840, 1920},
	} {
		w, h := c.v.target()
		if c.v.needsConvert() != c.want || w != c.tw || h != c.th {
			t.Errorf("%+v: convert %v to %dx%d", c.v, c.v.needsConvert(), w, h)
		}
	}
}

// The whole VA-API conversion, so that any change to it is deliberate.
func TestConvertPipelineVAAPI(t *testing.T) {
	const (
		video = "filesrc name=src ! decodebin name=d d. ! queue ! {postproc} ! " +
			"video/x-raw(memory:VAMemory),width=3840,height=2160 ! " +
			"{encoder} rate-control=cbr bitrate=30000 key-int-max=60 b-frames=0 ! h265parse ! " +
			"video/x-h265,stream-format=hvc1 ! mux.video_0 "
		audio = "d. ! queue ! audioconvert ! audioresample ! avenc_aac bitrate=256000 ! aacparse ! mux.audio_0 "
		mux   = "mp4mux name=mux faststart=true ! filesink name=sink"
	)
	postproc, encoder, _ := vaElements("hevc")
	names := strings.NewReplacer("{postproc}", postproc, "{encoder}", encoder)
	for _, tc := range []struct {
		name  string
		audio bool
		want  string
	}{
		{"with sound", true, video + audio + mux},
		{"without sound", false, video + mux},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := convertPipeline(videoInfo{width: 7680, height: 4320, codec: "video/x-h265", audio: tc.audio})
			if want := names.Replace(tc.want); got != want {
				t.Errorf("pipeline =\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// Set CONVERT_FILE to a real video to check probing and GPU conversion.
func TestConvertFile(t *testing.T) {
	file := os.Getenv("CONVERT_FILE")
	if file == "" {
		t.Skip("set CONVERT_FILE")
	}
	v, err := probeVideo(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("probe: %+v needsConvert=%v", v, v.needsConvert())
	last := 0.0
	out, err := convertVideo(context.Background(), file, v, func(p float64) { last = p })
	defer os.Remove(out)
	if err != nil {
		t.Fatal(err)
	}
	got, err := probeVideo(out)
	t.Logf("output: %+v %v, last progress %.2f", got, err, last)
	if got.width*got.height > maxPixels || got.codec != "video/x-h265" || !got.audio {
		t.Errorf("bad output %+v", got)
	}
}
