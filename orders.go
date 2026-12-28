package main

import (
	"log"
	"slices"
	"sync"
)

// orders are the commands waiting for a cast. Adding one never waits. For a
// renderer, which takes seconds to follow each, what a later one makes pointless
// is dropped.
type orders struct {
	mu      sync.Mutex
	waiting []command
	missed  []command     // didn't reach the device
	added   chan struct{} // has a value while something waits
}

func newOrders() *orders { return &orders{added: make(chan struct{}, 1)} }

var (
	forOneItem = []string{"pause", "resume", "seek"} // mean the item that plays at that point
	forTheShow = []string{"step", "jump", "edit"}    // can change which one that is
)

func ofKind(kinds []string) func(command) bool {
	return func(c command) bool { return slices.Contains(kinds, c.Cmd) }
}

// maxWaiting bounds the commands for a Chromecast, more than a move can bring.
const maxWaiting = 3 * maxEarly

// put puts a command in line as it is.
func (o *orders) put(c command) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.waiting) >= maxWaiting {
		log.Printf("dropped %s: too many commands wait", c.Cmd)
		return
	}
	o.waiting = append(o.waiting, c)
	o.wake()
}

// putBack puts a command that was taken in front again.
func (o *orders) putBack(c command) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.waiting = slices.Insert(o.waiting, 0, c)
	o.wake()
}

// add puts a command in line for a queue of so many items, merged with others.
func (o *orders) add(c command, items int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if c.Cmd == "next" || c.Cmd == "previous" {
		c.Cmd, c.Index = "step", map[string]int{"next": 1, "previous": -1}[c.Cmd]
	}
	from := 0 // only commands from here on can be replaced
	replaces := []string{c.Cmd}
	switch c.Cmd {
	case "pause", "resume":
		replaces = []string{"pause", "resume"}
	case "step": // whether it goes past the end depends on the repeat setting
		from = o.after(ofKind([]string{"repeat", "jump", "edit"}))
	case "repeat":
		from = o.after(ofKind(forTheShow))
	case "jump":
		for _, w := range o.waiting {
			if w.Cmd == "edit" {
				items = len(w.sources)
			}
		}
		replaces = []string{"step", "jump"} // of the edited queue
		if c.Index < 0 || c.Index >= items {
			replaces = nil // it may do nothing
		}
	case "edit":
		if len(c.sources) == 0 {
			return
		}
		replaces = forTheShow
	}
	kept, rest := o.waiting[:from:from], o.waiting[from:]
	dropped := false
	for _, w := range rest {
		switch {
		case slices.Contains(replaces, w.Cmd):
			dropped = true
			if c.Cmd == "step" {
				c.Index += w.Index
			}
		case dropped && ofKind(forTheShow)(c) && ofKind(forOneItem)(w): // of an item that isn't shown any more
		default:
			kept = append(kept, w)
		}
	}
	if c.Cmd != "step" || c.Index != 0 {
		kept = append(kept, c)
	}
	o.waiting = kept
	o.missed = slices.DeleteFunc(o.missed, ofKind(replaces))
	o.wake()
}

// after is the place behind the last waiting command that ok picks.
func (o *orders) after(ok func(command) bool) int {
	for i := len(o.waiting) - 1; i >= 0; i-- {
		if ok(o.waiting[i]) {
			return i + 1
		}
	}
	return 0
}

func (o *orders) wake() {
	if len(o.waiting) > 0 {
		select {
		case o.added <- struct{}{}:
		default:
		}
	}
}

// starts says whether the next command is one of these.
func (o *orders) starts(kinds ...string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.waiting) > 0 && ofKind(kinds)(o.waiting[0])
}

func (o *orders) list() []command {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.waiting)
}

func (o *orders) take() (c command, ok bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.waiting) == 0 {
		return command{}, false
	}
	c = o.waiting[0]
	o.waiting = slices.Delete(o.waiting, 0, 1)
	o.wake()
	return c, true
}

// miss keeps a pause, resume or seek the device didn't get, unless a later
// command has made it pointless.
func (o *orders) miss(c command) {
	o.mu.Lock()
	defer o.mu.Unlock()
	same := []string{c.Cmd}
	if c.Cmd != "seek" {
		same = []string{"pause", "resume"}
	}
	if !slices.ContainsFunc(o.waiting, ofKind(same)) {
		o.missed = append(slices.DeleteFunc(o.missed, ofKind(same)), c)
	}
}

// again puts what the device didn't get back in line, now that it answers. While
// the item can still change, that waits: it was meant for the one shown now.
func (o *orders) again() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !slices.ContainsFunc(o.waiting, ofKind(forTheShow)) {
		o.restoreLocked()
	}
}

// restore is again for a cast that is over: the next one finds out whether the
// item changes.
func (o *orders) restore() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.restoreLocked()
}

func (o *orders) restoreLocked() {
	o.waiting, o.missed = append(o.missed, o.waiting...), nil
	o.wake()
}

// forget drops what the device didn't get for an item that isn't shown any more.
func (o *orders) forget(kinds ...string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.missed = slices.DeleteFunc(o.missed, ofKind(kinds))
}
