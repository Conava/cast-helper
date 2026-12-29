package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestIsSessionClosed(t *testing.T) {
	const path = dbus.ObjectPath("/org/freedesktop/portal/desktop/session/1_2/cast_ses_1")
	closed := func(p dbus.ObjectPath, name string) *dbus.Signal {
		return &dbus.Signal{Path: p, Name: name, Body: []any{map[string]dbus.Variant{}}}
	}
	tests := []struct {
		name string
		sig  *dbus.Signal
		want bool
	}{
		{"closed signal of our session", closed(path, "org.freedesktop.portal.Session.Closed"), true},
		{"closed signal of another session", closed(path+"x", "org.freedesktop.portal.Session.Closed"), false},
		{"other signal of our session", closed(path, "org.freedesktop.portal.Session.Other"), false},
		{"nil signal from a closed connection", nil, false},
	}
	for _, tt := range tests {
		if got := isSessionClosed(tt.sig, path); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestCloseOnSignal(t *testing.T) {
	const path = dbus.ObjectPath("/org/freedesktop/portal/desktop/session/1_2/cast_ses_1")
	p := &portalSession{session: path, closed: make(chan struct{})}
	ch := make(chan *dbus.Signal, 4)
	done := make(chan struct{})
	go func() { p.closeOnSignal(ch); close(done) }()

	ch <- &dbus.Signal{Path: path + "x", Name: sessionClosedSignal}
	ch <- &dbus.Signal{Path: path, Name: "org.freedesktop.portal.Session.Other"}
	select {
	case <-p.closed:
		t.Fatal("closed for a signal that is not ours")
	case <-time.After(100 * time.Millisecond):
	}
	ch <- &dbus.Signal{Path: path, Name: sessionClosedSignal}
	select {
	case <-p.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the Closed signal of the session did not close the channel")
	}
	<-done

	// A connection that closes first ends the loop without closing p.closed.
	q := &portalSession{session: path, closed: make(chan struct{})}
	ch2 := make(chan *dbus.Signal)
	close(ch2)
	q.closeOnSignal(ch2)
	select {
	case <-q.closed:
		t.Fatal("closed without a Closed signal")
	default:
	}
}

// fakePortal hands out a file as each new connection to PipeWire, on a message
// bus of its own. Without one left it never answers.
type fakePortal struct {
	remotes chan dbus.UnixFD
	asked   chan dbus.ObjectPath // the session of each OpenPipeWireRemote
	address string               // of the bus
	conn    *dbus.Conn
	token   atomic.Value // for restoring the share, none when unset
}

// respond answers a request that asks the user, who agrees at once.
func (f *fakePortal) respond(sender dbus.Sender, options, results map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	name := strings.ReplaceAll(strings.TrimPrefix(string(sender), ":"), ".", "_")
	request := dbus.ObjectPath(portalPath + "/request/" + name + "/" + options["handle_token"].Value().(string))
	f.conn.Emit(request, reqIface+".Response", uint32(0), results)
	return request, nil
}

func (f *fakePortal) CreateSession(sender dbus.Sender, options map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	return f.respond(sender, options, map[string]dbus.Variant{"session_handle": dbus.MakeVariant(portalPath + "/session/1_2/cast_ses_2")})
}

func (f *fakePortal) SelectSources(sender dbus.Sender, _ dbus.ObjectPath, options map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	return f.respond(sender, options, map[string]dbus.Variant{})
}

// Start shares a monitor.
func (f *fakePortal) Start(sender dbus.Sender, _ dbus.ObjectPath, _ string, options map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	type stream struct {
		Node  uint32
		Props map[string]dbus.Variant
	}
	results := map[string]dbus.Variant{"streams": dbus.MakeVariant(
		[]stream{{7, map[string]dbus.Variant{"source_type": dbus.MakeVariant(uint32(sourceMonitor))}}})}
	if token := f.token.Load(); token != nil {
		results["restore_token"] = dbus.MakeVariant(token)
	}
	return f.respond(sender, options, results)
}

func (f *fakePortal) OpenPipeWireRemote(session dbus.ObjectPath, _ map[string]dbus.Variant) (dbus.UnixFD, *dbus.Error) {
	f.asked <- session
	return <-f.remotes, nil
}

// startFakePortal returns the portal and a session on it that already has a
// connection to PipeWire.
func startFakePortal(t *testing.T, remotes ...*os.File) (*fakePortal, *portalSession) {
	t.Helper()
	dir, err := os.MkdirTemp("", "bus") // a socket path has to stay under 108 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	config := filepath.Join(dir, "bus.conf")
	os.WriteFile(config, []byte(`<busconfig><listen>unix:path=`+dir+`/s</listen><auth>EXTERNAL</auth><policy context="default">
		<allow send_destination="*"/><allow eavesdrop="false"/><allow own="*"/></policy></busconfig>`), 0o600)
	bus := exec.Command("dbus-daemon", "--nofork", "--print-address", "--config-file="+config)
	out, err := bus.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := bus.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { bus.Process.Kill(); bus.Wait() })
	if _, err := bufio.NewReader(out).ReadString('\n'); err != nil { // printed once it listens
		t.Fatal(err)
	}
	connect := func() *dbus.Conn {
		conn, err := dbus.Connect("unix:path=" + dir + "/s")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	f := &fakePortal{remotes: make(chan dbus.UnixFD, len(remotes)), asked: make(chan dbus.ObjectPath, 30), address: "unix:path=" + dir + "/s"}
	for _, r := range remotes {
		f.remotes <- dbus.UnixFD(r.Fd())
	}
	server := connect()
	f.conn = server
	server.Export(f, portalPath, scIface)
	if _, err := server.RequestName(portalBus, dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	p := &portalSession{conn: connect(), session: portalPath + "/session/1_2/cast_ses_1", node: 7, closed: make(chan struct{})}
	if err := p.openRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	return f, p
}
