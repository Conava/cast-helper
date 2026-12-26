package main

import (
	"slices"
	"sync"
)

// orders are the commands waiting for a device that takes seconds to follow
// each. Adding one never waits, and what a later one makes pointless is
// dropped: at most one of each kind waits.
type orders struct {
	mu      sync.Mutex
	waiting []command
	added   chan struct{} // has a value while something waits
}

func newOrders() *orders { return &orders{added: make(chan struct{}, 1)} }

func (o *orders) add(c command) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if c.Cmd == "next" || c.Cmd == "previous" {
		c.Cmd, c.Index = "step", map[string]int{"next": 1, "previous": -1}[c.Cmd]
	}
	replaces := []string{c.Cmd}
	switch c.Cmd {
	case "pause", "resume":
		replaces = []string{"pause", "resume"}
	case "jump", "edit": // both name the item to play
		replaces = []string{"step", "jump", "edit"}
		if c.Cmd == "jump" {
			replaces = []string{"step", "jump"} // of the edited queue
		}
	}
	for _, w := range o.waiting {
		if c.Cmd == "step" && w.Cmd == "step" {
			c.Index += w.Index
		}
	}
	o.waiting = slices.DeleteFunc(o.waiting, func(w command) bool { return slices.Contains(replaces, w.Cmd) })
	if c.Cmd != "step" || c.Index != 0 {
		o.waiting = append(o.waiting, c)
	}
	select {
	case o.added <- struct{}{}:
	default:
	}
}

func (o *orders) take() (c command, ok bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.waiting) == 0 {
		return command{}, false
	}
	c = o.waiting[0]
	o.waiting = slices.Delete(o.waiting, 0, 1)
	if len(o.waiting) > 0 {
		select {
		case o.added <- struct{}{}:
		default:
		}
	}
	return c, true
}
