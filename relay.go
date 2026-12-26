package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Many renderers can't open https, and a signed link in a device would be
// readable by everybody on the network. So links reach a renderer through the
// file server, which fetches them. A Chromecast opens links itself, except for
// those on this computer that no other device can reach.

func (m *mediaSession) relays(link string) bool {
	return isLink(link) && (m.dev.upnp != nil || onThisComputer(hostOf(link)) && !onThisComputer(m.dev.Host))
}

func onThisComputer(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

var relayClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 15 * time.Second
	t.DisableCompression = true // the device needs the size of what it gets
	return &http.Client{Transport: t, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		req.Header.Del("Referer") // has the link
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	}}
}()

// withoutLink drops the address that net/http puts into its errors.
func withoutLink(err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		return u.Err
	}
	return err
}

func openLink(ctx context.Context, link string, ask http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, withoutLink(err)
	}
	for _, k := range []string{"Range", "If-Range"} {
		if v := ask.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := relayClient.Do(req)
	return resp, withoutLink(err)
}

// upstream notes a stream that ends before its end.
type upstream struct {
	io.Reader
	err error
}

func (u *upstream) Read(p []byte) (int, error) {
	n, err := u.Reader.Read(p)
	if err != nil && err != io.EOF {
		u.err = err
	}
	return n, err
}

// relay serves a link under name, with the server's own content type when
// contentType is empty.
func (s *server) relay(name, link, contentType string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[s.prefix+name] = func(w http.ResponseWriter, r *http.Request) {
		resp, err := openLink(r.Context(), link, r.Header)
		if err != nil {
			if r.Context().Err() == nil {
				debugf("relay %s: %v", name, err)
				s.note(name, true)
			}
			http.Error(w, "unreachable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		hd := w.Header()
		for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "Etag"} {
			if v := resp.Header.Get(k); v != "" {
				hd.Set(k, v)
			}
		}
		if contentType != "" {
			hd.Set("Content-Type", contentType)
		}
		switch resp.StatusCode {
		case http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
			w.WriteHeader(resp.StatusCode)
			if r.Method == http.MethodHead {
				return
			}
			s.note(name, false)
			body := &upstream{Reader: resp.Body}
			io.Copy(w, body)
			if body.err != nil && r.Context().Err() == nil {
				debugf("relay %s: %v", name, withoutLink(body.err))
				s.note(name, true)
				panic(http.ErrAbortHandler) // so that the device doesn't take it for the end
			}
		default:
			debugf("relay %s: HTTP %d", name, resp.StatusCode)
			s.note(name, true)
			for _, k := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "Etag"} {
				hd.Del(k)
			}
			http.Error(w, "the server refused", http.StatusBadGateway)
		}
	}
	return s.url(name)
}

// linkType asks the server of a link for its media type, since a stream
// address rarely ends in one.
func linkType(ctx context.Context, link string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, err := openLink(ctx, link, http.Header{"Range": {"bytes=0-0"}})
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return "", fmt.Errorf("the server of the link answered HTTP %d", resp.StatusCode)
	}
	ct, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	ct = strings.ToLower(strings.TrimSpace(ct))
	if isMediaType(ct) {
		return ct, nil
	}
	if u, err := url.Parse(link); err == nil {
		if byExt := typeByExt(u.Path); byExt != "" {
			return byExt, nil
		}
	}
	return "", fmt.Errorf("the server of the link sends %q", cleanText(ct))
}

var mediaType = regexp.MustCompile(`^(audio|video|image|application)/[a-z0-9][a-z0-9.+-]*$`)

func isMediaType(ct string) bool {
	return mediaType.MatchString(ct) && ct != "application/octet-stream" && ct != "application/json"
}

var loggedLink = regexp.MustCompile(`(?i)https?:[^"]*`)

// withoutLinks is JSON for the log without its links, which can carry a login
// or a signature.
func withoutLinks(b []byte) []byte { return loggedLink.ReplaceAll(b, []byte("<link>")) }

// loggedCommand is a command line for the log, cut short.
func loggedCommand(line []byte) []byte { return withoutLinks(line[:min(len(line), maxLogged)]) }
