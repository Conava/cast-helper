package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"
)

// Without a VA-API encoder the screen is encoded by NVENC or, as the last
// choice, by the CPU. There are two ways to get the picture from the compositor
// to the encoder: OpenGL, where the GPU scales it, and a copy through system
// memory. Whether a compositor's buffers can be imported in OpenGL only shows
// with the first frame (see dmabuf.go), so startWays waits for one and otherwise
// tries the next way.

const (
	kindVAAPI = "vaapi"
	kindNVENC = "nvenc"
	kindCPU   = "cpu"
)

// videoEncoder is a GStreamer encoder for one codec. VA-API encoders carry only
// their names, because videoPipeline builds their pipelines.
type videoEncoder struct {
	kind, codec, element string

	live         string // properties for mirroring, with the GOP length and the bitrate to fill in
	format       string // of the raw picture it takes
	bitrateScale int    // turns kbit/s into the unit of its bitrate property
	glMemory     bool   // takes the picture as an OpenGL texture
}

// pickEncoders lists the encoders for codec in the order to try them. Tests
// replace it.
var pickEncoders = func(codec string) []videoEncoder {
	nodes, _ := filepath.Glob("/dev/dri/renderD*")
	_, minor, _ := gstRelease()
	return chooseEncoders(codec, nodes, hasElement, minor)
}

// chooseEncoders lists a VA-API encoder alone: falling back would hide a problem
// with its driver.
func chooseEncoders(codec string, nodes []string, has func(string) bool, gstMinor uint32) (all []videoEncoder) {
	if fakeGPU == "" {
		if _, enc, ok := pickVAElements(codec, nodes, has); ok {
			return []videoEncoder{{kind: kindVAAPI, codec: codec, element: enc, format: "NV12", bitrateScale: 1}}
		}
		if e, ok := chooseNVENC(codec, has, gstMinor); ok {
			all = append(all, e)
		}
	}
	if codec == "h264" {
		all = append(all, chooseCPU(has)...)
	}
	return all
}

// nvencMinor is the first GStreamer 1.x whose NVENC encoders have the presets.
const nvencMinor = 24

// chooseNVENC names the encoder by GStreamer version: before 1.26 it is called
// nvcudah264enc, and nvh264enc is an older element with other properties. The
// properties leave out those that only exist on some GPUs, such as bframes,
// because they would fail to parse on the others. tune only counts together
// with a preset.
func chooseNVENC(codec string, has func(string) bool, gstMinor uint32) (videoEncoder, bool) {
	name, rate, zeroDelay := "nv", "rc-mode", "zerolatency"
	switch {
	case gstMinor < nvencMinor:
		return videoEncoder{}, false
	case gstMinor < 26:
		name, rate, zeroDelay = "nvcuda", "rate-control", "zero-reorder-delay"
	}
	e := videoEncoder{kind: kindNVENC, codec: codec, element: name + "h264enc", format: "NV12", bitrateScale: 1, glMemory: true,
		live: "preset=p4 tune=low-latency " + rate + "=cbr " + zeroDelay + "=true aud=true repeat-sequence-header=true gop-size=%d bitrate=%d"}
	if codec == "hevc" {
		e.element = name + "h265enc"
	}
	return e, has(e.element)
}

// nvEncoders lists the NVENC encoders GStreamer offers. Tests replace it.
var nvEncoders = func() (all []videoEncoder) {
	_, minor, _ := gstRelease()
	for _, codec := range []string{"hevc", "h264"} {
		if e, ok := chooseNVENC(codec, hasElement, minor); ok {
			all = append(all, e)
		}
	}
	return all
}

// nvencProblem says why NVENC can't encode, nil if it can. It never starts
// NVENC, so it counts as working until a test has failed.
func nvencProblem() error {
	if fakeGPU != "" {
		return errors.New("this build hides NVENC")
	}
	_, minor, _ := gstRelease()
	err := errors.New("GStreamer's nvcodec plugin offers no encoder")
	switch {
	case minor > 0 && minor < nvencMinor:
		err = fmt.Errorf("GStreamer 1.%d is too old for NVENC", minor)
	case !nvInstalled():
		err = errors.New("GStreamer's nvcodec plugin is not installed")
	}
	var failed error
	untested := false
	for _, e := range nvEncoders() {
		switch tested, last := lastTest(e.element); {
		case !tested:
			untested = true
		case last == nil:
			return nil
		case failed == nil:
			failed = last
		}
	}
	switch {
	case failed != nil:
		return failed
	case untested:
		return nil
	}
	return err
}

// The CPU encodes at most this size: 4K takes about four times the CPU time.
const cpuMaxWidth, cpuMaxHeight = 1920, 1080

// chooseCPU lists the H.264 encoders that run on the CPU. x264 gives the better
// picture for the same CPU time.
func chooseCPU(has func(string) bool) (all []videoEncoder) {
	threads := encoderThreads(runtime.NumCPU())
	for _, e := range []videoEncoder{
		{element: "x264enc", format: "NV12", bitrateScale: 1,
			live: fmt.Sprintf("speed-preset=superfast tune=zerolatency threads=%d vbv-buf-capacity=200 ", threads) + "key-int-max=%d bitrate=%d"},
		{element: "openh264enc", format: "I420", bitrateScale: 1000,
			live: fmt.Sprintf("rate-control=bitrate complexity=low multi-thread=%d slice-mode=auto ", threads) + "gop-size=%d bitrate=%d"},
	} {
		if has(e.element) {
			e.kind, e.codec = kindCPU, "h264"
			all = append(all, e)
		}
	}
	return all
}

// encoderThreads leaves half of the CPUs to whatever is being mirrored.
func encoderThreads(cpus int) int { return min(max(cpus/2, 1), 4) }

// cpuEncoder reports whether an encoder that runs on the CPU works. Being
// registered isn't enough: Fedora ships an OpenH264 library that does nothing.
var cpuEncoder = func() bool {
	return slices.ContainsFunc(chooseCPU(hasElement), func(e videoEncoder) bool { return encoderWorks(context.Background(), e) == nil })
}

// describe is the encoder as part of a mirroring pipeline, with a key frame
// every two seconds.
func (e videoEncoder) describe(fps, kbps int) string {
	return e.element + " name=enc " + fmt.Sprintf(e.live, 2*fps, kbps*e.bitrateScale)
}

const testLimit = 5 * time.Second

// encoderTests holds the last result of encoderWorks by element, nil for success.
var (
	encoderTestsMu sync.Mutex
	encoderTests   = map[string]error{}
)

// encoderWorks encodes two frames, because an encoder can be registered and
// still fail: after a driver update without a reboot, for example. A success
// counts until forgetTests, a failure is tested again. A test that ctx cancels
// says nothing about the encoder, so it leaves no result.
func encoderWorks(ctx context.Context, e videoEncoder) error {
	if tested, err := lastTest(e.element); tested && err == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, caps := e.stream()
	err := testEncode(ctx, fmt.Sprintf("videotestsrc num-buffers=2 ! video/x-raw,format=%s,width=640,height=360,framerate=30/1 ! "+
		"%s ! %s,profile=main ! fakesink", e.format, e.describe(30, 2000), caps), testLimit)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		err = fmt.Errorf("%s failed its test: %w", e.element, err)
		log.Print(err)
	}
	encoderTestsMu.Lock()
	defer encoderTestsMu.Unlock()
	encoderTests[e.element] = err
	return err
}

// forgetTests makes encoderWorks test every encoder again. A driver that broke
// since, by a suspend for example, affects all of them.
func forgetTests() {
	encoderTestsMu.Lock()
	defer encoderTestsMu.Unlock()
	clear(encoderTests)
}

// forgetFailedNVENC makes NVENC count as working until its next test. Some
// failures pass, such as full GPU memory or too many sessions.
func forgetFailedNVENC() {
	encoders := nvEncoders()
	encoderTestsMu.Lock()
	defer encoderTestsMu.Unlock()
	for _, e := range encoders {
		if encoderTests[e.element] != nil {
			delete(encoderTests, e.element)
		}
	}
}

// lastTest is the last result of encoderWorks for an element, without running it.
func lastTest(element string) (tested bool, err error) {
	encoderTestsMu.Lock()
	defer encoderTestsMu.Unlock()
	err, tested = encoderTests[element]
	return tested, err
}

// testEncode runs a pipeline that ends by itself. Tests replace it.
var testEncode = func(ctx context.Context, desc string, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := runGst(ctx, desc, nil, nil)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("no picture within %v", limit)
	}
	return err
}

// stream names the parser and the caps of the encoded stream.
func (e videoEncoder) stream() (parse, caps string) {
	if e.codec == "hevc" {
		return "h265parse", "video/x-h265"
	}
	return "h264parse", "video/x-h264"
}

// gstRelease is the version of the installed GStreamer, zero without one.
func gstRelease() (major, minor, micro uint32) {
	var nano uint32
	if loadGst() == nil {
		gstVersion(&major, &minor, &micro, &nano)
	}
	return major, minor, micro
}

// captureWay is how the picture gets from the compositor to the encoder.
type captureWay string

const (
	wayGL   captureWay = "gl"
	wayCopy captureWay = "copy"
)

func (w captureWay) String() string {
	if w == wayGL {
		return "OpenGL"
	}
	return "a copy through memory"
}

// captureWays lists the ways to try. CAST_CAPTURE=gl or copy limits them to
// one, for testing.
func captureWays() []captureWay {
	nodes, _ := filepath.Glob("/dev/dri/renderD*")
	return orderWays(os.Getenv("CAST_CAPTURE"), len(nodes) > 0)
}

// orderWays puts the copy first without a render node, because OpenGL then runs
// in software and costs far more CPU time than the copy.
func orderWays(only string, renderNode bool) []captureWay {
	switch {
	case only == string(wayGL) || only == string(wayCopy):
		return []captureWay{captureWay(only)}
	case renderNode:
		return []captureWay{wayGL, wayCopy}
	}
	return []captureWay{wayCopy, wayGL}
}

type screenFormat struct{ width, height, fps, kbps int }

// fitShader scales the picture into the output and draws black borders around
// it. A difference of less than 3 pixels is rounding and gets no border. The
// vertex shader is GStreamer's own one in GLSL ES 3.00, since both have to use
// the same version.
const fitShader = `glshader fragment="#version 300 es
precision highp float;
in vec2 v_texcoord;
out vec4 color;
uniform sampler2D tex;
uniform float width, height;
void main() {
  vec2 box = vec2(width, height), src = vec2(textureSize(tex, 0));
  vec2 fit = src * min(box.x / src.x, box.y / src.y);
  fit = mix(fit, box, lessThan(box - fit, vec2(3.0)));
  vec2 p = (v_texcoord - 0.5) * box / fit + 0.5;
  color = vec4(p == clamp(p, 0.0, 1.0) ? texture(tex, p).rgb : vec3(0.0), 1.0);
}" vertex="#version 300 es
in vec4 a_position;
in vec2 a_texcoord;
out vec2 v_texcoord;
void main() { gl_Position = a_position; v_texcoord = a_texcoord; }"`

// captureMemory are the caps of pictures in shared memory.
const captureMemory = "video/x-raw,pixel-aspect-ratio=1/1"

// scaleTo takes the compositor's picture and scales it into w x h with borders.
// raw are the caps it ends in.
func (e videoEncoder) scaleTo(way captureWay, w, h int) (desc, raw string) {
	size := fmt.Sprintf("width=%d,height=%d,pixel-aspect-ratio=1/1", w, h)
	format := fmt.Sprintf("format=%s,colorimetry=bt709,%s", e.format, size)
	raw = "video/x-raw," + format
	if way == wayCopy {
		return captureMemory + " ! videoconvertscale add-borders=true n-threads=2 ! " + raw, raw
	}
	gl := "video/x-raw(memory:GLMemory),"
	desc = "capsfilter name=capture caps=video/x-raw(ANY),pixel-aspect-ratio=1/1 ! glupload name=upload ! glcolorconvert ! " + fitShader + " ! " + gl + size + " ! glcolorconvert ! " + gl + format
	if e.glMemory {
		return desc, gl + format
	}
	return desc + " ! gldownload ! " + raw, raw
}

// screenPipeline is videoPipeline for the encoders other than VA-API. The
// stream is node, reached over the PipeWire connection fd.
func screenPipeline(e videoEncoder, way captureWay, fd uintptr, node uint32, f screenFormat) string {
	return fmt.Sprintf("pipewiresrc name=src fd=%d path=%d do-timestamp=true keepalive-time=%d ! ",
		fd, node, 1+999/f.fps) + e.fromCapture(way, f)
}

// fromCapture is the part of screenPipeline after the source.
func (e videoEncoder) fromCapture(way captureWay, f screenFormat) string {
	scale, raw := e.scaleTo(way, f.width, f.height)
	parse, caps := e.stream()
	// async=false: as in videoPipeline.
	return fmt.Sprintf("%s ! videorate skip-to-first=true ! %s,framerate=%d/1 ! "+
		"queue max-size-buffers=1 max-size-bytes=0 max-size-time=0 leaky=downstream ! %s ! %s,profile=main ! "+
		"%s config-interval=-1 ! %s,stream-format=byte-stream,alignment=au ! appsink name=out sync=false async=false max-buffers=4",
		scale, raw, f.fps, e.describe(f.fps, f.kbps), caps, parse, caps)
}

// rateLimit drops most of the frames a compositor sends beyond the rate of the
// cast. A 144 Hz screen mirrored at 30 fps would otherwise be scaled 144 times
// a second.
//
// A videorate in front of the scaling can't do this: it keeps a frame whose
// buffer pipewiresrc has already given back to the compositor, and with
// drop-only=true it lets everything through for a while after an idle time.
type rateLimit struct {
	period time.Duration
	next   time.Time
}

// newRateLimit passes half again as many frames as the cast needs, because
// videorate picks from them by its own beat. With fewer it repeats some.
func newRateLimit(fps int) *rateLimit {
	return &rateLimit{period: 2 * time.Second / time.Duration(3*fps)}
}

// pass reports whether a frame that arrives now is due. next follows a fixed
// beat and falls behind by one period at most, which allows for jitter.
func (l *rateLimit) pass(now time.Time) bool {
	if now.Before(l.next) {
		return false
	}
	l.next = l.next.Add(l.period)
	if earliest := now.Add(-l.period); l.next.Before(earliest) {
		l.next = earliest
	}
	return true
}

// limitRate drops frames of the source that a cast at fps doesn't need.
func (w *sourceWatch) limitRate(fps int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.limit = newRateLimit(fps)
}

// due reports whether the rate limit, if there is one, passes a frame now.
func (w *sourceWatch) due() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.limit == nil || w.limit.pass(time.Now())
}

// firstPictureLimit is how long a way may take to its first encoded picture.
const firstPictureLimit = 4 * time.Second

// awaitOutput waits for the first encoded picture and keeps it for Read. After
// an error the pipeline is of no more use.
func (p *gstPipeline) awaitOutput(ctx context.Context, limit time.Duration) error {
	for deadline := time.Now().Add(limit); ; {
		select {
		case reason := <-p.failed:
			return errors.New(reason)
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if p.watch != nil && p.watch.refused.Load() {
			return errLinear
		}
		var b []byte
		end := true // stays so when Stop has freed the pipeline
		p.use(func() { b, end = p.tryPull() })
		switch {
		case len(b) > 0:
			p.pending = b
			p.delivered.Store(true)
			return nil
		case end:
			select {
			case reason := <-p.failed: // may arrive after the end of the stream it caused
				return errors.New(reason)
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
				return errors.New("the stream ended without a picture")
			}
		case time.Now().After(deadline):
			return fmt.Errorf("no picture within %v", limit)
		}
	}
}

// startWays starts the screen cast in the first of ways that delivers a picture
// within limit. start starts the pipeline for a way. A pipeline uses up its
// connection to PipeWire, so reconnect opens a new one before each further way.
func startWays(ctx context.Context, ways []captureWay, limit time.Duration,
	start func(captureWay) (*gstPipeline, error), reconnect func(context.Context) error) (*gstPipeline, error) {
	var failed error
	fail := func(err error) {
		if failed != nil {
			err = fmt.Errorf("%w; %w", failed, err) // one line in the log, unlike errors.Join
		}
		failed = err
	}
	for i, way := range ways {
		if i > 0 {
			if err := reconnect(ctx); err != nil {
				fail(err)
				break
			}
		}
		began := time.Now()
		p, err := start(way)
		if err == nil {
			if err = p.awaitOutput(ctx, limit); err == nil {
				log.Printf("screen: first picture over %v after %v", way, time.Since(began).Round(time.Millisecond))
				return p, nil
			}
			p.Stop()
		}
		if ctx.Err() != nil {
			break
		}
		err = fmt.Errorf("screen over %v failed: %w", way, err)
		fail(err)
		if i+1 < len(ways) {
			log.Printf("%v, trying %v", err, ways[i+1])
		} else {
			log.Print(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, failed
}
