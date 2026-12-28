package main

import (
	"encoding/json"
	"strings"
)

// What clients are shown of a device that is slow, silent or ahead of them.

// told are the sessions in the state events so far, and nil for each error.
func (e *testEvents) told() (sessions []map[string]any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for line := range strings.Lines(e.b.String()) {
		var ev struct{ Session map[string]any }
		json.Unmarshal([]byte(line), &ev)
		sessions = append(sessions, ev.Session)
	}
	return sessions
}
