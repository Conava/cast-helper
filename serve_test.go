package main

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// The test binary runs main when asked, so attach can start serve from it.
func TestMain(m *testing.M) {
	// No test may reach the desktop it runs on: a portal dialog would open, or a
	// player show up. One that needs a bus starts its own.
	os.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent")
	os.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path=/nonexistent")
	if mode := os.Getenv("CAST_HELPER_TEST_MAIN"); mode != "" {
		if len(os.Args) < 2 || os.Args[1] != "serve" { // attach starts serve
			os.Args = []string{os.Args[0], mode}
		}
		main()
		os.Exit(0)
	}
	if os.Getenv("CAST_TEST_REGISTRY") == "" {
		restartWithOwnRegistry()
	}
	code := m.Run()
	if os.Getenv("CAST_TEST_REGISTRY") == strconv.Itoa(os.Getpid()) { // not a child of a test
		os.RemoveAll(filepath.Dir(os.Getenv("GST_REGISTRY")))
	}
	os.Exit(code)
}

// restartWithOwnRegistry keeps the tests away from GStreamer's registry file,
// which all apps of the user share. GStreamer reads the variable when it starts,
// so the process starts over with it. A copy saves scanning every plugin.
func restartWithOwnRegistry() {
	dir, err := os.MkdirTemp("", "cast-test-registry-")
	if err != nil {
		panic(err)
	}
	file := filepath.Join(dir, "registry.bin")
	if cache, err := os.UserCacheDir(); err == nil {
		arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
		if b, err := os.ReadFile(filepath.Join(cache, "gstreamer-1.0", "registry."+arch+".bin")); err == nil {
			os.WriteFile(file, b, 0o600)
		}
	}
	self, err := os.Executable()
	if err == nil {
		err = syscall.Exec(self, os.Args, append(os.Environ(), "GST_REGISTRY="+file, "CAST_TEST_REGISTRY="+strconv.Itoa(os.Getpid())))
	}
	panic(err)
}

func TestTwoClientsShareOneServer(t *testing.T) {
	dir := t.TempDir()
	env := append(os.Environ(), "CAST_HELPER_TEST_MAIN=attach", "XDG_RUNTIME_DIR="+dir, "XDG_CACHE_HOME="+dir)
	type attached struct {
		cmd    *exec.Cmd
		in     *os.File
		events *bufio.Scanner
	}
	attach := func() attached {
		cmd := exec.Command(os.Args[0])
		cmd.Env = env
		r, w, _ := os.Pipe()
		cmd.Stdin = r
		out, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		r.Close()
		return attached{cmd, w, bufio.NewScanner(out)}
	}
	next := func(a attached) map[string]any {
		if !a.events.Scan() {
			t.Fatal("no event")
		}
		var ev map[string]any
		json.Unmarshal(a.events.Bytes(), &ev)
		return ev
	}

	a, b := attach(), attach()
	for _, c := range []attached{a, b} {
		if ev := next(c); ev["event"] != "state" {
			t.Fatalf("first event %v, want the state snapshot", ev)
		}
	}
	// A request's reply goes to the client that asked.
	a.in.WriteString(`{"cmd":"check"}` + "\n")
	if ev := next(a); ev["event"] != "check" || ev["protocol"] != float64(protocolVersion) {
		t.Fatalf("check reply %v", ev)
	}

	a.in.Close()
	b.in.Close()
	for _, c := range []attached{a, b} {
		if err := c.cmd.Wait(); err != nil {
			t.Errorf("attach after stdin closed: %v", err)
		}
	}
	sock := filepath.Join(dir, "cast-helper.sock")
	if _, err := os.Stat(sock); err != nil {
		t.Fatal("the server should still be up right after the last client left")
	}
	waitGone(t, sock)
}

// waitGone waits for the idle server to exit and take its socket with it.
func waitGone(t *testing.T, sock string) {
	t.Helper()
	for range 100 {
		time.Sleep(100 * time.Millisecond)
		if _, err := os.Stat(sock); os.IsNotExist(err) {
			return
		}
	}
	t.Error("the server didn't exit when idle")
}

// The log of the previous run holds what a bug report needs.
func TestAttachingTogetherRotatesTheLogOnce(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, "dms", "cast")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logs, "serve.log"), []byte("previous run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	environ := append(os.Environ(), "CAST_HELPER_TEST_MAIN=attach", "XDG_RUNTIME_DIR="+dir, "XDG_CACHE_HOME="+dir)
	var cmds []*exec.Cmd
	var ins []io.Closer
	var outs []*bufio.Scanner
	for range 4 {
		cmd := exec.Command(os.Args[0])
		cmd.Env = environ
		in, _ := cmd.StdinPipe()
		out, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds, ins, outs = append(cmds, cmd), append(ins, in), append(outs, bufio.NewScanner(out))
	}
	for _, out := range outs {
		if !out.Scan() {
			t.Fatal("no state event")
		}
	}
	time.Sleep(200 * time.Millisecond) // a second server would have rotated by now

	old, _ := os.ReadFile(filepath.Join(logs, "serve.old.log"))
	current, _ := os.ReadFile(filepath.Join(logs, "serve.log"))
	if string(old) != "previous run\n" || !strings.Contains(string(current), "serving on") {
		t.Errorf("serve.old.log = %q, serve.log = %q", old, current)
	}
	for i, cmd := range cmds {
		ins[i].Close()
		cmd.Wait()
	}
	waitGone(t, filepath.Join(dir, "cast-helper.sock"))
}

// The lock only protects the log: without it the server still has to start.
func TestAttachStartsAServerWhenTheStartLockFails(t *testing.T) {
	dir := t.TempDir()
	// A folder in its place can't be opened for writing.
	if err := os.Mkdir(filepath.Join(dir, "cast-helper.start.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "CAST_HELPER_TEST_MAIN=attach", "XDG_RUNTIME_DIR="+dir, "XDG_CACHE_HOME="+dir)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if !bufio.NewScanner(out).Scan() {
		t.Error("no state event")
	}
	in.Close()
	cmd.Wait()
	waitGone(t, filepath.Join(dir, "cast-helper.sock"))
}

func TestTheDesktopIsOutOfReach(t *testing.T) {
	if conn, err := dbus.ConnectSessionBus(); err == nil {
		conn.Close()
		t.Error("reached a session bus")
	}
	if conn, err := dbus.ConnectSystemBus(); err == nil {
		conn.Close()
		t.Error("reached a system bus")
	}
}
