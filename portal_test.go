package main

import (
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
