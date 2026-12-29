package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary stands in for doubletake when it is run under that name.
func init() {
	if filepath.Base(os.Args[0]) == "doubletake" {
		fakeDoubletake(os.Getenv("DOUBLETAKE_TEST_DIR"))
		os.Exit(0)
	}
}

// fakeDoubletake streams at once and writes down what it does. It
// disconnects only once there is a file called let-go.
func fakeDoubletake(dir string) {
	events, _ := os.OpenFile(filepath.Join(dir, "events"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	sock := os.Args[slices.Index(os.Args, "-socket")+1]
	ln, err := net.Listen("unix", sock)
	if err != nil {
		fmt.Fprintln(events, err)
		return
	}
	fmt.Fprintln(events, "start")
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	go func() {
		<-term
		os.Remove(sock) // like the real one, also when it belongs to another
		fmt.Fprintln(events, "exit")
		os.Exit(0)
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			line, _ := bufio.NewReader(c).ReadString('\n')
			if strings.Contains(line, `"disconnect"`) {
				fmt.Fprintln(events, "disconnect")
				for _, err := os.Stat(filepath.Join(dir, "let-go")); err != nil; _, err = os.Stat(filepath.Join(dir, "let-go")) {
					time.Sleep(5 * time.Millisecond)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "device-gone")); err == nil {
				fmt.Fprintln(c, `{"ok":true}`)
				return
			}
			fmt.Fprintln(c, `{"ok":true,"streams":[{"device_ip":"127.0.0.1","state":"streaming"}]}`)
		}()
	}
}

// useFakeDoubletake returns the folder that controls it, and what it did.
func useFakeDoubletake(t *testing.T) (dir string, did func() []string) {
	isolate(t)
	bin, dir := t.TempDir(), t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"doubletake", "gst-launch-1.0", "gst-inspect-1.0", "pactl"} { // the last three only have to be there
		if err := os.Symlink(self, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("DOUBLETAKE_TEST_DIR", dir)
	return dir, func() []string {
		b, _ := os.ReadFile(filepath.Join(dir, "events"))
		return strings.Fields(string(b))
	}
}

func touch(t *testing.T, name string) {
	t.Helper()
	if err := os.WriteFile(name, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// It isn't refused, and the error of the first one doesn't reach clients as
// one of the second.
func TestAnAirPlayCastWhileALostOneCleansUp(t *testing.T) {
	dir, did := useFakeDoubletake(t)
	h, c, events := castClient(t, device{ID: "tv", Host: "127.0.0.1", AirplayPort: 7000, Protocols: []string{"airplay"}})
	start := command{Cmd: "start", Device: "tv", castOptions: castOptions{Audio: "local"}}
	casting := func() bool { s := h.current(); return s != nil && s.status()["phase"] == "casting" }
	h.handle(start, c)
	eventually(t, "the first cast", casting)
	first := h.current()
	touch(t, filepath.Join(dir, "device-gone"))
	eventually(t, "its cleanup", func() bool { return len(did()) == 2 })
	h.handle(start, c)
	os.Remove(filepath.Join(dir, "device-gone"))
	touch(t, filepath.Join(dir, "let-go"))
	eventually(t, "the second cast", func() bool { return h.current() != first && casting() })
	if codes := events.errors(); len(codes) > 0 {
		t.Errorf("errors %v", codes)
	}
}

func TestAnAirPlayCastRightAfterAStopWaitsForTheLastOne(t *testing.T) {
	dir, did := useFakeDoubletake(t)
	h, c, events := castClient(t, device{ID: "tv", Host: "127.0.0.1", AirplayPort: 7000, Protocols: []string{"airplay"}})
	start := command{Cmd: "start", Device: "tv", castOptions: castOptions{Audio: "local"}}
	casting := func() bool { s := h.current(); return s != nil && s.status()["phase"] == "casting" }
	h.handle(start, c)
	eventually(t, "the first cast", casting)
	for range 2 {
		h.handle(command{Cmd: "stop"}, c)
		h.handle(start, c)
	}
	eventually(t, "the first cast disconnects", func() bool { return len(did()) >= 2 })
	if early(func() bool { return len(did()) > 2 }) {
		t.Error("the second cast began before the first one had ended")
	}
	touch(t, filepath.Join(dir, "let-go"))
	eventually(t, "the second cast", casting)
	h.shutdown()
	if got, want := did(), []string{"start", "disconnect", "exit", "start", "disconnect", "exit"}; !slices.Equal(got, want) {
		t.Errorf("doubletake did %v, want %v", got, want)
	}
	if codes := events.errors(); len(codes) > 0 {
		t.Errorf("errors %v", codes)
	}
}

func TestMergeDevices(t *testing.T) {
	got := mergeDevices(map[string]Device{
		"chromecast:abc": {ID: "chromecast:abc", Name: "Living Room", Protocol: "chromecast", Addr: "192.168.2.63", Port: 8009},
		"airplay:aa:bb":  {ID: "airplay:aa:bb", Name: "[LG] webOS TV", Protocol: "airplay", Addr: "192.168.2.63", Port: 7000},
		"airplay:cc:dd":  {ID: "airplay:cc:dd", Name: "Apple TV", Protocol: "airplay", Addr: "192.168.2.70", Port: 7000},
	})
	byID := map[string]device{}
	for _, d := range got {
		byID[d.ID] = d
	}
	tv, apple := byID["chromecast:abc"], byID["airplay:cc:dd"]
	if len(got) != 2 || tv.Name != "Living Room" || !tv.has("airplay") || tv.AirplayPort != 7000 || tv.Port != 8009 {
		t.Errorf("both protocols: %+v", got)
	}
	if apple.Protocol != "airplay" || apple.has("chromecast") {
		t.Errorf("AirPlay only: %+v", apple)
	}
}

func TestTVsWithoutCast(t *testing.T) {
	found := map[string]Device{
		"chromecast:abc":     {Protocol: "chromecast", Addr: "192.168.2.63"},
		"androidtv:Living":   {Name: "Living Room", Protocol: "androidtv", Addr: "192.168.2.63"},
		"androidtv:Smart TV": {Name: "Smart TV Pro", Protocol: "androidtv", Addr: "192.168.2.70"},
	}
	if got := tvsWithoutCast(found); len(got) != 1 || got[0] != "Smart TV Pro" {
		t.Errorf("tvsWithoutCast: %v", got)
	}
	if got := mergeDevices(found); len(got) != 1 || got[0].has("androidtv") {
		t.Errorf("a TV without Cast must not be a device: %+v", got)
	}
}

// Set AIRPLAY_TEST_PORT to a running doubletake-test-receiver
// (-auth pin -code 4321) to check the session end to end.
func TestAirplayReceiver(t *testing.T) {
	port := os.Getenv("AIRPLAY_TEST_PORT")
	if port == "" || doubletakePath() == "" {
		t.Skip("set AIRPLAY_TEST_PORT and put doubletake on PATH")
	}
	doubletakeTestArgs = []string{"-test"}
	var events []string
	out := writerFunc(func(p []byte) { events = append(events, strings.TrimSpace(string(p))) })
	h := newHelper()
	h.clients[newClient(out, nil)] = true
	var ap int
	json.Unmarshal([]byte(port), &ap)
	a := newAirplaySession(h, device{ID: "airplay:test", Name: "Test", Protocols: []string{"airplay"}, Host: "127.0.0.1", AirplayPort: ap},
		castOptions{Audio: "local"})
	h.sess = a
	go func() {
		for range 30 {
			time.Sleep(time.Second)
			st := a.status()
			if st["phase"] == "pairing" {
				a.pair("4321")
			}
			if st["phase"] == "casting" {
				time.Sleep(2 * time.Second)
				break
			}
		}
		a.Stop()
	}()
	code, err := a.run()
	phases := []string{}
	for _, e := range events {
		if i := strings.Index(e, `"phase":"`); i >= 0 {
			p := e[i+9:]
			p = p[:strings.Index(p, `"`)]
			if len(phases) == 0 || phases[len(phases)-1] != p {
				phases = append(phases, p)
			}
		}
	}
	t.Logf("phases %v, ended %q %v", phases, code, err)
	if !strings.Contains(strings.Join(phases, " "), "pairing starting casting") {
		t.Errorf("expected pairing then casting, got %v", phases)
	}
}

type writerFunc func([]byte)

func (f writerFunc) Write(p []byte) (int, error) { f(p); return len(p), nil }
