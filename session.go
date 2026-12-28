package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const mirroringAppID = "0F5096E8"

type castOptions struct {
	Audio        string `json:"audio"` // "tv" (the cast device only, the default), "both", or "local" (this computer only)
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	FPS          int    `json:"fps"`
	Kbps         int    `json:"kbps"`  // 0: pick from resolution and frame rate
	Codec        string `json:"codec"` // "auto", "h264" or "hevc"
	Delay        int    `json:"delay"` // target playout delay in ms
	RestoreToken string `json:"restoreToken"`
	Protocol     string `json:"protocol"`     // "airplay" to mirror over AirPlay where a device has both
	AirplayPorts string `json:"airplayPorts"` // doubletake's UDP port range, e.g. "47840-47849"
}

// autoKbps: 12 Mbit/s held up at 1080p30; scale by pixels, and half again for 60 fps.
func autoKbps(w, h, fps int) int {
	k := 12000 * w * h / (1920 * 1080)
	if fps > 30 {
		k = k * 3 / 2
	}
	return k
}

// fitSize returns the largest even size with the aspect ratio of srcW x srcH
// that fits in boxW x boxH. An unknown source (0) keeps the box.
func fitSize(boxW, boxH, srcW, srcH int) (w, h int) {
	if srcW <= 0 || srcH <= 0 {
		return boxW, boxH
	}
	if boxW*srcH <= boxH*srcW {
		w, h = boxW, boxW*srcH/srcW
	} else {
		w, h = boxH*srcW/srcH, boxH
	}
	return max(2, w&^1), max(2, h&^1)
}

// fitToScreen shrinks the encode size to a monitor's aspect ratio, so the
// picture needs no borders: where the encoder surface is padded, AMD's Mesa
// leaves it zeroed, and zeroed NV12 shows as green. A window keeps the whole
// box instead: it changes shape while it is cast, and a size fitted to its
// first shape would shrink the picture for every later one. A region is
// letterboxed the same way. s.opts stays the client's request, because a
// device switch builds the next session from it. It runs on the run goroutine
// before anything reads encW, encH or kbps.
func (s *session) fitToScreen(srcW, srcH int, sourceType uint32) {
	if srcW <= 0 || srcH <= 0 || isWindowOrRegion(sourceType) {
		return
	}
	s.resize(fitSize(s.encW, s.encH, srcW, srcH))
	s.fitted = true
}

// limitForCPU shrinks the box to what the CPU encodes.
func (s *session) limitForCPU() {
	if s.encW > cpuMaxWidth || s.encH > cpuMaxHeight {
		s.resize(fitSize(cpuMaxWidth, cpuMaxHeight, s.encW, s.encH))
	}
}

func (s *session) resize(w, h int) {
	s.encW, s.encH = w, h
	if s.opts.Kbps == 0 {
		s.kbps = autoKbps(w, h, s.opts.FPS)
	}
}

func (o *castOptions) defaults() {
	if o.Audio != "both" && o.Audio != "local" {
		o.Audio = "tv"
	}
	if o.Width == 0 || o.Height == 0 {
		o.Width, o.Height = 1920, 1080
	}
	if o.FPS == 0 {
		o.FPS = 30
	}
	if o.Kbps == 0 {
		o.Kbps = autoKbps(o.Width, o.Height, o.FPS)
	}
	if o.Delay == 0 {
		o.Delay = 200
	}
	if o.Codec == "" {
		o.Codec = "auto"
	}
}

// session is one cast to one Chromecast: portal, Cast control channel, the
// two pipelines and the Cast Streaming senders.
type session struct {
	h    *helper
	dev  device
	opts castOptions

	// What is actually encoded: opts.Width x Height shrunk to the screen's
	// aspect ratio, on the CPU to 1080p at most, and opts.Kbps or, when the
	// client left it at 0, a rate that follows the size.
	encW, encH, kbps int
	fitted           bool // encW x encH match the screen's aspect ratio

	encoders map[string]videoEncoder // by codec, for each one offered to the TV

	ctx    context.Context
	cancel context.CancelFunc
	told   atomic.Bool // to stop
	done   chan struct{}

	mu        sync.Mutex
	phase     string
	since     time.Time
	volume    float64
	canVolume bool
	cast      *castConn
	transport string
	requestID int
}

func newSession(h *helper, d device, opts castOptions) *session {
	requested := opts.Kbps
	opts.defaults()
	s := &session{h: h, dev: d, opts: opts, encW: opts.Width, encH: opts.Height, kbps: opts.Kbps,
		done: make(chan struct{}), phase: "starting", since: time.Now()}
	s.opts.Kbps = requested // 0 stays auto for the session a device switch creates
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s
}

func (s *session) deviceID() string { return s.dev.ID }

func (s *session) status() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{"kind": "mirror", "device": s.dev.ID, "name": s.dev.Name, "phase": s.phase,
		"since": s.since.Unix(), "volume": s.volume, "canVolume": s.canVolume}
}

func (s *session) setPhase(p string) {
	s.mu.Lock()
	s.phase = p
	if p == "casting" {
		s.since = time.Now()
	}
	s.mu.Unlock()
	s.h.emitState()
}

// Stop ends the cast; run tells the TV and cleans up.
func (s *session) Stop() { s.told.Store(true); s.cancel() }

func (s *session) Wait(d time.Duration) {
	select {
	case <-s.done:
	case <-time.After(d):
	}
}

func (s *session) SetVolume(level float64) {
	s.mu.Lock()
	c, can := s.cast, s.canVolume
	s.requestID++
	id := s.requestID
	s.mu.Unlock()
	if c == nil || !can {
		return
	}
	c.send(platformID, nsReceiver, map[string]any{"type": "SET_VOLUME", "volume": map[string]any{"level": level}, "requestId": 1000 + id})
}

type cleanups []func()

func (c *cleanups) add(f func()) { *c = append(*c, f) }
func (c cleanups) run() {
	for i := len(c) - 1; i >= 0; i-- {
		c[i]()
	}
}

// run casts until stopped or until something breaks, and returns an error
// code for the plugin ("" when the user stopped it or the shared source went away).
func (s *session) run() (code string, err error) {
	defer close(s.done)
	var undo cleanups
	defer func() { undo.run() }()
	defer s.cancel() // also when the device ends the session, and before the cleanup
	stopped := func(c string, e error) (string, error) {
		if s.ctx.Err() != nil {
			return "", nil
		}
		return c, e
	}

	if err := need("mirroring"); err != nil {
		return stopped("missingDependency", err)
	}
	if s.opts.Audio == "tv" {
		// Without pw-metadata the cast sink can't become the default output,
		// so sound would go nowhere: send it from both instead, and say why.
		if err := need("tvOnlySound"); err != nil {
			var m *missingError
			errors.As(err, &m)
			s.h.emit(map[string]any{"event": "warning", "code": "soundOnBoth", "feature": m.feature, "missing": m.missing})
			s.mu.Lock() // a move reads the options
			s.opts.Audio = "both"
			s.mu.Unlock()
		}
	}
	codecs, err := s.videoCodecs(s.ctx)
	if err != nil {
		return stopped("encoderMissing", err)
	}

	// The portal picker comes first, so the TV prompt doesn't time out behind it.
	portal, token, err := requestScreencast(s.ctx, s.opts.RestoreToken)
	if err != nil {
		return stopped("portalDenied", err)
	}
	undo.add(portal.Close)
	s.fitToScreen(portal.width, portal.height, portal.sourceType)
	if token != "" && token != s.opts.RestoreToken {
		s.h.emit(map[string]any{"event": "restoreToken", "token": token})
	}
	// Each token works once. A move restores this share, or asks the user
	// again when the portal gave no token for it.
	s.mu.Lock()
	s.opts.RestoreToken = token
	s.mu.Unlock()

	cast, err := dialCast(net.JoinHostPort(s.dev.Host, strconv.Itoa(s.dev.Port)))
	if err != nil {
		return stopped("deviceLost", err)
	}
	undo.add(cast.Close)
	s.mu.Lock()
	s.cast = cast
	s.mu.Unlock()
	if s.ctx.Err() != nil {
		return "", nil
	}

	transport, sessionID, code, err := s.launch(cast)
	undo.add(func() {
		if sessionID == "" {
			return
		}
		cast.send(platformID, nsReceiver, map[string]any{"type": "STOP", "sessionId": sessionID, "requestId": 3})
		time.Sleep(200 * time.Millisecond)
	})
	if err != nil {
		return stopped(code, err)
	}

	audio, video, conn, err := s.negotiate(cast, transport, codecs)
	if err != nil {
		return stopped("launchRefused", err)
	}
	undo.add(func() { conn.Close() })

	streams := map[uint32]*stream{video.ssrc: video}
	if audio != nil {
		streams[audio.ssrc] = audio
	}
	go readRTCP(conn, streams)
	tick := time.NewTicker(50 * time.Millisecond)
	undo.add(tick.Stop)
	go func() {
		for i := 0; ; i++ {
			select {
			case now := <-tick.C:
				for _, st := range streams {
					st.tick(now, i%10 == 0)
				}
				if i%200 == 0 {
					for _, st := range streams {
						debugf("%s", st.stats())
					}
				}
			case <-s.ctx.Done():
				return
			}
		}
	}()

	var windowClosed <-chan struct{}
	debugf("portal stream: %dx%d, source type %d", portal.width, portal.height, portal.sourceType)
	if portal.sourceType == sourceWindow {
		var stopWatch func()
		windowClosed, stopWatch = watchHyprlandWindow(portal.width, portal.height)
		undo.add(stopWatch)
	}

	receiverEnded, reason := s.watchReceiver(cast, sessionID)
	closedByReceiver := func() (string, error) {
		return stopped(*reason, errors.New("the receiver ended the session"))
	}
	starting, started := untilClosed(s.ctx, portal.closed, windowClosed, receiverEnded)
	vpipe, code, err := s.startScreen(starting, portal, video.codec)
	cancelled := starting.Err() != nil
	started()
	if err != nil && cancelled {
		select {
		case <-receiverEnded:
			return closedByReceiver()
		default:
			return "", nil // the share ended
		}
	}
	if err != nil {
		return stopped(code, err)
	}
	undo.add(vpipe.Stop)
	video.keyframe = vpipe.KeyFrame
	video.bitrate = s.bitrateFor(video.codec, vpipe)
	videoEnded := make(chan error, 1)
	go func() {
		first := true
		err := readAccessUnits(vpipe, nalCodec{hevc: video.codec == "hevc"}, func(au []byte, key bool) {
			if first {
				if !key {
					return
				}
				first = false
				s.setPhase("casting")
			}
			if key && video.codec == "h264" {
				au = fixColour(au)
			}
			video.enqueue(au, key, video.rtpNow(time.Now()))
		})
		videoEnded <- err
	}()

	var apipe *gstPipeline
	audioFailed := make(chan string)
	if audio != nil {
		apipe, err = startSound(s.opts.Audio)
		if err != nil {
			return stopped("pipelineFailed", err)
		}
		undo.add(apipe.Stop)
		if s.opts.Audio == "tv" {
			undo.add(holdDefault())
		}
		audioFailed = apipe.failed
		go sendSound(apipe.Pull, audio.rtpNow, func(packet []byte, rtp uint32) { audio.enqueue(packet, true, rtp) })
	}

	stopMpris := startMirrorMpris(s.dev.Name, s.Stop)
	undo.add(stopMpris)

	// The driver can break after its test passed, by a suspend for example, so
	// the next cast has to test it again.
	videoFailed := func(err error) (string, error) {
		if s.encoders[video.codec].kind != kindVAAPI && s.ctx.Err() == nil {
			forgetTests()
		}
		return stopped("pipelineFailed", err)
	}
	select {
	case <-s.ctx.Done():
		return "", nil
	case <-receiverEnded:
		return closedByReceiver()
	case <-portal.closed:
		debugf("the portal closed the screen cast session")
		return "", nil
	case <-windowClosed:
		return "", nil
	case <-video.stuck:
		return stopped("deviceLost", errors.New("the receiver stopped acknowledging video"))
	case <-vpipe.Lost():
		return "", nil
	case msg := <-vpipe.failed:
		return videoFailed(videoError(errors.New(msg), pipewireVersion()))
	case msg := <-audioFailed:
		return stopped("pipelineFailed", errors.New(msg))
	case err := <-videoEnded:
		return videoFailed(videoError(fmt.Errorf("video ended: %v", err), pipewireVersion()))
	}
}

// videoCodecs lists the codecs to offer, in Chrome's order of preference,
// limited to those this machine can encode. Where VA-API encodes one of them,
// it is the only one used. Other encoders have to pass a test first, because the
// codec is fixed once the TV has picked one. The CPU encodes only when no GPU
// does.
func (s *session) videoCodecs(ctx context.Context) ([]string, error) {
	want := []string{"hevc", "h264"}
	if s.opts.Codec != "auto" {
		want = []string{s.opts.Codec}
	}
	picked, gpu, vaapi := pickForAll(want)
	if !gpu {
		rescan() // finds a driver installed since GStreamer started
		picked, _, vaapi = pickForAll(want)
	}
	var have, failed []string
	s.encoders = map[string]videoEncoder{}
	for _, onCPU := range []bool{false, true} {
		for _, c := range want {
			for _, e := range picked[c] {
				if (e.kind == kindCPU) != onCPU || vaapi && e.kind != kindVAAPI {
					continue
				}
				if e.kind != kindVAAPI {
					if err := encoderWorks(ctx, e); err != nil {
						if ctx.Err() != nil {
							return nil, ctx.Err()
						}
						failed = append(failed, err.Error())
						continue
					}
				}
				s.encoders[c] = e
				have = append(have, c)
				break
			}
		}
		if len(have) > 0 {
			if onCPU {
				s.limitForCPU()
			}
			return have, nil
		}
	}
	reason := "no working encoder for " + strings.Join(want, " or ")
	if len(failed) > 0 {
		reason += ": " + strings.Join(failed, "; ")
	}
	return nil, errors.New(reason)
}

// pickForAll lists the encoders for each codec, and whether any of them runs on
// a GPU and on VA-API.
func pickForAll(codecs []string) (picked map[string][]videoEncoder, gpu, vaapi bool) {
	picked = map[string][]videoEncoder{}
	for _, c := range codecs {
		picked[c] = pickEncoders(c)
		for _, e := range picked[c] {
			gpu = gpu || e.kind != kindCPU
			vaapi = vaapi || e.kind == kindVAAPI
		}
	}
	return picked, gpu, vaapi
}

// vaElements names the VA-API postproc and encoder for codec, both on the
// first GPU that can encode it. GStreamer gives the first VA device plain
// names (vapostproc, vah264enc) and the others their render node's
// (varenderD129postproc), so a laptop whose second GPU encodes needs the
// latter. Drivers that only offer the low-power entrypoint, such as Intel's
// iHD on many chips, register vah264lpenc, which takes the same properties.
func vaElements(codec string) (postproc, enc string, ok bool) {
	nodes, _ := filepath.Glob("/dev/dri/renderD*")
	return pickVAElements(codec, nodes, hasElement)
}

func pickVAElements(codec string, nodes []string, has func(string) bool) (postproc, enc string, ok bool) {
	c := "h264"
	if codec == "hevc" {
		c = "h265"
	}
	prefixes := []string{"va"}
	for _, n := range nodes {
		prefixes = append(prefixes, "va"+filepath.Base(n))
	}
	for _, p := range prefixes {
		if !has(p + "postproc") {
			continue
		}
		for _, e := range []string{p + c + "enc", p + c + "lpenc"} {
			if has(e) {
				return p + "postproc", e, true
			}
		}
	}
	return "vapostproc", "va" + c + "enc", false
}

// launch starts the mirroring receiver app.
func (s *session) launch(cast *castConn) (transport, sessionID, code string, err error) {
	transport, sessionID, st, code, err := launchApp(s.ctx, cast, mirroringAppID, func() { s.setPhase("authorizing") })
	if err != nil {
		return "", sessionID, code, err
	}
	s.updateVolume(st)
	s.setPhase("starting")
	return transport, sessionID, "", nil
}

// launchApp starts a receiver app and connects to it, waiting while the TV
// asks the viewer to allow the cast. With an error, a session id means that the
// app started after all and has to be closed.
func launchApp(ctx context.Context, cast *castConn, appID string, onPending func()) (transport, sessionID string, st receiverStatus, code string, err error) {
	cast.send(platformID, nsConnection, map[string]string{"type": "CONNECT"})
	cast.send(platformID, nsReceiver, map[string]any{"type": "LAUNCH", "appId": appID, "requestId": 1})
	pending := false
	raw, err := cast.await(ctx, nsReceiver, 90*time.Second, func(p []byte) bool {
		if !pending && strings.Contains(string(p), "USER_PENDING_AUTHORIZATION") {
			pending = true
			onPending()
		}
		t := typeOf(p)
		return t == "LAUNCH_ERROR" || (t == "RECEIVER_STATUS" && strings.Contains(string(p), appID) &&
			strings.Contains(string(p), "transportId"))
	})
	if err != nil {
		if strings.Contains(err.Error(), "timed out") {
			return "", "", st, "authorizationTimeout", err
		}
		// The TV may still start it after a stop.
		if ctx.Err() != nil {
			started := func(p []byte) bool { return appSession(p, appID) != "" }
			if raw, late := cast.await(context.Background(), nsReceiver, 2*time.Second, started); late == nil {
				sessionID = appSession(raw, appID)
			}
			return "", sessionID, st, "", err
		}
		return "", "", st, "deviceLost", err
	}
	if typeOf(raw) == "LAUNCH_ERROR" {
		return "", "", st, "launchRefused", fmt.Errorf("%s", raw)
	}
	st = parseReceiverStatus(raw)
	for _, a := range st.Status.Applications {
		if a.AppID == appID {
			cast.send(a.TransportID, nsConnection, map[string]string{"type": "CONNECT"})
			return a.TransportID, a.SessionID, st, "", nil
		}
	}
	return "", "", st, "launchRefused", fmt.Errorf("app %s missing from status: %s", appID, raw)
}

type receiverStatus struct {
	Status struct {
		Applications []struct {
			AppID       string `json:"appId"`
			TransportID string `json:"transportId"`
			SessionID   string `json:"sessionId"`
		}
		Volume *struct {
			Level       float64 `json:"level"`
			ControlType string  `json:"controlType"`
		}
	}
}

func parseReceiverStatus(raw []byte) receiverStatus {
	var st receiverStatus
	json.Unmarshal(raw, &st)
	return st
}

func (s *session) updateVolume(st receiverStatus) {
	v := st.Status.Volume
	if v == nil {
		return
	}
	s.mu.Lock()
	changed := s.volume != v.Level || s.canVolume != (v.ControlType != "fixed")
	s.volume, s.canVolume = v.Level, v.ControlType != "fixed"
	s.mu.Unlock()
	if changed {
		s.h.emitState()
	}
}

// watchReceiver follows the control channel after setup: volume changes, and
// the TV closing our app or the connection. reason is the error code for that
// and may be read once ended is closed.
func (s *session) watchReceiver(cast *castConn, sessionID string) (ended <-chan struct{}, reason *string) {
	done := make(chan struct{})
	reason = new(string)
	*reason = "deviceLost"
	go func() {
		defer close(done)
		for m := range cast.msgs {
			switch {
			case m.ns == nsReceiver && typeOf(m.payload) == "RECEIVER_STATUS":
				st := parseReceiverStatus(m.payload)
				s.updateVolume(st)
				running := false
				for _, a := range st.Status.Applications {
					running = running || a.SessionID == sessionID
				}
				if !running {
					*reason = "receiverStopped"
					return
				}
			case m.ns == nsConnection && typeOf(m.payload) == "CLOSE":
				*reason = "receiverStopped"
				return
			}
		}
	}()
	return done, reason
}

type keys struct{ key, iv [16]byte }

func newKeys() (k keys) {
	rand.Read(k.key[:])
	rand.Read(k.iv[:])
	return
}

// negotiate asks for the receiver's capabilities, then offers Opus audio and
// one video stream per codec. The receiver's ANSWER picks the streams.
func (s *session) negotiate(cast *castConn, transport string, codecs []string) (audio, video *stream, conn *net.UDPConn, err error) {
	const audioPT, videoPT = 96, 101
	o := s.opts
	cast.send(transport, nsWebrtc, map[string]any{"type": "GET_CAPABILITIES", "seqNum": 1})
	if caps, err := cast.await(s.ctx, nsWebrtc, 5*time.Second, func(p []byte) bool { return typeOf(p) == "CAPABILITIES_RESPONSE" }); err == nil {
		debugf("receiver capabilities: %s", caps)
	}

	type offered struct {
		index int
		codec string
		ssrc  uint32
		keys  keys
	}
	audioOffer := offered{index: 0, codec: "opus", ssrc: randSSRC(), keys: newKeys()}
	var streams []any
	if o.Audio != "local" { // "local" keeps the sound here and sends picture only
		streams = append(streams, map[string]any{
			"index": 0, "type": "audio_source", "codecName": "opus", "channels": 2,
			"rtpProfile": "cast", "rtpPayloadType": audioPT, "ssrc": audioOffer.ssrc,
			"targetDelay": o.Delay, "aesKey": hex.EncodeToString(audioOffer.keys.key[:]),
			"aesIvMask": hex.EncodeToString(audioOffer.keys.iv[:]), "receiverRtcpEventLog": false,
			"timeBase": "1/48000", "codecParameter": "", "bitRate": 128000,
		})
	}
	var videoOffers []offered
	for i, c := range codecs {
		v := offered{index: 1 + i, codec: c, ssrc: randSSRC(), keys: newKeys()}
		videoOffers = append(videoOffers, v)
		streams = append(streams, s.videoOffer(c, v.index, videoPT, v.ssrc, v.keys))
	}
	if err := cast.send(transport, nsWebrtc, map[string]any{
		"type": "OFFER", "seqNum": 2,
		"offer": map[string]any{"castMode": "mirroring", "supportedStreams": streams},
	}); err != nil {
		return nil, nil, nil, err
	}
	raw, err := cast.await(s.ctx, nsWebrtc, 10*time.Second, func(p []byte) bool { return typeOf(p) == "ANSWER" })
	if err != nil {
		return nil, nil, nil, err
	}
	var answer struct {
		Result string
		Answer struct {
			UDPPort     int   `json:"udpPort"`
			SendIndexes []int `json:"sendIndexes"`
		}
	}
	if err := json.Unmarshal(raw, &answer); err != nil || answer.Result != "ok" {
		return nil, nil, nil, fmt.Errorf("receiver rejected the offer: %s", raw)
	}

	conn, err = net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP(s.dev.Host), Port: answer.Answer.UDPPort})
	if err != nil {
		return nil, nil, nil, err
	}
	start := time.Now()
	for _, idx := range answer.Answer.SendIndexes {
		if idx == 0 {
			audio = newStream("audio", conn, audioOffer.ssrc, audioPT, 48000, audioOffer.keys.key, audioOffer.keys.iv, start, false)
			continue
		}
		for _, v := range videoOffers {
			if v.index == idx && video == nil {
				video = newStream("video", conn, v.ssrc, videoPT, 90000, v.keys.key, v.keys.iv, start, true)
				video.codec = v.codec
			}
		}
	}
	if video == nil {
		conn.Close()
		return nil, nil, nil, fmt.Errorf("receiver accepted no video stream: %s", raw)
	}
	log.Printf("receiver chose %s, audio: %v", video.codec, audio != nil)
	return audio, video, conn, nil
}

// videoOffer describes one offered video stream at the encode size.
func (s *session) videoOffer(codec string, index, payloadType int, ssrc uint32, k keys) map[string]any {
	return map[string]any{
		"index": index, "type": "video_source", "codecName": codec, "channels": 1,
		"rtpProfile": "cast", "rtpPayloadType": payloadType, "ssrc": ssrc,
		"targetDelay": s.opts.Delay, "aesKey": hex.EncodeToString(k.key[:]),
		"aesIvMask": hex.EncodeToString(k.iv[:]), "receiverRtcpEventLog": false,
		"timeBase": "1/90000", "codecParameter": codecParameter(codec, s.encW, s.encH, s.opts.FPS),
		"maxFrameRate": fmt.Sprint(s.opts.FPS), "maxBitRate": s.kbps * 1000, "protection": "",
		"profile": "", "level": "", "errorRecoveryMode": "",
		"resolutions": []any{map[string]int{"width": s.encW, "height": s.encH}},
	}
}

// startScreenCast starts a screen pipeline, see startPipeline. Tests replace it.
var startScreenCast = func(desc string, bounded bool, reopen func() (int, error)) (*gstPipeline, error) {
	return startPipeline(desc, true, bounded, reopen)
}

// untilClosed is ctx, cancelled as soon as the portal session, the window or
// the receiver's app is gone. The watch ends with the returned function.
func untilClosed(ctx context.Context, portal, window, receiver <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer cancel()
		select {
		case <-portal:
		case <-window:
		case <-receiver:
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// startScreen starts encoding the shared screen with the encoder videoCodecs
// chose. VA-API has no second way to the encoder, see startVideo for the one
// thing it retries. code is the error code that goes with err.
func (s *session) startScreen(ctx context.Context, portal *portalSession, codec string) (p *gstPipeline, code string, err error) {
	e, bounded := s.encoders[codec], reconnectsBounded(portal.sourceType)
	major, minor, micro := gstRelease()
	log.Printf("encoder: %s (%s), GStreamer %d.%d.%d", e.element, e.kind, major, minor, micro)
	if e.kind == kindVAAPI {
		return s.startVideo(ctx, portal, codec)
	}
	start := func(way captureWay) (*gstPipeline, error) {
		p, err := startScreenCast(screenPipeline(e, way, portal.fd.Fd(), portal.node,
			screenFormat{s.encW, s.encH, s.opts.FPS, s.kbps}), bounded, s.reopenRemote(portal))
		if err == nil {
			p.watch.limitRate(s.opts.FPS)
		}
		return p, err
	}
	reconnect := func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return portal.openRemote(ctx)
	}
	p, err = startWays(ctx, captureWays(), firstPictureLimit, start, reconnect)
	if err != nil {
		if ctx.Err() == nil {
			forgetTests()
			err = videoError(err, pipewireVersion())
		}
		return nil, "pipelineFailed", err
	}
	return p, "", nil
}

// bitrateFor adapts the bitrate of p, which encodes codec, to the receiver.
func (s *session) bitrateFor(codec string, p *gstPipeline) *bitrateControl {
	scale := s.encoders[codec].bitrateScale
	return newBitrate(s.kbps, max(1000, s.kbps/4), func(kbps int) { p.SetBitrate(kbps * scale) })
}

// reopenRemote gives a running pipeline a new connection to PipeWire, see
// sourceWatch.renegotiate. It outlives the start, so it takes the cast's context.
func (s *session) reopenRemote(portal *portalSession) func() (int, error) {
	return func() (int, error) {
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		defer cancel()
		if err := portal.openRemote(ctx); err != nil {
			return 0, err
		}
		return int(portal.fd.Fd()), nil
	}
}

// startVideo starts the screen pipeline. Intel's iHD driver leaves BGRx out of
// the surface formats it lists, so vapostproc refuses BGRx DMA-BUFs, and niri
// up to 26.04 shares a monitor as nothing else. When the format negotiation
// fails on such a driver, a second pipeline passes the frames on as BGRA, which
// has the same layout. code is the error code that goes with err.
func (s *session) startVideo(ctx context.Context, portal *portalSession, codec string) (p *gstPipeline, code string, err error) {
	desc, bounded := s.videoPipeline(portal, codec), reconnectsBounded(portal.sourceType)
	start := func(desc string) (*gstPipeline, error) { return startScreenCast(desc, bounded, s.reopenRemote(portal)) }
	if p, err = start(desc); err == nil {
		return p, "", nil
	}
	if ctx.Err() != nil {
		return nil, "pipelineFailed", err
	}
	postproc, _, _ := vaElements(codec)
	modifier, unlisted := unlistedBGRx(sinkTemplateCaps(postproc))
	if unlisted && !hasElement("capssetter") {
		rescan() // it may have been installed since
	}
	return retryRelabelled(err, desc, modifier, unlisted, hasElement("capssetter"), start)
}

// formatRefused is PipeWire's error when two sides of a link share no format.
const formatRefused = "no more input formats"

// retryRelabelled follows up the failed start of desc. unlisted and modifier
// come from unlistedBGRx, capssetter says whether that element is installed.
func retryRelabelled(first error, desc, modifier string, unlisted, capssetter bool,
	start func(string) (*gstPipeline, error)) (*gstPipeline, string, error) {
	if !unlisted || !strings.Contains(first.Error(), formatRefused) {
		return nil, "pipelineFailed", first
	}
	if !capssetter {
		log.Print(first)
		return nil, "missingDependency", &missingError{feature: "mirroring", missing: []string{"gst-plugins-good"}}
	}
	log.Printf("%v, retrying with BGRx frames passed on as BGRA", first)
	p, err := start(relabelBGRx(desc, modifier))
	if err != nil {
		return nil, "pipelineFailed", fmt.Errorf("%w, then with BGRx passed on as BGRA: %w", first, err)
	}
	return p, "", nil
}

// targetUsage is the encoder's balance of speed and quality, 1 (best) to 7 (fastest).
const targetUsage = 4

// captureCaps is what the normal pipeline takes from pipewiresrc.
const captureCaps = "video/x-raw(ANY),pixel-aspect-ratio=1/1"

var (
	drmBGR   = regexp.MustCompile(`\b(AR24|XR24)\b(:0x[0-9a-f]+)?`)
	bgrxWord = regexp.MustCompile(`\bBGRx\b`)
)

// unlistedBGRx reports whether vapostproc's sink caps take DMA-BUFs in BGRA but
// not in BGRx, and returns the modifier suffix of BGRA ("" is linear).
func unlistedBGRx(caps string) (modifier string, ok bool) {
	for _, m := range drmBGR.FindAllStringSubmatch(caps, -1) {
		if m[1] == "XR24" {
			return "", false
		}
		modifier, ok = m[2], true
	}
	return modifier, ok
}

// lacksVABGRx reports whether vapostproc's caps list formats for VAMemory and
// BGRx is not one of them.
func lacksVABGRx(caps string) bool {
	lacks := false
	for _, structure := range strings.Split(caps, ";") {
		if strings.HasPrefix(strings.TrimSpace(structure), "video/x-raw(memory:VAMemory)") {
			if bgrxWord.MatchString(structure) {
				return false
			}
			lacks = true
		}
	}
	return lacks
}

// relabelBGRx makes a screen pipeline take BGRx DMA-BUFs with this modifier and
// hand them on as BGRA.
func relabelBGRx(desc, modifier string) string {
	return strings.Replace(desc, captureCaps, "video/x-raw(memory:DMABuf),format=DMA_DRM,drm-format=XR24"+modifier+
		",pixel-aspect-ratio=1/1 ! capssetter caps=video/x-raw,drm-format=AR24"+modifier, 1)
}

func (s *session) videoPipeline(portal *portalSession, codec string) string {
	o := s.opts
	postproc, enc, _ := vaElements(codec)
	parse, caps := "h264parse", "video/x-h264"
	if codec == "hevc" {
		parse, caps = "h265parse", "video/x-h265"
	}
	raw := fmt.Sprintf("video/x-raw(memory:VAMemory),format=NV12,width=%d,height=%d,pixel-aspect-ratio=1/1", s.encW, s.encH)
	// The portal's buffer pool is small: always copy into a fresh VA surface so
	// the encoder's reference frames never pin a portal buffer.
	scale := fmt.Sprintf("%s disable-passthrough=true add-borders=false ! %s", postproc, raw)
	// A window changes its aspect when it is resized, and without the portal's
	// size the aspect is unknown, so both are letterboxed into the encode size.
	// The borders are drawn on an RGB surface, where the zeroes AMD's Mesa
	// leaves there are black rather than green.
	if !s.fitted {
		scale = letterbox(postproc, s.encW, s.encH) + " ! " + raw
	}
	// async=false: while the sink waits for its first frame, restarting the
	// source could block for good.
	return fmt.Sprintf("pipewiresrc name=src fd=%d path=%d do-timestamp=true keepalive-time=%d ! "+
		"%s ! %s ! videorate skip-to-first=true ! %s,framerate=%d/1 ! "+
		"queue max-size-buffers=1 max-size-bytes=0 max-size-time=0 leaky=downstream ! "+
		"%s name=enc aud=true b-frames=0 key-int-max=%d rate-control=cbr bitrate=%d target-usage=%d ! %s,profile=main ! "+
		"%s config-interval=-1 ! %s,stream-format=byte-stream,alignment=au ! appsink name=out sync=false async=false max-buffers=4",
		portal.fd.Fd(), portal.node, 1+999/o.FPS, captureCaps, scale, raw, o.FPS, enc, 2*o.FPS, s.kbps, targetUsage, caps, parse, caps)
}

// letterbox scales into w x h at the input's aspect ratio, bordered on an RGB
// surface. The caller converts to the encoder's format.
func letterbox(postproc string, w, h int) string {
	rgb := "BGRx"
	if lacksVABGRx(sinkTemplateCaps(postproc)) {
		rgb = "BGRA" // Intel, see startVideo
	}
	return fmt.Sprintf("%s disable-passthrough=true add-borders=true ! "+
		"video/x-raw(memory:VAMemory),format=%s,width=%d,height=%d,pixel-aspect-ratio=1/1 ! %s", postproc, rgb, w, h, postproc)
}

// codecParameter describes a stream the way Chrome's mirroring does: Main
// profile, at the level the resolution and frame rate need.
func codecParameter(codec string, width, height, fps int) string {
	big, fast := width*height > 1920*1080, fps > 30
	switch codec {
	case "hevc":
		level := 120 // 4.0: 1080p30
		switch {
		case big && fast:
			level = 153 // 5.1: 4K60
		case big:
			level = 150 // 5.0: 4K30
		case fast:
			level = 123 // 4.1: 1080p60
		}
		return fmt.Sprintf("hev1.1.6.L%d.B0", level)
	case "h264":
		level := 0x28 // 4.0
		switch {
		case big && fast:
			level = 0x34 // 5.2
		case big:
			level = 0x33 // 5.1
		case fast:
			level = 0x2a // 4.2
		}
		return fmt.Sprintf("avc1.4D40%02X", level)
	}
	return ""
}

func typeOf(p []byte) string {
	var m struct{ Type string }
	json.Unmarshal(p, &m)
	return m.Type
}

func randSSRC() uint32 {
	var b [4]byte
	rand.Read(b[:])
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

// oldPipeWireError is a video failure on a PipeWire that is not fully
// supported, see olderThanFullSupport.
type oldPipeWireError struct {
	err     error
	version string
}

func (e *oldPipeWireError) Error() string {
	return fmt.Sprintf("%v (PipeWire %s can cause this, 1.6 or newer is fully supported)", e.err, e.version)
}

func (e *oldPipeWireError) Unwrap() error { return e.err }

// videoError is what a failed screen pipeline reports with this PipeWire.
func videoError(err error, version string) error {
	if olderThanFullSupport(version) {
		return &oldPipeWireError{err, version}
	}
	return err
}

// olderThanFullSupport reports whether this is a PipeWire before 1.6, where
// resizing a shared window can end the cast. An unreadable version is not.
func olderThanFullSupport(version string) bool {
	var major, minor int
	if _, err := fmt.Sscanf(version, "%d.%d", &major, &minor); err != nil {
		return false
	}
	return major < 1 || major == 1 && minor < 6
}
