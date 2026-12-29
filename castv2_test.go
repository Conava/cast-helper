package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"syscall"
	"testing"
	"time"
)

// castTV is a TLS receiver running serve on the one connection it takes. tv
// sends messages to the sender, next reads the type of the sender's next one.
func castTV(t *testing.T, serve func(tv *castConn, next func() (string, error))) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if conn.(*tls.Conn).Handshake() != nil {
			return
		}
		r := bufio.NewReader(conn)
		serve(&castConn{conn: conn}, func() (string, error) {
			var size uint32
			if err := binary.Read(r, binary.BigEndian, &size); err != nil {
				return "", err
			}
			body := make([]byte, size)
			if _, err := io.ReadFull(r, body); err != nil {
				return "", err
			}
			m, err := parseCastMessage(body)
			return typeOf(m.payload), err
		})
		<-done // silent, but still connected
	}()
	return ln.Addr().(*net.TCPAddr).String()
}

// quickHeartbeat shortens the heartbeat timing for channels dialed afterwards.
func quickHeartbeat(t *testing.T) {
	ping, silence := castPing, castSilence
	castPing, castSilence = 50*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { castPing, castSilence = ping, silence })
}

func pong(tv *castConn) {
	tv.send(senderID, nsHeartbeat, map[string]string{"type": "PONG"})
}

// A TV that loses power keeps its connection open and says nothing more.
func TestSilentReceiverEndsTheCastAsLost(t *testing.T) {
	quickHeartbeat(t)
	addr := castTV(t, func(tv *castConn, next func() (string, error)) {
		next()
		pong(tv)
	})
	cast, err := dialCast(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer cast.Close()

	ended, reason := newSession(newHelper(), device{}, castOptions{}).watchReceiver(cast, "s1")
	select {
	case <-ended:
		if *reason != "deviceLost" {
			t.Errorf("code %q, want deviceLost", *reason)
		}
	case <-time.After(3 * time.Second):
		t.Error("the channel of a silent receiver stayed open")
	}
}

// vanish is a pulled plug: the kernel drops all that comes in without an acknowledgement.
func vanish(t *testing.T, tv *castConn) {
	raw, err := tv.conn.(*tls.Conn).NetConn().(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Error(err)
		return
	}
	raw.Control(func(fd uintptr) {
		err = syscall.AttachLsf(int(fd), []syscall.SockFilter{*syscall.LsfStmt(syscall.BPF_RET|syscall.BPF_K, 0)})
	})
	if err != nil {
		t.Error(err)
	}
}

// needSocketFilters skips where attaching a socket filter, as vanish does, is
// not permitted. Call it from the test's own goroutine: a Skip on the TV's
// goroutine would not stop the test.
func needSocketFilters(t *testing.T) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	err = syscall.AttachLsf(fd, []syscall.SockFilter{*syscall.LsfStmt(syscall.BPF_RET|syscall.BPF_K, 0xffff)})
	if errors.Is(err, syscall.EPERM) {
		t.Skip("needs the privilege to attach a socket filter")
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestAReceiverThatVanishesBeforeItsFirstHeartbeatIsLost(t *testing.T) {
	needSocketFilters(t)
	for name, wait := range map[string]func(*castConn) string{
		"while the app starts": func(cast *castConn) string {
			_, _, _, code, _ := launchApp(t.Context(), cast, defaultMediaAppID, func() {})
			return code
		},
		"while it plays": func(cast *castConn) string {
			ended, reason := newSession(newHelper(), device{}, castOptions{}).watchReceiver(cast, "s1")
			<-ended
			return *reason
		},
	} {
		t.Run(name, func(t *testing.T) {
			quickHeartbeat(t)
			cast, err := dialCast(castTV(t, func(tv *castConn, _ func() (string, error)) { vanish(t, tv) }))
			if err != nil {
				t.Fatal(err)
			}
			defer cast.Close()
			code := make(chan string, 1)
			go func() { code <- wait(cast) }()
			select {
			case got := <-code:
				if got != "deviceLost" {
					t.Errorf("code %q, want deviceLost", got)
				}
			case <-time.After(10 * time.Second):
				t.Error("the channel of a receiver that is gone stayed open")
			}
		})
	}
}

func TestLiveReceiverStaysConnected(t *testing.T) {
	for name, serve := range map[string]func(*castConn, func() (string, error)){
		"answers every ping": func(tv *castConn, next func() (string, error)) {
			for {
				if _, err := next(); err != nil {
					return
				}
				pong(tv)
			}
		},
		"stops answering pings but keeps reporting": func(tv *castConn, next func() (string, error)) {
			next()
			pong(tv)
			for tv.send(senderID, nsReceiver, map[string]string{"type": "RECEIVER_STATUS"}) == nil {
				time.Sleep(50 * time.Millisecond)
			}
		},
		"never takes part in the heartbeat": func(*castConn, func() (string, error)) {},
	} {
		t.Run(name, func(t *testing.T) {
			quickHeartbeat(t)
			cast, err := dialCast(castTV(t, serve))
			if err != nil {
				t.Fatal(err)
			}
			defer cast.Close()

			for end := time.After(1500 * time.Millisecond); ; {
				select {
				case _, ok := <-cast.msgs:
					if !ok {
						t.Fatal("the channel was closed")
					}
				case <-end:
					return
				}
			}
		})
	}
}
