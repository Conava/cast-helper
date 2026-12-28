package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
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
	if os.Getenv("GST_REGISTRY") == "" || !registryFolder(os.Getenv(ownRegistry)) {
		restartWithOwnRegistry()
	}
	code := m.Run()
	if dir := os.Getenv(ownRegistry); registryFolder(dir) && os.Getenv(registryOwner) == strconv.Itoa(os.Getpid()) { // not a child of a test
		os.RemoveAll(dir)
	}
	os.Exit(code)
}

const (
	registryPrefix = "cast-test-registry-"
	ownRegistry    = "CAST_TEST_REGISTRY"       // the folder made for the tests
	registryOwner  = "CAST_TEST_REGISTRY_OWNER" // the process that deletes it
	startedOver    = "CAST_TEST_STARTED_OVER"
)

// registryFolder says whether a path is one restartWithOwnRegistry makes. No
// other one may be deleted, wherever the path comes from.
func registryFolder(dir string) bool {
	st, err := os.Lstat(dir)
	return err == nil && st.IsDir() && dir == filepath.Clean(dir) &&
		filepath.Dir(dir) == filepath.Clean(os.TempDir()) && strings.HasPrefix(filepath.Base(dir), registryPrefix)
}

// withoutRegistry drops the variables that name a registry. GStreamer and Go
// take the first of two entries with the same name.
func withoutRegistry(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains([]string{"GST_REGISTRY", "GST_REGISTRY_1_0", ownRegistry, registryOwner, startedOver}, name)
	})
}

// restartWithOwnRegistry keeps the tests away from GStreamer's registry file,
// which all apps of the user share. GStreamer reads the variable when it starts,
// so the process starts over with it. A copy saves scanning every plugin.
func restartWithOwnRegistry() {
	if os.Getenv(startedOver) != "" { // each time adds a copy, which once filled the disk
		panic("the tests started over once and still have no registry of their own")
	}
	dir, err := os.MkdirTemp("", registryPrefix)
	if err != nil {
		panic(err)
	}
	if !registryFolder(dir) { // it would start over for ever
		panic("the folder for temporary files can't be used: " + dir)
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
		err = syscall.Exec(self, os.Args, append(withoutRegistry(os.Environ()), "GST_REGISTRY="+file, ownRegistry+"="+dir, registryOwner+"="+strconv.Itoa(os.Getpid()), startedOver+"=1"))
	}
	panic(err)
}

func TestTheTestsHaveTheirOwnRegistry(t *testing.T) {
	file, dir := os.Getenv("GST_REGISTRY"), os.Getenv(ownRegistry)
	if !registryFolder(dir) || filepath.Dir(file) != dir {
		t.Errorf("registry %q, folder %q", file, dir)
	}
}

// The tests delete the registry they made, and nothing they were given.
func TestTheTestsDeleteOnlyTheirOwnRegistry(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, given := range map[string][]string{
		"a registry":                           {"GST_REGISTRY=$victim/registry.bin"},
		"a registry under its other name":      {"GST_REGISTRY_1_0=$victim/registry.bin"},
		"a forged folder":                      {"GST_REGISTRY=$victim/registry.bin", ownRegistry + "=$victim"},
		"a forged folder and owner":            {"GST_REGISTRY=$victim/registry.bin", ownRegistry + "=$victim", registryOwner + "=$pid"},
		"a folder with the name elsewhere":     {"GST_REGISTRY=$tmp/reg", ownRegistry + "=$victim/" + registryPrefix + "1", registryOwner + "=$pid"},
		"a way out of the temporary folder":    {"GST_REGISTRY=$tmp/reg", ownRegistry + "=$tmp/" + registryPrefix + "2/../../victim", registryOwner + "=$pid"},
		"a link with the name":                 {"GST_REGISTRY=$tmp/reg", ownRegistry + "=$tmp/" + registryPrefix + "3", registryOwner + "=$pid"},
		"a way out through a link":             {"GST_REGISTRY=$tmp/reg", ownRegistry + "=$tmp/" + registryPrefix + "3/../" + registryPrefix + "4", registryOwner + "=$pid"},
		"a folder without the name":            {"GST_REGISTRY=$tmp/reg", ownRegistry + "=$tmp/other", registryOwner + "=$pid"},
		"only the folder of another test run":  {ownRegistry + "=$tmp/" + registryPrefix + "2", registryOwner + "=1"},
		"the folder of another test run":       {"GST_REGISTRY=$tmp/" + registryPrefix + "2/registry.bin", ownRegistry + "=$tmp/" + registryPrefix + "2", registryOwner + "=1"},
		"nothing, but it started over before":  {startedOver + "=1"},
		"a registry, and started over before":  {"GST_REGISTRY=$victim/registry.bin", startedOver + "=0"},
		"a process number instead of a folder": {"GST_REGISTRY=$victim/registry.bin", ownRegistry + "=$pid"},
	} {
		for _, run := range []string{"^$", "^TestTheTestsHaveTheirOwnRegistry$"} {
			t.Run(name+", run "+run, func(t *testing.T) {
				dir := t.TempDir()
				victim, tmp := filepath.Join(dir, "victim"), filepath.Join(dir, "tmp")
				others := []string{filepath.Join(victim, "notes.txt"), filepath.Join(victim, registryPrefix+"1", "notes.txt"), filepath.Join(tmp, registryPrefix+"2", "notes.txt"),
					filepath.Join(dir, registryPrefix+"4", "notes.txt"), filepath.Join(tmp, "other", "notes.txt")}
				for _, file := range others {
					os.MkdirAll(filepath.Dir(file), 0o700)
					os.WriteFile(file, []byte("keep"), 0o600)
				}
				os.Symlink(victim, filepath.Join(tmp, registryPrefix+"3"))
				before, _ := os.ReadDir(tmp)

				// The shell knows the process number before the tests start.
				script := `pid=$$; for entry in "$@"; do export "$(eval "echo \"$entry\"")"; done; exec "$self" -test.run "$run"`
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				cmd := exec.CommandContext(ctx, "sh", append([]string{"-c", script, "sh"}, given...)...)
				cmd.Env = append(withoutRegistry(os.Environ()), "TMPDIR="+tmp, "victim="+victim, "tmp="+tmp, "self="+self, "run="+run,
					"XDG_CACHE_HOME="+filepath.Join(dir, "cache"), // no registry to copy
					"GORACE=atexit_sleep_ms=0")                    // else each one waits a second at its end for races
				cmd.Dir = dir
				stops := strings.Contains(name, "started over before")
				if out, err := cmd.CombinedOutput(); (err != nil) != stops || stops && !strings.Contains(string(out), "panic: the tests started over once") {
					t.Errorf("%v: %s", err, out)
				}
				for _, file := range others {
					if b, err := os.ReadFile(file); err != nil || string(b) != "keep" {
						t.Errorf("%s: %v", strings.TrimPrefix(file, dir), err)
					}
				}
				if after, _ := os.ReadDir(tmp); len(after) != len(before) {
					t.Errorf("left %v", after)
				}
			})
		}
	}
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
