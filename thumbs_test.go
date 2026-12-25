package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Needs GStreamer: two clients asking for one thumbnail at once both get it.
func TestSameThumbnailForTwoClients(t *testing.T) {
	isolate(t)
	if err := need("thumbnails"); err != nil {
		t.Skip(err)
	}
	file := filepath.Join(t.TempDir(), "v.mkv")
	if err := runGst(context.Background(), "videotestsrc num-buffers=5 ! video/x-raw,width=320,height=240 ! jpegenc ! matroskamux ! filesink name=sink",
		map[string]map[string]string{"sink": {"location": file}}, nil); err != nil {
		t.Skip(err)
	}
	h := newHelper()
	for size := 100; size < 110; size++ { // a new size each round, so nothing is cached
		var a, b testEvents
		var wg sync.WaitGroup
		for _, e := range []*testEvents{&a, &b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				h.thumbnail(file, size, newClient(e, nil))
			}()
		}
		wg.Wait()
		for _, e := range []*testEvents{&a, &b} {
			var reply struct{ File string }
			json.Unmarshal([]byte(e.b.String()), &reply)
			if _, err := os.Stat(reply.File); err != nil {
				t.Fatalf("size %d: replies %s and %s", size, a.b.String(), b.b.String())
			}
		}
	}
}
