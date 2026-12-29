package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultMediaAppID = "CC1AD845"
	nsMedia           = "urn:x-cast:com.google.cast.media"
)

func isLink(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// remoteType names a link's media type from its extension, else from the
// server's answer; the receiver needs it to pick a player.
func remoteType(ctx context.Context, link string, o *origin) string {
	if t := typeByExt(pathOf(link)); t != "" {
		return t
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, method := range []string{http.MethodHead, http.MethodGet} { // some servers refuse HEAD
		resp, err := openLink(ctx, answerTime, method, link, nil, o)
		if err != nil {
			break
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK { // the type is that of an error page
			continue
		}
		if t := sentType(resp.Header); !untyped(t) {
			return t
		}
		break
	}
	return "video/mp4"
}

// sidecarSubtitle finds "movie.srt" or "movie.vtt" next to "movie.mkv".
func sidecarSubtitle(file string) string {
	base := strings.TrimSuffix(file, filepath.Ext(file))
	for _, ext := range []string{".vtt", ".srt", ".VTT", ".SRT"} {
		if _, err := os.Stat(base + ext); err == nil {
			return base + ext
		}
	}
	return ""
}

type mediaInfo struct {
	url, contentType, title string
	subURL, subLang         string
	artist, album, coverURL string  // songs
	seconds                 float64 // the length of a local file, 0 when it isn't known
}

func loadRequest(m mediaInfo, id int64, start float64) map[string]any {
	mi := map[string]any{
		"contentId":   m.url,
		"contentUrl":  m.url,
		"contentType": m.contentType,
		"streamType":  "BUFFERED",
		"metadata":    map[string]any{"metadataType": 0, "title": m.title},
	}
	if m.artist != "" || m.album != "" || m.coverURL != "" {
		md := map[string]any{"metadataType": 3, "title": m.title, "artist": m.artist, "albumName": m.album}
		if m.coverURL != "" {
			md["images"] = []map[string]any{{"url": m.coverURL}}
		}
		mi["metadata"] = md
	}
	load := map[string]any{"type": "LOAD", "requestId": id, "media": mi, "autoplay": true, "currentTime": start}
	if m.subURL != "" {
		mi["tracks"] = []map[string]any{{
			"trackId": 1, "type": "TEXT", "subtype": "SUBTITLES",
			"trackContentId": m.subURL, "trackContentType": "text/vtt",
			"language": m.subLang, "name": m.subLang,
		}}
		mi["textTrackStyle"] = map[string]any{"backgroundColor": "#00000000", "edgeType": "OUTLINE", "edgeColor": "#000000FF"}
		load["activeTrackIds"] = []int{1}
	}
	return load
}

// playerStatus is the last MEDIA_STATUS for the loaded media.
type playerStatus struct {
	SessionID   int64   `json:"mediaSessionId"`
	PlayerState string  `json:"playerState"`
	IdleReason  string  `json:"idleReason"`
	CurrentTime float64 `json:"currentTime"`
	Rate        float64 `json:"playbackRate"`
	Duration    float64
	Title       string
	at          time.Time
	follow      bool // take every new media session (the YouTube app starts one per video)
}

// update applies one media-namespace message. idle is the idle reason once
// the media stopped (FINISHED, CANCELLED, INTERRUPTED, ERROR).
func (s *playerStatus) update(p []byte) (idle string, err error) {
	var msg struct {
		Type   string
		Status []struct {
			playerStatus
			Media *struct {
				Duration float64
				Metadata struct{ Title string }
			}
		}
		DetailedErrorCode int `json:"detailedErrorCode"`
	}
	if err := json.Unmarshal(p, &msg); err != nil {
		return "", nil
	}
	switch msg.Type {
	case "LOAD_FAILED":
		return "ERROR", fmt.Errorf("the receiver could not load it (detailedErrorCode %d)", msg.DetailedErrorCode)
	case "MEDIA_STATUS":
	default:
		if msg.Type != "" {
			log.Printf("receiver: %s", withoutLinks(p))
		}
		return "", nil
	}
	for _, ns := range msg.Status {
		if s.SessionID != 0 && ns.SessionID != s.SessionID && !s.follow {
			continue
		}
		dur, title := s.Duration, s.Title
		if ns.SessionID != s.SessionID {
			dur, title = 0, ""
		}
		if ns.Media != nil {
			if ns.Media.Duration > 0 {
				dur = ns.Media.Duration
			}
			if ns.Media.Metadata.Title != "" {
				title = ns.Media.Metadata.Title
			}
		}
		follow := s.follow
		*s = ns.playerStatus
		s.Duration, s.Title, s.at, s.follow = dur, title, time.Now(), follow
		if s.PlayerState == "IDLE" && s.IdleReason != "" {
			if s.IdleReason == "ERROR" {
				return "ERROR", fmt.Errorf("the receiver stopped playing it")
			}
			return s.IdleReason, nil
		}
	}
	return "", nil
}

// sourceIP is the local address the kernel would use to reach ip; a UDP
// "connect" sends nothing.
func sourceIP(ip string) (string, error) {
	c, err := net.Dial("udp", net.JoinHostPort(ip, "9"))
	if err != nil {
		return "", err
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String(), nil
}

func typeByExt(file string) string {
	switch strings.ToLower(filepath.Ext(file)) {
	case ".mp4", ".m4v", ".mov":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mkv":
		return "video/x-matroska"
	case ".ts", ".m2ts":
		return "video/mp2t"
	case ".m4a", ".aac":
		return "audio/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".flac":
		return "audio/flac"
	case ".ogg", ".oga", ".opus":
		return "audio/ogg"
	case ".wav":
		return "audio/wav"
	case ".m3u8":
		return "application/x-mpegurl"
	case ".mpd":
		return "application/dash+xml"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	}
	return ""
}

var (
	serverHeaderTime = 10 * time.Second // to ask for something on a connection
	unreachableAfter = 10 * time.Second // that the device asked for nothing at all
)

// server serves only the files and links added to it, under a random path
// prefix, and only to the device.
type server struct {
	fetched atomic.Bool // the device has asked for something
	ln      net.Listener
	http    *http.Server
	closed  atomic.Bool
	prefix  string
	mu      sync.Mutex
	routes  map[string]http.HandlerFunc
	dlna    func(contentType string) string // what DLNA has to say about a type, nil for a Chromecast
	broken  map[string]bool                 // names whose last answer broke off or failed
	relays  chan struct{}                   // one for each request to the server of a link
	wait    time.Duration                   // for the answer of such a server
	stop    context.CancelFunc
	sent    map[string]uint64 // bytes sent for a name, or whole
}

func (s *server) note(name string, broken bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.broken[name] = broken
}

// brokeOff says whether the last answer for an address ended too early, through
// no fault of the device.
func (s *server) brokeOff(link string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.broken[path.Base(link)]
}

// wasSent says whether the device got what is at an address.
func (s *server) wasSent(link string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent[path.Base(link)] == whole
}

const whole = math.MaxUint64

// addSent counts an answer that was sent. Some devices look at a few bytes at the
// start or the end long before they play a file, so only all of it together
// counts. Called with mu held.
func (s *server) addSent(name string, h http.Header) {
	part, stated := h["Content-Range"]
	if !stated {
		s.sent[name] = whole
	}
	var first, last, size uint64
	n, _ := fmt.Sscanf(strings.Join(part, ""), "bytes %d-%d/%d", &first, &last, &size)
	if n < 3 || first > last || last >= size || s.sent[name] == whole {
		return
	}
	if s.sent[name] += last - first + 1; s.sent[name] >= size {
		s.sent[name] = whole
	}
}

// forget is for something the device plays again.
func (s *server) forget(link string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sent, path.Base(link))
	delete(s.broken, path.Base(link))
}

func newServer(addr, tvIP string, dlna func(contentType string) string) (*server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	b := make([]byte, 16)
	rand.Read(b)
	ctx, stop := context.WithCancel(context.Background())
	s := &server{ln: ln, prefix: "/" + hex.EncodeToString(b) + "/", routes: map[string]http.HandlerFunc{}, broken: map[string]bool{},
		sent: map[string]uint64{}, dlna: dlna, relays: make(chan struct{}, maxRelays), wait: answerTime, stop: stop}
	// No limit on an answer: a device that pauses stops reading.
	s.http = &http.Server{Handler: s, ReadHeaderTimeout: serverHeaderTime, IdleTimeout: 2 * time.Minute, ErrorLog: log.New(serverLog{}, "", 0),
		BaseContext: func(net.Listener) context.Context { return ctx }}
	go s.http.Serve(deviceOnly{ln, tvIP})
	return s, nil
}

// serverLog keeps what a device does wrong out of the log, but not a crash.
type serverLog struct{}

func (serverLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("panic serving")) {
		log.Printf("%s", p)
	} else {
		debugf("%s", p)
	}
	return len(p), nil
}

// close ends the running answers and kept connections too, since a device could
// go on reading a link that way. An answer doesn't always notice that its
// connection is gone, so their context ends as well.
func (s *server) close() {
	if s.closed.Swap(true) {
		return
	}
	s.stop()
	s.http.Close()
	s.ln.Close()
	// The requests for links end at once now. Taking their places waits for that
	// and leaves none for another one.
	late := time.After(time.Second)
	for range cap(s.relays) {
		select {
		case s.relays <- struct{}{}:
		case <-late:
			return
		}
	}
}

// deviceOnly hangs up on every other address before it can send anything.
type deviceOnly struct {
	net.Listener
	ip string
}

func (l deviceOnly) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
		if l.ip == "" || host == l.ip {
			return c, nil
		}
		debugf("http: refused %s", host)
		c.Close()
	}
}

func (s *server) url(name string) string {
	return "http://" + s.ln.Addr().String() + s.prefix + name
}

// describe sets the headers that depend on the type of an answer. DLNA wants
// photos and covers sent another way than what is played.
func (s *server) describe(w http.ResponseWriter, contentType string) {
	hd := w.Header()
	hd.Set("Content-Type", contentType)
	if s.dlna == nil {
		return
	}
	mode := "Streaming"
	if strings.HasPrefix(contentType, "image/") {
		mode = "Interactive"
	}
	hd["transferMode.dlna.org"], hd["contentFeatures.dlna.org"] = []string{mode}, []string{s.dlna(contentType)}
}

func (s *server) add(name, file, contentType string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[s.prefix+name] = func(w http.ResponseWriter, r *http.Request) {
		f, err := os.Open(file)
		s.note(name, err != nil)
		if err != nil {
			http.Error(w, "gone", http.StatusNotFound)
			return
		}
		defer f.Close()
		st, _ := f.Stat()
		s.describe(w, contentType)
		http.ServeContent(w, r, name, st.ModTime(), f)
	}
	return s.url(name)
}

func (s *server) addBytes(name string, data []byte, contentType string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	mod := time.Now()
	s.routes[s.prefix+name] = func(w http.ResponseWriter, r *http.Request) {
		s.describe(w, contentType)
		http.ServeContent(w, r, name, mod, bytes.NewReader(data))
	}
	return s.url(name)
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	debugf("http %s %s %q range=%q", host, r.Method, path.Base(r.URL.Path), r.Header.Get("Range"))
	if s.closed.Load() { // accepted while it closed
		panic(http.ErrAbortHandler)
	}
	s.fetched.Store(true)
	s.mu.Lock()
	h := s.routes[r.URL.Path]
	s.mu.Unlock()
	if h == nil {
		http.NotFound(w, r)
		return
	}
	// The receiver is a web page on another origin: text tracks, and media
	// played through its Shaka-based player, are fetched with CORS.
	hd := w.Header()
	hd.Set("Access-Control-Allow-Origin", "*")
	hd.Set("Access-Control-Allow-Headers", "Range, Content-Type")
	hd.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges")
	switch r.Method {
	case http.MethodOptions:
		hd.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet, http.MethodHead:
		h(w, r)
		if r.Method == http.MethodGet && r.Context().Err() == nil {
			s.mu.Lock()
			if name := path.Base(r.URL.Path); !s.broken[name] {
				s.addSent(name, hd)
			}
			s.mu.Unlock()
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
