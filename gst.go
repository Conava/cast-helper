package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// GStreamer is loaded at run time through purego, so the binary stays static
// and CGO-free while still controlling the encoder of a running pipeline.
var (
	gstInit                 func(argc, argv unsafe.Pointer)
	gstVersion              func(major, minor, micro, nano *uint32)
	gstParseLaunch          func(desc string, err unsafe.Pointer) uintptr
	gstBinGetByName         func(bin uintptr, name string) uintptr
	gstElementSetState      func(el uintptr, state int32) int32
	gstElementSyncState     func(el uintptr) bool
	gstPipelineUseClock     func(pipe, clock uintptr)
	gstPadAddProbe          func(pad uintptr, mask uint32, cb, data, destroy uintptr) uint64
	gstProbeInfoGetBuffer   func(info uintptr) unsafe.Pointer
	gstPadGetCurrentCaps    func(pad uintptr) uintptr
	gstProbeInfoGetEvent    func(info uintptr) unsafe.Pointer
	gstQueryNewAllocation   func(caps uintptr, needPool bool) uintptr
	gstPadPeerQuery         func(pad, query uintptr) bool
	gstBufferPeekMemory     func(buf unsafe.Pointer, idx uint32) uintptr
	gstElementGetStaticPad  func(el uintptr, name string) uintptr
	gstElementGetBus        func(el uintptr) uintptr
	gstPadSendEvent         func(pad, event uintptr) bool
	gstEventNewFlushStart   func() uintptr
	gstBusTimedPopFiltered  func(bus uintptr, timeout uint64, types uint32) uintptr
	gstMessageGetStructure  func(msg uintptr) uintptr
	gstMessageParseError    func(msg uintptr, gerr, debug unsafe.Pointer)
	gstMessageNewEOS        func(src uintptr) uintptr
	gstBusPost              func(bus, msg uintptr) bool
	gstSampleGetBuffer      func(sample uintptr) unsafe.Pointer
	gstBufferGetSize        func(buf unsafe.Pointer) uint64
	gstBufferExtract        func(buf unsafe.Pointer, offset uint64, dest unsafe.Pointer, size uint64) uint64
	gstMiniObjectUnref      func(obj uintptr)
	gstObjectUnref          func(obj uintptr)
	gstUtilSetObjectArg     func(obj uintptr, name, value string)
	gstElementFactoryFind   func(name string) uintptr
	gstFeatureGetPlugin     func(feature uintptr) uintptr
	gstPluginGetVersion     func(plugin uintptr) *byte
	gstElementFactoryMake   func(factory string, name uintptr) uintptr
	gstElementGetFactory    func(el uintptr) uintptr
	gstPluginGetName        func(plugin uintptr) *byte
	gstPadGetTemplateCaps   func(pad uintptr) uintptr
	gstCapsToString         func(caps uintptr) *byte
	gstFree                 func(p unsafe.Pointer) // g_free
	gstErrorFree            func(gerr *gError)
	gstAppSinkTryPullSample func(sink uintptr, timeout uint64) uintptr
	gstAppSinkIsEOS         func(sink uintptr) bool
	gstForceKeyUnit         func(runningTime uint64, allHeaders bool, count uint32) uintptr

	gstRegistryGet          func() uintptr
	gstRegistryFindPlugin   func(registry uintptr, name string) uintptr
	gstRegistryRemovePlugin func(registry, plugin uintptr)
	gstPluginIsLoaded       func(plugin uintptr) bool
	gstUpdateRegistry       func() bool

	gstFactoryList     func(kind uint64, minRank uint32) *featureList
	gstFactoryMetadata func(factory uintptr, key string) *byte
	gstFeatureGetRank  func(feature uintptr) uint32
	gstFeatureSetRank  func(feature uintptr, rank uint32)
	gstFeatureListFree func(list *featureList)
	gstObjectRef       func(obj uintptr) uintptr
	gstCoreErrors      func() uint32
)

const (
	gstStateNull    = 1
	gstStatePlaying = 4
	gstClockNone    = ^uint64(0)
	gstMsgEOS       = 1 << 0
	gstMsgError     = 1 << 1
)

// loadOnce runs load until it succeeds once, so libraries installed after a
// failed attempt are picked up.
func loadOnce(load func() error) func() error {
	var mu sync.Mutex
	done := false
	return func() error {
		mu.Lock()
		defer mu.Unlock()
		if done {
			return nil
		}
		err := load()
		done = err == nil
		return err
	}
}

var loadGst = loadOnce(func() error {
	libs := map[string]map[string]any{
		"libgstreamer-1.0.so.0": {
			"gst_init": &gstInit, "gst_version": &gstVersion, "gst_parse_launch": &gstParseLaunch, "gst_bin_get_by_name": &gstBinGetByName,
			"gst_element_set_state": &gstElementSetState, "gst_element_get_static_pad": &gstElementGetStaticPad,
			"gst_element_sync_state_with_parent": &gstElementSyncState, "gst_pad_add_probe": &gstPadAddProbe,
			"gst_pipeline_use_clock":        &gstPipelineUseClock,
			"gst_pad_probe_info_get_buffer": &gstProbeInfoGetBuffer, "gst_pad_get_current_caps": &gstPadGetCurrentCaps,
			"gst_pad_probe_info_get_event": &gstProbeInfoGetEvent, "gst_query_new_allocation": &gstQueryNewAllocation,
			"gst_event_new_flush_start": &gstEventNewFlushStart, "gst_pad_peer_query": &gstPadPeerQuery,
			"gst_buffer_peek_memory": &gstBufferPeekMemory,
			"gst_element_get_bus":    &gstElementGetBus, "gst_pad_send_event": &gstPadSendEvent,
			"gst_bus_timed_pop_filtered": &gstBusTimedPopFiltered, "gst_message_get_structure": &gstMessageGetStructure,
			"gst_message_parse_error": &gstMessageParseError, "gst_sample_get_buffer": &gstSampleGetBuffer,
			"gst_message_new_eos": &gstMessageNewEOS, "gst_bus_post": &gstBusPost,
			"gst_buffer_get_size": &gstBufferGetSize, "gst_buffer_extract": &gstBufferExtract,
			"gst_mini_object_unref": &gstMiniObjectUnref, "gst_object_unref": &gstObjectUnref,
			"gst_util_set_object_arg": &gstUtilSetObjectArg,
			"gst_registry_get":        &gstRegistryGet, "gst_registry_find_plugin": &gstRegistryFindPlugin,
			"gst_registry_remove_plugin": &gstRegistryRemovePlugin, "gst_plugin_is_loaded": &gstPluginIsLoaded,
			"gst_update_registry":                   &gstUpdateRegistry,
			"gst_element_factory_list_get_elements": &gstFactoryList, "gst_element_factory_get_metadata": &gstFactoryMetadata,
			"gst_plugin_feature_get_rank": &gstFeatureGetRank, "gst_plugin_feature_set_rank": &gstFeatureSetRank,
			"gst_plugin_feature_list_free": &gstFeatureListFree, "gst_object_ref": &gstObjectRef, "gst_core_error_quark": &gstCoreErrors,
			"gst_element_factory_find": &gstElementFactoryFind, "gst_element_factory_make": &gstElementFactoryMake,
			"gst_plugin_feature_get_plugin": &gstFeatureGetPlugin, "gst_plugin_get_version": &gstPluginGetVersion,
			"gst_element_get_factory": &gstElementGetFactory, "gst_plugin_get_name": &gstPluginGetName,
			"gst_pad_get_pad_template_caps": &gstPadGetTemplateCaps, "gst_caps_to_string": &gstCapsToString,
			// From glib, a dependency of this library. The Nix package has no path to open glib by name.
			"g_free": &gstFree, "g_error_free": &gstErrorFree,
		},
		"libgstapp-1.0.so.0": {
			"gst_app_sink_try_pull_sample": &gstAppSinkTryPullSample, "gst_app_sink_is_eos": &gstAppSinkIsEOS,
		},
		"libgstvideo-1.0.so.0": {
			"gst_video_event_new_upstream_force_key_unit": &gstForceKeyUnit,
		},
	}
	if err := loadSymbols(libs); err != nil {
		return err
	}
	gstInit(nil, nil)
	keepClosed()
	return nil
})

// loadSymbols points the variables at the functions of each library.
func loadSymbols(libs map[string]map[string]any) error {
	for name, fns := range libs {
		lib, err := purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return err
		}
		for sym, fn := range fns {
			purego.RegisterLibFunc(fn, lib, sym)
		}
	}
	return nil
}

// featureList is a GList of plugin features.
type featureList struct {
	feature uintptr
	next    *featureList
}

// openers are the demuxers that open the addresses their file names, on the
// network or on this disk, with the ranks they had: those of HLS, DASH and Smooth
// Streaming playlists and of editing projects. Guarded by registryMu.
var openers = map[uintptr]uint32{}

// keepClosed takes the openers out of the choice for a file. A song from a
// server or an odd file could make this computer open anything with them. They
// are found by their class, since other plugins can bring more.
func keepClosed() {
	const demuxers, marginal = 1 << 5, 64
	list := gstFactoryList(demuxers, marginal)
	defer gstFeatureListFree(list)
	for l := list; l != nil; l = l.next {
		class := goString(gstFactoryMetadata(l.feature, "klass"))
		if strings.Contains(class, "Adaptive") || strings.Contains(class, "Editing") {
			openers[gstObjectRef(l.feature)] = gstFeatureGetRank(l.feature)
			gstFeatureSetRank(l.feature, 0)
		}
	}
}

// letOpen undoes keepClosed. An update of the registry saves the ranks to a file
// that all GStreamer apps of the user share.
func letOpen() {
	for feature, rank := range openers {
		gstFeatureSetRank(feature, rank)
		gstObjectUnref(feature)
	}
	clear(openers)
}

// gstPipeline is a running pipeline with an encoder named "enc" and an appsink
// named "out".
type gstPipeline struct {
	pipe, enc, sink uintptr
	pending         []byte
	once            sync.Once
	unuse           func() // see useGst
	stopped         atomic.Bool
	delivered       atomic.Bool // awaitOutput has seen a picture
	failed          chan string // receives the error message if the pipeline fails
	watch           *sourceWatch
	busDone         chan struct{} // closed when the bus goroutine has returned

	mu    sync.RWMutex // held for reading while the objects are in use
	freed bool
}

// use runs f, unless the pipeline's objects have been freed.
func (p *gstPipeline) use(f func()) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.freed {
		return false
	}
	f()
	return true
}

// release drops all references to the GStreamer objects. The pipeline has to
// be in the NULL state, with no goroutine on its bus.
func (p *gstPipeline) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.freed = true
	if p.watch != nil {
		p.watch.close()
	}
	for _, obj := range []uintptr{p.enc, p.sink, p.pipe} {
		if obj != 0 {
			gstObjectUnref(obj)
		}
	}
	p.unuse()
}

// Lost is closed when the screen source stopped delivering frames for good
// (see sourceWatch), which is how a closed shared window shows up. It is nil
// for pipelines without a watched source, so selecting on it never fires.
func (p *gstPipeline) Lost() <-chan struct{} {
	if p.watch == nil {
		return nil
	}
	return p.watch.lost
}

func startGstPipeline(desc string) (*gstPipeline, error) {
	return startPipeline(desc, false, false, nil)
}

// startScreenPipeline runs without a clock, and sourceWatch stamps each frame
// with its arrival time. On a clock the source waits until a frame's stamp is
// due: niri up to 26.04 leaves every stamp at 0, which puts the keepalive
// copies one uptime ahead. PipeWire's own clock restarts near 0 on every
// renegotiation (a window resize) and stalls the source too.
func startScreenPipeline(desc string, bounded bool) (*gstPipeline, error) {
	return startPipeline(desc, true, bounded, nil)
}

func startPipeline(desc string, noClock, bounded bool, reopen func() (int, error)) (*gstPipeline, error) {
	if err := loadGst(); err != nil {
		return nil, fmt.Errorf("loading GStreamer: %w", err)
	}
	debugf("pipeline: %s", desc)
	unuse := useGst()
	pipe, err := parseLaunch(desc)
	if err != nil {
		unuse()
		return nil, fmt.Errorf("parse: %w", err)
	}
	p := &gstPipeline{pipe: pipe, enc: gstBinGetByName(pipe, "enc"), sink: gstBinGetByName(pipe, "out"),
		failed: make(chan string, 1), busDone: make(chan struct{}), unuse: unuse}
	if p.enc == 0 || p.sink == 0 {
		p.release()
		return nil, fmt.Errorf("pipeline needs elements named enc and out")
	}
	if noClock {
		gstPipelineUseClock(pipe, 0)
		if src := gstBinGetByName(pipe, "src"); src != 0 {
			p.watch = watchSource(src, bounded)
			p.watch.reopen = reopen
			p.watch.watchUpload(pipe)
		}
	}
	if gstElementSetState(pipe, gstStatePlaying) == 0 {
		err := refusedStart(pipe)
		gstElementSetState(pipe, gstStateNull)
		p.release()
		return nil, err
	}
	if p.watch != nil {
		go p.watchScreen()
	} else {
		go p.watchBus()
	}
	return p, nil
}

// parseLaunch builds the pipeline desc describes. GStreamer can return one
// along with an error, which is dropped here.
func parseLaunch(desc string) (uintptr, error) {
	var gerr *gError
	pipe := gstParseLaunch(desc, unsafe.Pointer(&gerr))
	if pipe != 0 && gerr == nil {
		return pipe, nil
	}
	err := errors.New(gerrorMessage(gerr))
	if gerr != nil {
		gstErrorFree(gerr)
	}
	if pipe != 0 {
		gstObjectUnref(pipe)
	}
	return 0, err
}

func (p *gstPipeline) watchBus() {
	defer close(p.busDone)
	bus := gstElementGetBus(p.pipe)
	defer gstObjectUnref(bus)
	msg := gstBusTimedPopFiltered(bus, gstClockNone, gstMsgEOS|gstMsgError)
	if msg == 0 {
		return
	}
	defer gstMiniObjectUnref(msg)
	if gstMessageGetStructure(msg) == 0 {
		return // EOS carries no structure
	}
	reason := errorMessage(msg)
	log.Printf("pipeline error: %s", reason)
	p.failed <- reason
}

// refusedStart is the error of a pipeline that failed to start. It has to be
// called before the pipeline goes to NULL, which empties the bus.
func refusedStart(pipe uintptr) error {
	if reason := busErrors(pipe); reason != "" {
		return fmt.Errorf("pipeline refused to start: %s", reason)
	}
	return errors.New("pipeline refused to start")
}

// formatForgotten is how pipewiresrc of PipeWire 1.2 to 1.4 fails on every
// format change after the first: it keeps no list of the formats it accepts.
const formatForgotten = "unhandled format"

// watchScreen handles the errors of a screen pipeline and reconnects its source
// when sourceWatch asks for it. One goroutine does both, so an error it takes
// from the bus never belongs to a source it has replaced since.
func (p *gstPipeline) watchScreen() {
	defer close(p.busDone)
	bus := gstElementGetBus(p.pipe)
	defer gstObjectUnref(bus)
	w := p.watch
	for !p.stopped.Load() {
		msg := gstBusTimedPopFiltered(bus, uint64(staleAfter/4), gstMsgEOS|gstMsgError)
		if msg != 0 && gstMessageGetStructure(msg) == 0 {
			gstMiniObjectUnref(msg) // EOS, which Stop posts to end the wait
		} else if msg != 0 {
			reason := errorMessage(msg)
			gstMiniObjectUnref(msg)
			switch {
			case p.stopped.Load():
				return
			case w.awaitsMemory.Load() && (strings.Contains(reason, formatRefused) || strings.Contains(reason, "not-negotiated")):
				reason = errLinear.Error() + ", and it offers no shared memory: " + reason
				log.Printf("pipeline error: %s", reason)
				p.failed <- reason
				return
			case strings.Contains(reason, formatForgotten):
				w.renegotiate(p)
			case w.mayBeClosing():
				log.Printf("reconnecting to the shared window failed: %s", reason)
			default:
				log.Printf("pipeline error: %s", reason)
				p.failed <- reason
				return
			}
		}
		// Before the first picture, awaitOutput gives up on this pipeline instead.
		if w.refused.Load() && p.delivered.Load() && !w.useSharedMemory(p) {
			log.Printf("pipeline error: %v", errLinear)
			p.failed <- errLinear.Error()
			return
		}
		if !w.stale(time.Now()) {
			continue
		}
		if w.exhausted() {
			log.Printf("no new video frame after %d reconnects, the shared window is gone", maxReconnects)
			w.lostOnce.Do(func() { close(w.lost) })
			return
		}
		w.reconnectSource(&p.stopped)
	}
}

// errorMessage is the text of an error message from the bus, in one line.
func errorMessage(msg uintptr) string { return errorOf(msg).Error() }

// noPluginError is the failure of a pipeline that a plugin is missing for, such
// as a decoder. Its text is translated, so it can't be told by that.
type noPluginError string

func (e noPluginError) Error() string { return string(e) }

func errorOf(msg uintptr) error {
	const missingPlugin = 12
	var gerr *gError
	var debug *byte
	gstMessageParseError(msg, unsafe.Pointer(&gerr), unsafe.Pointer(&debug))
	defer gstFree(unsafe.Pointer(debug))
	if gerr != nil {
		defer gstErrorFree(gerr)
	}
	text := addReason(gerrorMessage(gerr), goString(debug))
	if gerr != nil && gerr.domain == gstCoreErrors() && gerr.code == missingPlugin {
		return noPluginError(text)
	}
	return errors.New(text)
}

// addReason completes messages like "Internal data stream error." with the
// reason, which GStreamer only puts into the debug string, after a line that
// names the place in the code.
func addReason(message, debug string) string {
	message = strings.Join(strings.Fields(message), " ")
	_, reason, _ := strings.Cut(debug, "\n")
	if reason = strings.Join(strings.Fields(reason), " "); reason == "" {
		return message
	}
	return strings.TrimSuffix(message, ".") + ": " + reason
}

// busErrors takes the errors waiting on a pipeline's bus, "" when there are none.
func busErrors(pipe uintptr) string {
	bus := gstElementGetBus(pipe)
	defer gstObjectUnref(bus)
	var reasons []string
	for {
		msg := gstBusTimedPopFiltered(bus, 0, gstMsgError)
		if msg == 0 {
			return strings.Join(reasons, "; ")
		}
		reasons = append(reasons, errorMessage(msg))
		gstMiniObjectUnref(msg)
	}
}

// Pull returns the next buffer from the appsink, one encoded frame or packet.
func (p *gstPipeline) Pull() ([]byte, error) {
	var b []byte
	var end bool
	for b == nil && !end {
		// Released between tries, so that release doesn't wait for a frame.
		if !p.use(func() { b, end = p.tryPull() }) {
			end = true
		}
	}
	if end {
		return nil, io.EOF
	}
	return b, nil
}

// tryPull waits briefly for a buffer. end reports that none will follow.
func (p *gstPipeline) tryPull() (b []byte, end bool) {
	sample := gstAppSinkTryPullSample(p.sink, 100_000_000) // 100 ms
	if sample == 0 {
		return nil, gstAppSinkIsEOS(p.sink) || p.stopped.Load()
	}
	defer gstMiniObjectUnref(sample)
	buf := gstSampleGetBuffer(sample)
	b = make([]byte, gstBufferGetSize(buf))
	if len(b) > 0 {
		gstBufferExtract(buf, 0, unsafe.Pointer(&b[0]), uint64(len(b)))
	}
	return b, false
}

// Read hands out the appsink's buffers as one byte stream.
func (p *gstPipeline) Read(b []byte) (int, error) {
	for len(p.pending) == 0 {
		var err error
		if p.pending, err = p.Pull(); err != nil {
			return 0, err
		}
	}
	n := copy(b, p.pending)
	p.pending = p.pending[n:]
	return n, nil
}

// KeyFrame asks the encoder for a key frame with fresh SPS/PPS. The upstream
// event skips the encoder's stream lock, so it can't block on a full appsink.
// Where the event isn't enough for a VA-API encoder, setting target-usage (to
// the value it has) makes it start over with an IDR frame, without blocking either.
func (p *gstPipeline) KeyFrame() {
	p.use(p.keyFrame)
}

func (p *gstPipeline) keyFrame() {
	var major, minor, micro, nano uint32
	gstVersion(&major, &minor, &micro, &nano)
	if forcesPlainI(major, minor, micro) && fromVA(p.enc) {
		gstUtilSetObjectArg(p.enc, "target-usage", fmt.Sprint(targetUsage))
		return
	}
	pad := gstElementGetStaticPad(p.enc, "src")
	defer gstObjectUnref(pad)
	gstPadSendEvent(pad, gstForceKeyUnit(gstClockNone, true, 0))
}

// fromVA reports whether the va plugin made this element.
func fromVA(el uintptr) bool {
	factory := gstElementGetFactory(el) // not a new reference
	if factory == 0 {
		return false
	}
	plugin := gstFeatureGetPlugin(factory)
	if plugin == 0 {
		return false
	}
	defer gstObjectUnref(plugin)
	return goString(gstPluginGetName(plugin)) == "va"
}

// forcesPlainI reports whether this GStreamer's VA encoders answer a key frame
// request with an I frame that is no IDR frame, which a receiver can't start
// from. 1.24.4 fixed that.
func forcesPlainI(major, minor, micro uint32) bool {
	return major == 1 && (minor < 24 || minor == 24 && micro < 4)
}

func (p *gstPipeline) SetBitrate(kbps int) {
	p.use(func() { gstUtilSetObjectArg(p.enc, "bitrate", fmt.Sprint(kbps)) })
}

// Stop ends the pipeline and frees its GStreamer objects. Later calls on it do
// nothing, and Pull returns io.EOF.
func (p *gstPipeline) Stop() {
	p.once.Do(func() {
		if p.watch != nil {
			p.watch.lockForStop()
		}
		p.stopped.Store(true)
		if p.watch != nil {
			p.watch.reconnect.Unlock() // the bus goroutine may be waiting for it
		}
		// The bus goroutine has to be gone before NULL, which empties the bus
		// and with it the message that wakes it.
		bus := gstElementGetBus(p.pipe)
		gstBusPost(bus, gstMessageNewEOS(0))
		gstObjectUnref(bus)
		<-p.busDone
		gstElementSetState(p.pipe, gstStateNull)
		p.release()
	})
}

// xdg-desktop-portal-hyprland renegotiates a window share on every step of a
// resize and can stop sending frames after the last one. pipewiresrc then
// repeats its last frame, still of the old size, as keepalive. sourceWatch
// drops those repeats once the caps have changed, and when no new frame
// follows a format change within staleAfter it reconnects pipewiresrc. The
// portal sees its stream pause and resume, and on resuming it requests frames
// from the compositor afresh. After maxReconnects reconnects without a new
// frame a bound watch (window sources) considers the source gone
// and closes lost.
type sourceWatch struct {
	id, src, pad uintptr
	started      time.Time  // frames are stamped with the time since then
	reconnect    sync.Mutex // held while pipewiresrc changes state

	mu        sync.Mutex
	caps      uintptr // ref to the caps of the newest buffer
	capsGen   int     // counts caps changes
	frameGen  int     // capsGen when the newest new frame came
	mem       uintptr // memory of the newest new frame, which keepalive repeats share
	waitSince time.Time
	attempts  int  // stale reports since the last new frame
	bounded   bool // give up after maxReconnects, see exhausted

	renegotiating bool                       // no new frame yet since renegotiate, see mayBeClosing
	renegotiated  time.Time                  // when renegotiate last ran
	reopen        func() (fd int, err error) // opens a new connection to PipeWire, may be nil

	lost     chan struct{}
	lostOnce sync.Once

	limit *rateLimit // nil passes every frame

	linear       linearCheck
	refused      atomic.Bool // a buffer was dropped because it would stay black
	inMemory     bool        // the source was told to send shared memory
	awaitsMemory atomic.Bool // no picture has come since
}

const (
	staleAfter    = time.Second
	maxReconnects = 5
	resizePause   = 250 * time.Millisecond
)

var (
	sources     sync.Map // id -> *sourceWatch
	sourceIDs   atomic.Uintptr
	sourceProbe = sync.OnceValue(func() uintptr {
		return purego.NewCallback(func(pad, info, id uintptr) uintptr {
			w, ok := sources.Load(id)
			if !ok || w.(*sourceWatch).buffer(gstProbeInfoGetBuffer(info)) {
				return 1 // GST_PAD_PROBE_OK
			}
			return 0 // GST_PAD_PROBE_DROP
		})
	})
	// A failing source sends EOS, after which the encoder takes no more frames.
	// The error on the bus decides whether the pipeline ends.
	eosProbe = sync.OnceValue(func() uintptr {
		return purego.NewCallback(func(pad, info, _ uintptr) uintptr {
			if (*gstEvent)(gstProbeInfoGetEvent(info)).kind == gstEventEOS {
				return 0 // GST_PAD_PROBE_DROP
			}
			return 1 // GST_PAD_PROBE_OK
		})
	})
)

func watchSource(src uintptr, bounded bool) *sourceWatch {
	w := &sourceWatch{bounded: bounded, id: sourceIDs.Add(1), src: src, started: time.Now(), lost: make(chan struct{}), pad: gstElementGetStaticPad(src, "src")}
	sources.Store(w.id, w)
	gstPadAddProbe(w.pad, 1<<4 /* GST_PAD_PROBE_TYPE_BUFFER */, sourceProbe(), w.id, 0)
	gstPadAddProbe(w.pad, 1<<6 /* GST_PAD_PROBE_TYPE_EVENT_DOWNSTREAM */, eosProbe(), 0, 0)
	return w
}

// buffer runs on the streaming thread for each buffer pipewiresrc pushes, stamps
// it and reports whether to pass it on.
func (w *sourceWatch) buffer(buf unsafe.Pointer) bool {
	now := time.Now()
	// The buffer can be shared. Writing is safe only while vapostproc, glupload
	// or videoconvertscale copies it before any element that keeps buffers.
	b := (*gstBuffer)(buf)
	b.pts = uint64(now.Sub(w.started))
	b.dts = b.pts
	caps, mem := gstPadGetCurrentCaps(w.pad), gstBufferPeekMemory(buf, 0)
	pass, release := w.observe(caps, mem, now)
	if release != caps && w.linear.upload != 0 {
		w.linear.tiled = isTiled(caps)
	}
	if release != 0 {
		if release != caps {
			// vapostproc sizes its surfaces for frames in shared memory by the last
			// allocation query, and pipewiresrc sends none when the format changes.
			// The other ways into an encoder take the extra query too.
			q := gstQueryNewAllocation(caps, true)
			gstPadPeerQuery(w.pad, q)
			gstMiniObjectUnref(q)
		}
		gstMiniObjectUnref(release)
	}
	if w.linear.staysBlack(mem) {
		w.refused.Store(true)
		return false
	}
	w.awaitsMemory.Store(false)
	return pass && w.due()
}

// observe decides whether a buffer with these caps (a ref the watch takes
// over) and first memory passes. mem is an identity token, never dereferenced:
// pipewiresrc keeps its last frame for the keepalive, so no new frame can have
// the same address until a reconnect. release is a caps ref for the caller to
// drop, or 0.
func (w *sourceWatch) observe(caps, mem uintptr, now time.Time) (pass bool, release uintptr) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if caps != w.caps {
		release = w.caps
		w.caps = caps
		w.capsGen++
		if w.capsGen > 1 && w.waitSince.IsZero() {
			w.waitSince = now
		}
	} else {
		release = caps
	}
	if mem != w.mem {
		w.mem, w.frameGen, w.waitSince, w.attempts = mem, w.capsGen, time.Time{}, 0
		w.renegotiating = false
		return true, release
	}
	return w.frameGen == w.capsGen, release
}

// stale reports whether a format change has waited staleAfter for a new frame,
// and restarts the wait so it fires once per staleAfter.
func (w *sourceWatch) stale(now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.waitSince.IsZero() || now.Sub(w.waitSince) < staleAfter {
		return false
	}
	w.waitSince = now
	w.attempts++
	return true
}

// exhausted reports whether the last stale call was past the reconnect budget.
// A watch that isn't bound never is.
func (w *sourceWatch) exhausted() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bounded && w.attempts > maxReconnects
}

// mayBeClosing reports whether a window has sent no frame since it was resized
// on a PipeWire that needs a reconnect for that. Such a reconnect also fails
// when the window has closed, so it is repeated until the watch is exhausted.
func (w *sourceWatch) mayBeClosing() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bounded && w.renegotiating
}

// renegotiate restarts pipewiresrc after a format change it failed on. A
// resize is a series of them, so restarts are at least resizePause apart.
func (w *sourceWatch) renegotiate(p *gstPipeline) {
	time.Sleep(time.Until(w.renegotiated.Add(resizePause)))
	w.reconnect.Lock()
	defer w.reconnect.Unlock()
	if p.stopped.Load() {
		return
	}
	debugf("the format of the screen cast changed, reconnecting to it")
	w.stopSource()
	w.refused.Store(false)
	// After an error PipeWire 1.4 leaves unread messages on the connection, and
	// the next client on it may never get an answer.
	if w.reopen != nil {
		if fd, err := w.reopen(); err != nil {
			log.Printf("opening a new connection to the screen cast: %v", err)
		} else {
			gstUtilSetObjectArg(w.src, "fd", fmt.Sprint(fd))
		}
	}
	busErrors(p.pipe) // what the failed source left behind
	w.mu.Lock()
	w.mem, w.waitSince, w.attempts, w.renegotiating = 0, time.Now(), 0, true
	w.mu.Unlock()
	// The whole pipeline, because a failure before the first frame came through
	// leaves the sink paused.
	gstElementSetState(p.pipe, gstStatePlaying)
	w.renegotiated = time.Now()
}

// reconnectSource restarts pipewiresrc unless the pipeline was stopped. It
// checks under the lock Stop takes, so no state change follows Stop.
func (w *sourceWatch) reconnectSource(stopped *atomic.Bool) bool {
	w.reconnect.Lock()
	defer w.reconnect.Unlock()
	if stopped.Load() {
		return false
	}
	log.Printf("no new video frame since a format change, reconnecting to the screen cast")
	w.stopSource()
	// This freed the frame that the keepalive repeats. The next frame often gets
	// its address, and a window that stands still sends only that one.
	w.mu.Lock()
	w.mem = 0
	w.mu.Unlock()
	if w.linear.upload != 0 {
		gstElementSyncState(w.linear.upload)
	}
	gstElementSyncState(w.src)
	return true
}

// lockForStop takes the lock a reconnect holds. pipewiresrc waits up to 30 s for
// the other side to start, so reconnects that take long are cut short.
func (w *sourceWatch) lockForStop() {
	const patience = 250 * time.Millisecond
	for began := time.Now(); !w.reconnect.TryLock(); time.Sleep(10 * time.Millisecond) {
		if time.Since(began) > patience {
			gstPadSendEvent(w.pad, gstEventNewFlushStart())
		}
	}
}

func (w *sourceWatch) close() {
	sources.Delete(w.id)
	gstObjectUnref(w.pad)
	gstObjectUnref(w.src)
	if w.linear.upload != 0 {
		gstObjectUnref(w.linear.upload)
	}
	w.mu.Lock()
	if w.caps != 0 {
		gstMiniObjectUnref(w.caps)
		w.caps = 0
	}
	w.mu.Unlock()
}

// gstBuffer is the start of GstBuffer on 64-bit platforms. GStreamer has only
// macros, no functions, to set the timestamps.
type gstBuffer struct {
	miniObject [64]byte
	pool       uintptr
	pts, dts   uint64 // ns
}

// gstEvent is the start of GstEvent on 64-bit platforms.
type gstEvent struct {
	miniObject [64]byte
	kind       uint32
}

const gstEventEOS = 110<<8 | 1<<1 | 1<<2 | 1<<3 // downstream, serialized, sticky

type gError struct {
	domain  uint32
	code    int32
	message *byte
}

func gerrorMessage(gerr *gError) string {
	if gerr == nil || gerr.message == nil {
		return "unknown error"
	}
	return goString(gerr.message)
}

// goString copies a NUL-terminated C string.
func goString(s *byte) string {
	if s == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(s), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(s, n))
}

// The registry isn't thread-safe while it rescans, so rescanRegistry holds
// registryMu for writing and stays away while anything uses GStreamer.
var (
	registryMu sync.RWMutex
	gstUsers   atomic.Int32
)

// useGst is held while a pipeline or a discoverer lives.
func useGst() (release func()) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	gstUsers.Add(1)
	return func() { gstUsers.Add(-1) }
}

var rescan = rescanRegistry // tests replace it

// A plugin that crashed while GStreamer probed it is listed under its file name.
var (
	vaPlugins = []string{"va", "libgstva.so"}
	nvPlugins = []string{"nvcodec", "libgstnvcodec.so"}
)

var rescanMu sync.Mutex

// rescanRegistry picks up plugins and drivers installed since GStreamer
// started. It skips plugins it already knows, so a va plugin without an encoder
// is removed first. One with an encoder stays, because a driver crash during a
// new probe would blacklist it in the registry all GStreamer apps share. A
// loaded one stays too: its types can't be registered a second time. The same
// goes for nvcodec, which also stays while VA-API has an encoder and on a
// GStreamer too old for NVENC.
func rescanRegistry() {
	// With updates turned off, a removed plugin would not come back.
	if os.Getenv("GST_REGISTRY_UPDATE") == "no" || os.Getenv("GST_REGISTRY_DISABLE") == "yes" || loadGst() != nil {
		return
	}
	rescanMu.Lock()
	defer rescanMu.Unlock()
	var stale []string
	if !vaEncoder() { // takes registryMu itself, like nvEncoders
		stale = vaPlugins
		if _, minor, _ := gstRelease(); minor >= nvencMinor && len(nvEncoders()) == 0 {
			stale = slices.Concat(vaPlugins, nvPlugins)
		}
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if gstUsers.Load() > 0 {
		return
	}
	registry := gstRegistryGet()
	for _, name := range stale {
		plugin := gstRegistryFindPlugin(registry, name)
		if plugin == 0 {
			continue
		}
		if !gstPluginIsLoaded(plugin) {
			gstRegistryRemovePlugin(registry, plugin)
		}
		gstObjectUnref(plugin)
	}
	letOpen()
	gstUpdateRegistry()
	keepClosed()
}

func hasPlugin(name string) bool {
	if loadGst() != nil {
		return false
	}
	registryMu.RLock()
	defer registryMu.RUnlock()
	p := gstRegistryFindPlugin(gstRegistryGet(), name)
	if p == 0 {
		return false
	}
	gstObjectUnref(p)
	return true
}

// hasElement reports whether a GStreamer element is installed.
func hasElement(name string) bool {
	if loadGst() != nil {
		return false
	}
	registryMu.RLock()
	defer registryMu.RUnlock()
	f := gstElementFactoryFind(name)
	if f == 0 {
		return false
	}
	gstObjectUnref(f)
	return true
}

// pipewireVersion is the version of the installed PipeWire, taken from its
// GStreamer plugin, "" when unknown.
var pipewireVersion = func() string {
	if loadGst() != nil {
		return ""
	}
	registryMu.RLock()
	defer registryMu.RUnlock()
	f := gstElementFactoryFind("pipewiresrc")
	if f == 0 {
		return ""
	}
	defer gstObjectUnref(f)
	plugin := gstFeatureGetPlugin(f)
	if plugin == 0 {
		return ""
	}
	defer gstObjectUnref(plugin)
	return goString(gstPluginGetVersion(plugin))
}

// sinkTemplateCaps describes what an element's sink pad can take, "" when the
// element is missing.
func sinkTemplateCaps(element string) string {
	if loadGst() != nil {
		return ""
	}
	defer useGst()()
	el := gstElementFactoryMake(element, 0)
	if el == 0 {
		return ""
	}
	defer gstObjectUnref(el)
	pad := gstElementGetStaticPad(el, "sink")
	if pad == 0 {
		return ""
	}
	defer gstObjectUnref(pad)
	caps := gstPadGetTemplateCaps(pad)
	defer gstMiniObjectUnref(caps)
	s := gstCapsToString(caps)
	defer gstFree(unsafe.Pointer(s))
	return goString(s)
}

// isWindowOrRegion reports whether the portal source type is a window or a
// region, which are letterboxed into the full box instead of being fitted to
// the screen's aspect ratio.
func isWindowOrRegion(sourceType uint32) bool {
	return sourceType != 0 && sourceType != sourceMonitor
}

// reconnectsBounded reports whether a source of this type gives up after
// maxReconnects. Only a window can go away for good. A monitor can sit still
// after a mode change and deliver nothing new, and a region is a crop of a
// monitor with nothing that can close, so both keep reconnecting.
func reconnectsBounded(sourceType uint32) bool {
	return sourceType == sourceWindow
}
