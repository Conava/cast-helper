package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOrdersMayTakeLongerThanQuestions(t *testing.T) {
	setFor(t, &upnpTimeout, 100*time.Millisecond)
	answer := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-answer:
			io.WriteString(w, `<Envelope><Body><Response/></Body></Envelope>`)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	call := func(service, action string) <-chan error {
		done := make(chan error, 1)
		s := upnpService{typ: "urn:schemas-upnp-org:service:" + service + ":1", control: srv.URL}
		go func() { _, err := s.call(t.Context(), action); done <- err }()
		return done
	}
	play := call(svcTransport, "Play")
	for service, action := range map[string]string{svcTransport: "GetTransportInfo", svcRendering: "SetVolume"} {
		if err := <-call(service, action); !stillBusy(err) {
			t.Errorf("%s: %v", action, err)
		}
	}
	time.Sleep(upnpTimeout)
	close(answer)
	if err := <-play; err != nil {
		t.Errorf("Play: %v", err)
	}
}

func TestADeviceThatIsGoneIsNotBusy(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	_, err := upnpService{typ: "urn:schemas-upnp-org:service:AVTransport:1", control: srv.URL}.call(t.Context(), "Play")
	if err == nil || stillBusy(err) || !strings.Contains(err.Error(), "refused") {
		t.Errorf("%v", err)
	}
}
