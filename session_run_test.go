package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// mirrorTV is a Cast receiver on localhost that accepts one H.264 stream.
type mirrorTV struct {
	port int
	cast chan *castConn // the connection of each cast that got its answer

	refuses atomic.Bool   // to start the app
	closed  chan struct{} // each connection that ends
}

func startMirrorTV(t *testing.T) *mirrorTV {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{cert}, PrivateKey: key}}})
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close(); udp.Close() })
	tv := &mirrorTV{port: ln.Addr().(*net.TCPAddr).Port, cast: make(chan *castConn, 10), closed: make(chan struct{}, 100)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go tv.serve(conn, udp.LocalAddr().(*net.UDPAddr).Port)
		}
	}()
	return tv
}

func (tv *mirrorTV) serve(conn net.Conn, udpPort int) {
	defer func() { conn.Close(); tv.closed <- struct{}{} }()
	c := &castConn{conn: conn}
	r := bufio.NewReader(conn)
	for {
		var size uint32
		if binary.Read(r, binary.BigEndian, &size) != nil {
			return
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		m, _ := parseCastMessage(body)
		switch typeOf(m.payload) {
		case "LAUNCH":
			if tv.refuses.Load() {
				c.send(senderID, nsReceiver, map[string]any{"type": "LAUNCH_ERROR"})
				continue
			}
			c.send(senderID, nsReceiver, map[string]any{"type": "RECEIVER_STATUS", "status": map[string]any{
				"applications": []any{map[string]any{"appId": mirroringAppID, "transportId": "t", "sessionId": "s"}}}})
		case "GET_CAPABILITIES":
			c.send(senderID, nsWebrtc, map[string]any{"type": "CAPABILITIES_RESPONSE"})
		case "OFFER":
			tv.cast <- c
			c.send(senderID, nsWebrtc, map[string]any{"type": "ANSWER", "result": "ok",
				"answer": map[string]any{"udpPort": udpPort, "sendIndexes": []int{1}}})
		}
	}
}

// castEvents is a helper with two TVs on tv, and the events it sends.
func castEvents(t *testing.T, tv *mirrorTV) (*helper, chan map[string]any) {
	set(t, &vaEncoder, func() bool { return true }) // the packages for encoding are there
	if err := need("mirroring"); err != nil {
		t.Skip(err)
	}
	h, events := newHelper(), make(chan map[string]any, 1000)
	var tvs []device
	for _, id := range []string{"tv", "tv2"} {
		tvs = append(tvs, device{ID: id, Name: id, Host: "127.0.0.1", Port: tv.port})
	}
	h.setFound(t.Context(), "mdns", tvs, nil)
	h.clients[newClient(writerFunc(func(p []byte) {
		var e map[string]any
		json.Unmarshal(p, &e)
		events <- e
	}), nil)] = true
	return h, events
}

// awaitState returns the error codes sent until the state of the cast fits.
func awaitState(t *testing.T, events chan map[string]any, fits func(cast map[string]any) bool) (codes []string) {
	t.Helper()
	guard := time.After(20 * time.Second)
	for {
		select {
		case e := <-events:
			cast, _ := e["session"].(map[string]any)
			switch {
			case e["event"] == "error":
				code := e["code"].(string)
				if e["pipewire"] != nil {
					code += " on an old PipeWire"
				}
				codes = append(codes, code)
			case e["event"] == "state" && fits(cast):
				return codes
			}
		case <-guard:
			t.Fatalf("the cast never got there, errors: %v", codes)
		}
	}
}

func castOver(cast map[string]any) bool { return cast == nil }
func casting(cast map[string]any) bool  { return cast["phase"] == "casting" }

func TestSwitchDeviceWhileEncodersAreTested(t *testing.T) {
	h, events := castEvents(t, &mirrorTV{})
	fakeEncoders(t, "", "nvh264enc", "nvh265enc", "x264enc")
	testing, giveUp := make(chan struct{}, 10), make(chan struct{})
	set(t, &testEncode, func(ctx context.Context, _ string, _ time.Duration) error {
		testing <- struct{}{}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-giveUp:
			return errors.New("no picture")
		}
	})
	t.Cleanup(func() { close(giveUp) })

	h.start("tv", &client{w: io.Discard}, func(d device) activeSession { return newSession(h, d, castOptions{}) })
	<-testing
	h.move("tv2", nil)
	codes := awaitState(t, events, func(cast map[string]any) bool { return cast["device"] == "tv2" })
	<-testing
	h.handle(command{Cmd: "stop"}, nil)
	codes = append(codes, awaitState(t, events, castOver)...)
	if len(codes) > 0 || len(testing) > 0 {
		t.Errorf("errors %v and %d more tests after stopping", codes, len(testing))
	}
	if tested, err := lastTest("nvh265enc"); tested {
		t.Errorf("the stopped test left a result: %v", err)
	}
}

func TestHowACastEnds(t *testing.T) {
	needElements(t, "videotestsrc", "x264enc", "h264parse")
	const (
		source    = "videotestsrc name=src is-live=true ! video/x-raw,format=NV12,width=320,height=180,framerate=30/1 ! "
		encoded   = source + "x264enc name=enc tune=zerolatency aud=true ! h264parse config-interval=-1 ! video/x-h264,stream-format=byte-stream,alignment=au ! appsink name=out sync=false"
		noPicture = source + "valve drop=true ! identity name=enc ! appsink name=out sync=false"
	)
	va, nv := []string{"vapostproc", "vah264enc"}, []string{"nvh264enc"}
	closeApp := func(c *castConn, _ *gstPipeline) {
		c.send(senderID, nsReceiver, map[string]any{"type": "RECEIVER_STATUS", "status": map[string]any{}})
	}
	disconnect := func(c *castConn, _ *gstPipeline) { c.conn.Close() }
	encoderFails := func(_ *castConn, p *gstPipeline) { p.failed <- "encoder failed" }
	streamEnds := func(_ *castConn, p *gstPipeline) { p.Stop() }

	set(t, &pipewireVersion, func() string { return "1.0.5" })
	tv := startMirrorTV(t)
	h, events := castEvents(t, tv)
	var remotes []*os.File
	for range 20 {
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		remotes = append(remotes, f)
	}
	portal, _ := startFakePortal(t, remotes...)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", portal.address)
	t.Setenv("CAST_CAPTURE", "")

	for _, c := range []struct {
		name     string
		encoders []string
		pipeline string
		starting func(*castConn, *gstPipeline) // happens during each start
		running  func(*castConn, *gstPipeline) // happens once the TV gets a picture
		code     string
		forgets  bool // the results of the encoder tests
		starts   int  // NVENC tries its second way after a failed first one
	}{
		{"VA-API, the app closes", va, encoded, nil, closeApp, "receiverStopped", false, 1},
		{"VA-API, the app closes during the start", va, encoded, closeApp, nil, "receiverStopped", false, 1},
		{"VA-API, the encoder fails", va, encoded, nil, encoderFails, "pipelineFailed on an old PipeWire", false, 1},
		{"NVENC, the app closes", nv, encoded, nil, closeApp, "receiverStopped", false, 1},
		{"NVENC, the app closes during the start", nv, noPicture, closeApp, nil, "receiverStopped", false, 1},
		{"NVENC, the TV disconnects during the start", nv, noPicture, disconnect, nil, "deviceLost", false, 1},
		{"NVENC, the encoder fails", nv, encoded, nil, encoderFails, "pipelineFailed on an old PipeWire", true, 1},
		{"NVENC, the stream ends", nv, encoded, nil, streamEnds, "pipelineFailed on an old PipeWire", true, 1},
		{"NVENC, the source fails during the start", nv, noPicture, encoderFails, nil, "pipelineFailed on an old PipeWire", true, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeEncoders(t, "", c.encoders...)
			encoderTests["another"] = nil
			var conn *castConn
			var pipeline *gstPipeline
			starts := 0
			set(t, &startScreenCast, func(string, bool, func() (int, error)) (*gstPipeline, error) {
				p, err := startScreenPipeline(c.pipeline, false)
				if starts++; starts == 1 {
					conn, pipeline = <-tv.cast, p
				}
				if c.starting != nil {
					c.starting(conn, p)
				}
				return p, err
			})
			h.start("tv", &client{w: io.Discard}, func(d device) activeSession {
				return newSession(h, d, castOptions{Audio: "local", Codec: "h264", Width: 320, Height: 180})
			})
			var codes []string
			if c.running != nil {
				codes = awaitState(t, events, func(cast map[string]any) bool { return casting(cast) || castOver(cast) })
				c.running(conn, pipeline)
			}
			codes = append(codes, awaitState(t, events, castOver)...)
			if want := []string{c.code}; !slices.Equal(codes, want) || starts != c.starts {
				t.Errorf("errors %v after %d starts, want %v after %d", codes, starts, want, c.starts)
			}
			if kept, _ := lastTest("another"); kept == c.forgets {
				t.Errorf("test results kept: %v", kept)
			}
		})
	}
	if n := gstUsers.Load(); n != 0 {
		t.Errorf("%d pipelines still running", n)
	}
}

func TestAMirrorRightAfterAStopWaitsForTheLastOne(t *testing.T) {
	h, events := castEvents(t, &mirrorTV{})
	fakeEncoders(t, "", "nvh264enc")
	// A test that ignores the stop holds up the end of its cast.
	testing := make(chan chan struct{}, 10)
	set(t, &testEncode, func(context.Context, string, time.Duration) error {
		finish := make(chan struct{})
		testing <- finish
		<-finish
		return errors.New("no picture")
	})
	start := command{Cmd: "start", Device: "tv", castOptions: castOptions{Codec: "h264"}}
	h.handle(start, &client{w: io.Discard})
	first := <-testing
	for range 2 {
		h.handle(command{Cmd: "stop"}, nil)
		h.handle(start, &client{w: io.Discard})
	}
	if early(func() bool { return len(testing) > 0 }) {
		t.Error("the second cast began while the first one was still stopping")
	}
	close(first)
	eventually(t, "the second cast", func() bool { return len(testing) > 0 })
	h.handle(command{Cmd: "stop"}, nil)
	close(<-testing)
	for len(events) > 0 {
		if e := <-events; e["event"] == "error" {
			t.Errorf("%v", e)
		}
	}
	h.shutdown()
}

// refusedCast is one that the TV refuses.
func refusedCast(t *testing.T, opts castOptions, portalToken string) (*mirrorTV, *session, func() string) {
	tv := startMirrorTV(t)
	tv.refuses.Store(true)
	s, run := mirrorOn(t, tv.port, opts, portalToken)
	return tv, s, run
}

// mirrorOn is a mirroring cast to a TV, up to the end of its cleanup.
func mirrorOn(t *testing.T, port int, opts castOptions, portalToken string) (*session, func() string) {
	h, _ := castEvents(t, &mirrorTV{port: port})
	fakeEncoders(t, "", "nvh264enc")
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { null.Close() })
	portal, _ := startFakePortal(t, null, null)
	if portalToken != "" {
		portal.token.Store(portalToken)
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", portal.address)
	opts.Audio, opts.Codec = "local", "h264"
	s := newSession(h, device{ID: "tv", Host: "127.0.0.1", Port: port}, opts)
	return s, func() string { code, _ := s.run(); return code }
}

// The next start waits for the cleanup of a cast that is over, so it has to
// see that from its beginning.
func TestAMirrorIsOverBeforeItCleansUp(t *testing.T) {
	tv, s, run := refusedCast(t, castOptions{}, "")
	cancel := s.cancel
	s.cancel = func() {
		if early(func() bool { return len(tv.closed) > 0 }) {
			t.Error("the connection was closed first")
		}
		cancel()
	}
	if code := run(); code != "launchRefused" || !ending(s) || toldToStop(s) {
		t.Errorf("%q, ending: %v, told to stop: %v", code, ending(s), toldToStop(s))
	}
}

// Every token works once, and belongs to what the user picked that time.
func TestAMovedMirrorRestoresItsOwnShare(t *testing.T) {
	for _, token := range []string{"new", ""} {
		t.Run("the portal gives "+strconv.Quote(token), func(t *testing.T) {
			_, s, run := refusedCast(t, castOptions{RestoreToken: "used"}, token)
			moved := func() string { return s.again()(device{ID: "tv2"}).(*session).opts.RestoreToken }
			if got := moved(); got != "used" {
				t.Errorf("moved with %q before the portal answered", got)
			}
			run()
			if got := moved(); got != token {
				t.Errorf("moved with %q", got)
			}
		})
	}
}

func TestAMirrorStoppedWhileTheAppStarts(t *testing.T) {
	tv := newFakeTV(t)
	tv.mu.Lock()
	tv.delay = 300 * time.Millisecond
	tv.mu.Unlock()
	s, run := mirrorOn(t, tv.port, castOptions{}, "")
	ended := make(chan string, 1)
	go func() { ended <- run() }()
	eventually(t, "the launch", func() bool { l, _ := tv.log(); return len(l) == 1 })
	s.Stop()
	if code := <-ended; code != "" {
		t.Errorf("ended with %q", code)
	}
	eventually(t, "the app is closed", func() bool { tv.mu.Lock(); defer tv.mu.Unlock(); return slices.Equal(tv.stops, []string{"s1"}) })
}
