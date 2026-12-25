package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

// A plain cast-helper starts while the shared one may be serving a converted file.
func TestStaleRemuxCleanupSparesRunningHelpers(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir, err := cacheDir()
	if err != nil {
		t.Fatal(err)
	}
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	running, dead := strconv.Itoa(os.Getppid()), strconv.Itoa(gone.Process.Pid)
	kept := []string{running + "-1-remux.mp4", running + ".mp4"}
	removed := []string{dead + "-1-remux.mp4", dead + ".mp4", dead + ".mp4.part", strconv.Itoa(os.Getpid()) + "-old.jpg", "0-old.jpg"}
	if os.Getuid() != 0 {
		// PID 1 runs but isn't ours, as after a reboot gave a root service the
		// PID of a dead helper.
		removed = append(removed, "1-1-remux.mp4")
	}
	for _, name := range append(slices.Clone(kept), removed...) {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	removeStaleRemuxes()

	var left []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		left = append(left, e.Name())
	}
	slices.Sort(kept)
	if !slices.Equal(left, kept) {
		t.Errorf("left %v, want %v", left, kept)
	}
}
