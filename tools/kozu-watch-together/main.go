// Command kozu-watch-together is the Watch-Together worker.
//
// It owns room lifecycle, participant heartbeats, host authority, drift
// decisions, and relay transport. The Lua side (scripts/uosc/lib/
// watch_together.lua) owns menus, mpv observers, and applying the returned
// actions. mpv cannot hold a streaming pipe, so every invocation is one-shot:
//
//	kozu-watch-together host --room CODE ...   create a room as host, then sync
//	kozu-watch-together join --room CODE ...   attach to a room as client, then sync
//	kozu-watch-together sync --room CODE ...   report local state, fetch correction
//	kozu-watch-together leave --room CODE --session-dir D --id PID
//	kozu-watch-together status --room CODE --session-dir D
//	kozu-watch-together serve --listen :8989 [--secret S] [--self-signed]
//	kozu-watch-together serve-file --file MOVIE.mkv --secret S [--listen 127.0.0.1:8999] [--advertise PUBLIC-HOST]
//
// The host serves its single file over plain
// HTTP with Range support, gated by the room token as ?wt=, and publishes
// the URL plus its content identity as a stream offer in the host
// snapshot. Clients open the offer only through an explicit menu click
// (never automatically) and adopt the advertised identity via --media-id
// so the room sees a match. The relay only carries the offer; bytes flow
// straight from host to clients, so the host's upload is the ceiling.
//
// Shared state flags (host/join/sync): --session-dir, --endpoint, --secret,
// --tls-insecure, --id, --path, --size, --mtime, --url, --paused, --pos,
// --speed, --duration, --buffering, --eof, --drift-tol.
//
// Stdout is always exactly one JSON object (v:1). Exit code is 0 for handled
// outcomes (including {ok:false}); non-zero only for flag misuse or an
// unreadable session directory, which Lua treats as "worker unavailable".
//
// Transport: rooms live in JSON session files under --session-dir, so two
// players on one machine (or one shared dir) sync with no network at all.
// For the internet, run `serve` on one reachable machine (VPS, port-forward,
// or Tailscale) and point every player's --endpoint at it: all clients make
// short outbound one-shot connections (one NDJSON request line, one response
// line, 64KB cap, 5s deadline), so viewers need no inbound ports. `serve`
// speaks plain TCP by default, TLS with --tls-cert/--tls-key, or ephemeral
// self-signed TLS with --self-signed (pair with --tls-insecure on clients).
// Relay rooms are authoritative: the first publisher with host intent owns
// the room while it keeps publishing, rivals are demoted to client, and a
// quiet host opens the room for takeover after hostStaleAfter seconds.
// Presence (id/role/seen/media-hash/ready) is rebroadcast so every peer sees
// the real participant list. An optional pre-shared --secret gates the relay;
// without it the relay is open (LAN testing only). Relay restarts drop rooms,
// but clients re-register on their next sync (host intent persists
// client-side), so rooms revive under the same code by themselves.
// Relay failures degrade to local-file state and surface as relay_error;
// local playback is never disturbed.
//
// Privacy: only the media-id hash leaves the machine (never paths, sizes,
// subtitle/transcript text, or tokens). URL identity drops userinfo,
// fragments, and sensitive query keys before hashing. The relay secret travels
// in the request line only and is never logged or echoed back.
//
// shortcut: session files are read-modify-written without an OS file lock;
// fine for 2-4 peers on one machine, upgrade to flock or a relay round-trip
// before rooms grow past that.
package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	protocolVersion = 1
	maxMessage      = 65536
	relayTimeout    = 5 * time.Second
	hostStaleAfter  = 15.0
	partPruneAfter  = 30.0
	rateBandLow     = 0.25
	rateFactor      = 1.06
	rateMaxSeconds  = 5.0
	// Relay (internet) caps: bound memory per server and per room.
	maxRoomsPerRelay = 256
	maxPartsPerRoom  = 16
	maxSecretLen     = 256
	// Stream offer caps: keep room state small and http(s)-only.
	maxStreamURLLen = 512
	maxStreamIDLen  = 128
)

type hostSnapshot struct {
	MediaID  string  `json:"media_id"`
	Paused   bool    `json:"paused"`
	Pos      float64 `json:"pos"`
	Speed    float64 `json:"speed"`
	Duration float64 `json:"duration"`
	Seq      int64   `json:"seq"`
	At       float64 `json:"at"`
	EOF      bool    `json:"eof"`
	// Optional host stream offer. StreamURL is the exact URL
	// clients open (http/https only, room token in query); StreamID is the
	// content identity clients adopt after explicitly accepting the offer.
	StreamURL string `json:"stream_url,omitempty"`
	StreamID  string `json:"stream_id,omitempty"`
}

type participant struct {
	Role  string  `json:"role"`
	Seen  float64 `json:"seen"`
	Media string  `json:"media_id"`
	Ready bool    `json:"ready"`
}

type session struct {
	V        int                    `json:"v"`
	Room     string                 `json:"room"`
	Endpoint string                 `json:"endpoint"`
	HostID   string                 `json:"host_id"`
	Seq      int64                  `json:"seq"`
	Host     hostSnapshot           `json:"host"`
	Parts    map[string]participant `json:"parts"`
}

type action struct {
	Type    string  `json:"type"`
	Pos     float64 `json:"pos,omitempty"`
	Paused  bool    `json:"paused,omitempty"`
	Speed   float64 `json:"speed,omitempty"`
	Seconds float64 `json:"seconds,omitempty"`
	Event   string  `json:"event,omitempty"`
}

type partInfo struct {
	ID    string `json:"id"`
	Role  string `json:"role"`
	Alive bool   `json:"alive"`
	Ready bool   `json:"ready"`
	Match bool   `json:"match"`
}

type response struct {
	V          int           `json:"v"`
	OK         bool          `json:"ok"`
	Code       string        `json:"code,omitempty"`
	Error      string        `json:"error,omitempty"`
	Room       string        `json:"room,omitempty"`
	Role       string        `json:"role,omitempty"`
	Seq        int64         `json:"seq,omitempty"`
	Status     string        `json:"status,omitempty"`
	MediaID    string        `json:"media_id,omitempty"`
	Match      bool          `json:"match,omitempty"`
	Action     *action       `json:"action,omitempty"`
	Host       *hostSnapshot `json:"host,omitempty"`
	Parts      []partInfo    `json:"parts,omitempty"`
	RelayError string        `json:"relay_error,omitempty"`
}

func fail(code, format string, args ...any) {
	out, _ := json.Marshal(response{V: protocolVersion, OK: false, Code: code, Error: fmt.Sprintf(format, args...)})
	fmt.Println(string(out))
	os.Exit(0)
}

func nowSec() float64 { return float64(time.Now().UnixMilli()) / 1000 }

var roomRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{2,31}$`)

func validRoom(r string) bool { return roomRe.MatchString(r) }

// sensitiveQueryKeys are dropped from URL identity so credentials and
// one-time signatures never influence the hash or leave in logs.
var sensitiveQueryKeys = []string{
	"token", "auth", "key", "sig", "signature", "password", "secret",
	"access_token", "api_key", "apikey", "session", "sessionid", "sid",
	"wt", // host-stream token: room-only, must never affect URL identity
}

func sanitizeURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("not a usable URL")
	}
	u.User = nil
	u.Fragment = ""
	u.ForceQuery = false
	q := u.Query()
	for _, k := range sensitiveQueryKeys {
		q.Del(k)
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(k))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(q.Get(k)))
	}
	u.RawQuery = b.String()
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return u.String(), nil
}

func normPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.ToLower(p)
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	return strings.TrimSpace(p)
}

// mediaIdentity hashes the stable local identity. Raw paths/sizes never
// leave this function; only the digest is stored or transmitted.
func mediaIdentity(isURL bool, path string, size, mtime int64, rawURL string) (string, error) {
	h := sha1.New()
	if isURL {
		clean, err := sanitizeURL(rawURL)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "url\x00%s", clean)
		return "url:" + hex.EncodeToString(h.Sum(nil)), nil
	}
	if normPath(path) == "" {
		return "", fmt.Errorf("no media loaded")
	}
	fmt.Fprintf(h, "file\x00%s\x00%d\x00%d", normPath(path), size, mtime)
	return "file:" + hex.EncodeToString(h.Sum(nil)), nil
}

func sessionPath(dir, room string) string {
	return filepath.Join(dir, "kozu-wt-"+room+".json")
}

func loadSession(dir, room string) (*session, string, error) {
	path := sessionPath(dir, room)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, path, err
	}
	if len(raw) > maxMessage {
		return nil, path, fmt.Errorf("session file too large")
	}
	var s session
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, path, fmt.Errorf("corrupt session file")
	}
	if s.V != protocolVersion || s.Room != room {
		return nil, path, fmt.Errorf("unsupported session version")
	}
	if s.Parts == nil {
		s.Parts = map[string]participant{}
	}
	return &s, path, nil
}

func saveSession(path string, s *session) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// Unique tmp per process: two players tick the same room file on the
	// same second, and a shared tmp name turns that into corrupt sessions
	// and failed renames. A short retry covers transient antivirus locks.
	tmp := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	defer os.Remove(tmp)
	var rerr error
	for i := 0; i < 5; i++ {
		if rerr = os.Rename(tmp, path); rerr == nil {
			return nil
		}
		time.Sleep(time.Duration(i+1) * 10 * time.Millisecond)
	}
	return rerr
}

func prune(s *session, now float64) {
	for id, p := range s.Parts {
		if now-p.Seen > partPruneAfter && id != s.HostID {
			delete(s.Parts, id)
		}
	}
}

func defaultSessionDir() string {
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "kozu-watch-together")
	}
	return ""
}

// ---- Host file streaming ----

// streamTokenParam is the query key carrying the room token on stream URLs.
// It is listed in sensitiveQueryKeys so it never affects URL identity.
const streamTokenParam = "wt"

// makeStreamHandler serves exactly one regular file with Range support
// (mpv seeks over HTTP). Only GET/HEAD with the right token succeed;
// wrong tokens get 404 (no existence oracle) and other methods get 405.
func makeStreamHandler(path string, info os.FileInfo, secret string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get(streamTokenParam)), []byte(secret)) != 1 {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		http.ServeContent(w, r, info.Name(), info.ModTime(), f)
	})
}

// splitAdvertiseHost resolves the host part clients dial: explicit
// --advertise wins, otherwise the bound address unless it is a wildcard.
func splitAdvertiseHost(advertise string, ln net.Listener) (string, error) {
	if h := strings.TrimSpace(advertise); h != "" {
		if host, _, err := net.SplitHostPort(h); err == nil {
			h = host
		}
		h = strings.Trim(h, "[]")
		if h == "" {
			return "", fmt.Errorf("empty --advertise host")
		}
		return h, nil
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || addr.IP == nil || addr.IP.IsUnspecified() {
		return "", fmt.Errorf("listening on a wildcard address: pass --advertise PUBLIC-HOST so clients know where to connect")
	}
	return addr.IP.String(), nil
}

func runServeFile(listen, advertise, file, secret, certFile, keyFile string, selfSigned bool) {
	if strings.TrimSpace(secret) == "" {
		fail("bad-request", "serve-file needs --secret (the room secret, or any token you share privately)")
	}
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() {
		fail("bad-request", "serve-file needs a readable regular file: %s", file)
	}
	mediaID, err := mediaIdentity(false, file, info.Size(), info.ModTime().Unix(), "")
	if err != nil {
		fail("bad-request", "cannot identify file: %v", err)
	}
	ln, isTLS, err := openListener(listen, certFile, keyFile, selfSigned)
	if err != nil {
		fail("bad-request", "%v", err)
	}
	host, err := splitAdvertiseHost(advertise, ln)
	if err != nil {
		ln.Close()
		fail("bad-request", "%v", err)
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := 0
	if ta, ok := ln.Addr().(*net.TCPAddr); ok {
		port = ta.Port
	}
	scheme := "http"
	if isTLS {
		scheme = "https"
	}
	streamURL := fmt.Sprintf("%s://%s:%d/stream?%s=%s",
		scheme, host, port, streamTokenParam, url.QueryEscape(secret))
	out, _ := json.Marshal(map[string]any{
		"v": protocolVersion, "ok": true, "url": streamURL, "media_id": mediaID,
	})
	fmt.Println(string(out))
	if err := http.Serve(ln, makeStreamHandler(file, info, secret)); err != nil {
		fmt.Fprintln(os.Stderr, "serve-file stopped:", err)
	}
}

// ---- internet relay ----

type relayPart struct {
	Role  string  `json:"role"`
	Seen  float64 `json:"seen"`
	Media string  `json:"media"`
	Ready bool    `json:"ready"`
}

type relayRoom struct {
	hostID   string
	host     hostSnapshot
	seq      int64
	hostSeen float64 // relay-clock receipt time; skewed client clocks can't wedge rooms
	parts    map[string]relayPart
}

type relayRequest struct {
	V      int          `json:"v"`
	Type   string       `json:"type"`
	Room   string       `json:"room"`
	Secret string       `json:"secret"`
	ID     string       `json:"id"`
	Role   string       `json:"role"`
	Host   hostSnapshot `json:"host"`
	Media  string       `json:"media"`
	Ready  bool         `json:"ready"`
}

type relayPartOut struct {
	ID    string  `json:"id"`
	Role  string  `json:"role"`
	Seen  float64 `json:"seen"`
	Media string  `json:"media"`
	Ready bool    `json:"ready"`
}

type relayResponse struct {
	V      int            `json:"v"`
	OK     bool           `json:"ok"`
	Error  string         `json:"error,omitempty"`
	Room   string         `json:"room,omitempty"`
	Host   hostSnapshot   `json:"host,omitempty"`
	Seq    int64          `json:"seq,omitempty"`
	HostID string         `json:"host_id,omitempty"`
	Parts  []relayPartOut `json:"parts,omitempty"`
}

type relayServer struct {
	mu     sync.Mutex
	rooms  map[string]*relayRoom
	secret string
}

func validHostSnapshot(h hostSnapshot) bool {
	if h.Pos < 0 || h.Speed <= 0 || h.Speed > 16 || len(h.MediaID) > 128 || h.Seq < 0 {
		return false
	}
	return validStreamOffer(h.StreamURL, h.StreamID)
}

// validMediaID accepts only worker-shaped content identities, so a
// --media-id override or a relay offer can never smuggle free text into
// room state or participant rows.
func validMediaID(id string) bool {
	hex40 := ""
	if strings.HasPrefix(id, "file:") {
		hex40 = id[len("file:"):]
	} else if strings.HasPrefix(id, "url:") {
		hex40 = id[len("url:"):]
	} else {
		return false
	}
	if len(hex40) != 40 {
		return false
	}
	for i := 0; i < len(hex40); i++ {
		c := hex40[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// validStreamOffer keeps offers small and http(s)-only. Empty means no
// offer, which is always valid.
func validStreamOffer(rawURL, id string) bool {
	if rawURL == "" && id == "" {
		return true
	}
	if rawURL == "" || id == "" || len(rawURL) > maxStreamURLLen || len(id) > maxStreamIDLen {
		return false
	}
	if !validMediaID(id) {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// handle applies one sync/leave request and returns the authoritative room
// state. Roles resolve here: the room is empty or the host is stale (by the
// relay's own clock) exactly when a host-intent publisher may take over;
// anyone else sees host_id "" (empty) or the live host's id (client).
func (s *relayServer) handle(req relayRequest, now float64) relayResponse {
	refuse := func(err string) relayResponse {
		return relayResponse{V: protocolVersion, Error: err}
	}
	if req.V != protocolVersion || !validRoom(req.Room) || len(req.ID) == 0 || len(req.ID) > 64 {
		return refuse("bad request")
	}
	if s.secret != "" && subtle.ConstantTimeCompare([]byte(req.Secret), []byte(s.secret)) != 1 {
		return refuse("relay refused")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch req.Type {
	case "leave":
		if r, ok := s.rooms[req.Room]; ok {
			delete(r.parts, req.ID)
			if req.ID == r.hostID {
				r.hostID = ""
				r.host = hostSnapshot{}
			}
			if len(r.parts) == 0 {
				delete(s.rooms, req.Room)
			}
		}
		return relayResponse{V: protocolVersion, OK: true, Room: req.Room}
	case "sync":
	default:
		return refuse("bad request")
	}
	if req.Role != "host" && req.Role != "client" {
		return refuse("bad request")
	}
	if req.Role == "host" && !validHostSnapshot(req.Host) {
		return refuse("bad request")
	}
	if len(req.Media) > 128 || len(req.Secret) > maxSecretLen {
		return refuse("bad request")
	}
	r := s.rooms[req.Room]
	if r == nil {
		if len(s.rooms) >= maxRoomsPerRelay {
			return refuse("relay full")
		}
		r = &relayRoom{parts: map[string]relayPart{}}
		s.rooms[req.Room] = r
	}
	if _, ok := r.parts[req.ID]; !ok && len(r.parts) >= maxPartsPerRoom {
		return refuse("room full")
	}
	if r.hostID == "" || now-r.hostSeen > hostStaleAfter {
		r.hostID = ""
		r.host = hostSnapshot{}
		if req.Role == "host" {
			r.hostID = req.ID
		}
	}
	if r.hostID == req.ID && req.Role == "host" {
		r.host = req.Host
		r.seq++
		r.hostSeen = now
	}
	role := req.Role
	if r.hostID != "" && r.hostID != req.ID {
		role = "client" // rival host publisher is demoted; its snapshot is ignored
	}
	r.parts[req.ID] = relayPart{Role: role, Seen: now, Media: req.Media, Ready: req.Ready}
	for id, p := range r.parts {
		if now-p.Seen > partPruneAfter {
			delete(r.parts, id)
		}
	}
	out := relayResponse{V: protocolVersion, OK: true, Room: req.Room, Host: r.host, Seq: r.seq, HostID: r.hostID}
	for id, p := range r.parts {
		out.Parts = append(out.Parts, relayPartOut{ID: id, Role: p.Role, Seen: p.Seen, Media: p.Media, Ready: p.Ready})
	}
	sort.Slice(out.Parts, func(i, j int) bool {
		if out.Parts[i].Role != out.Parts[j].Role {
			return out.Parts[i].Role == "host"
		}
		return out.Parts[i].ID < out.Parts[j].ID
	})
	return out
}

func (s *relayServer) sweep(now float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for room, r := range s.rooms {
		for id, p := range r.parts {
			if now-p.Seen > partPruneAfter {
				delete(r.parts, id)
			}
		}
		if len(r.parts) == 0 {
			delete(s.rooms, room)
		}
	}
}

func serveConn(s *relayServer, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	raw := make([]byte, 0, 4096)
	buf := make([]byte, 4096)
	for {
		n, rerr := conn.Read(buf)
		if n > 0 {
			raw = append(raw, buf[:n]...)
			if len(raw) > maxMessage {
				return
			}
			if i := bytes.IndexByte(raw, '\n'); i >= 0 {
				raw = raw[:i]
				break
			}
		}
		if rerr != nil {
			return
		}
	}
	var req relayRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return
	}
	out, _ := json.Marshal(s.handle(req, nowSec()))
	out = append(out, '\n')
	_, _ = conn.Write(out)
}

// selfSignedCert generates an ephemeral P-256 certificate so TLS relays work
// with zero setup; clients pair it with --tls-insecure. For real privacy
// over the internet use --tls-cert/--tls-key with a proper certificate.
func selfSignedCert() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	host, _ := os.Hostname()
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "kozu-watch-together relay"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(5, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	if host != "" {
		tmpl.DNSNames = append(tmpl.DNSNames, host)
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return tls.X509KeyPair(certPEM, keyPEM)
}

// openListener binds listen and wraps it in TLS when certificates are given.
// Callers fail() on the returned error with their own code.
func openListener(listen, certFile, keyFile string, selfSigned bool) (net.Listener, bool, error) {
	if (certFile == "") != (keyFile == "") {
		return nil, false, fmt.Errorf("serve needs both --tls-cert and --tls-key, or neither")
	}
	if selfSigned && (certFile != "" || keyFile != "") {
		return nil, false, fmt.Errorf("--self-signed conflicts with --tls-cert/--tls-key")
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, false, fmt.Errorf("cannot listen on %s: %v", listen, err)
	}
	if !(selfSigned || certFile != "") {
		return ln, false, nil
	}
	var cert tls.Certificate
	if selfSigned {
		if cert, err = selfSignedCert(); err != nil {
			ln.Close()
			return nil, false, fmt.Errorf("cannot generate certificate: %v", err)
		}
	} else if cert, err = tls.LoadX509KeyPair(certFile, keyFile); err != nil {
		ln.Close()
		return nil, false, fmt.Errorf("cannot load certificate: %v", err)
	}
	return tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}), true, nil
}

func runServe(listen, secret, certFile, keyFile string, selfSigned bool) {
	ln, isTLS, err := openListener(listen, certFile, keyFile, selfSigned)
	if err != nil {
		fail("bad-request", "%v", err)
	}
	srv := &relayServer{rooms: map[string]*relayRoom{}, secret: secret}
	mode := "tcp"
	if isTLS {
		mode = "tls"
	}
	fmt.Fprintf(os.Stderr, "kozu-watch-together relay on %s (%s)\n", ln.Addr(), mode)
	if secret == "" {
		fmt.Fprintln(os.Stderr, "WARNING: no --secret: anyone who reaches this relay can join any room (LAN testing only)")
	}
	go func() {
		for range time.Tick(30 * time.Second) {
			srv.sweep(nowSec())
		}
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			continue
		}
		go serveConn(srv, conn)
	}
}

// relayRoundTrip sends one NDJSON request line and reads one response line.
func relayRoundTrip(endpoint string, insecure bool, req map[string]any) ([]byte, error) {
	addr := strings.TrimSpace(endpoint)
	useTLS := false
	if strings.HasPrefix(strings.ToLower(addr), "tls://") {
		useTLS = true
		addr = addr[len("tls://"):]
	}
	addr = strings.TrimSuffix(addr, "/")
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return nil, fmt.Errorf("endpoint must be host:port")
	}
	var conn net.Conn
	var err error
	dialer := &net.Dialer{Timeout: relayTimeout}
	if useTLS {
		tlsCfg := &tls.Config{InsecureSkipVerify: insecure} //nolint:gosec // opt-in via --tls-insecure for self-signed relays
		if host, _, serr := net.SplitHostPort(addr); serr == nil && tlsCfg.ServerName == "" {
			tlsCfg.ServerName = host
		}
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("relay unreachable: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(relayTimeout))
	raw, _ := json.Marshal(req)
	raw = append(raw, '\n')
	if len(raw) > maxMessage {
		return nil, fmt.Errorf("snapshot too large")
	}
	if _, err := conn.Write(raw); err != nil {
		return nil, fmt.Errorf("relay write failed: %v", err)
	}
	out := make([]byte, 0, 4096)
	buf := make([]byte, 4096)
	for {
		n, rerr := conn.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
			if len(out) > maxMessage {
				return nil, fmt.Errorf("relay response too large")
			}
			if i := bytes.IndexByte(out, '\n'); i >= 0 {
				return out[:i], nil
			}
		}
		if rerr != nil {
			if rerr == io.EOF && len(out) > 0 {
				return out, nil
			}
			return nil, fmt.Errorf("relay read failed: %v", rerr)
		}
	}
}

type relayState struct {
	host   hostSnapshot
	seq    int64
	hostID string
	parts  []relayPartOut
}

// relaySync publishes our snapshot and adopts the relay's authoritative room
// state. Best effort: any failure returns an error for relay_error while the
// local session stays authoritative.
func relaySync(endpoint string, insecure bool, secret, room, id, role string, snap hostSnapshot, media string, ready bool) (*relayState, error) {
	raw, err := relayRoundTrip(endpoint, insecure, map[string]any{
		"v": protocolVersion, "type": "sync", "room": room, "secret": secret,
		"id": id, "role": role, "host": snap, "media": media, "ready": ready,
	})
	if err != nil {
		return nil, err
	}
	var resp relayResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("bad relay response")
	}
	if resp.V != protocolVersion {
		return nil, fmt.Errorf("relay protocol mismatch")
	}
	if !resp.OK {
		if resp.Error == "" {
			resp.Error = "relay refused"
		}
		return nil, fmt.Errorf("%s", resp.Error)
	}
	if len(resp.HostID) > 64 || len(resp.Parts) > maxPartsPerRoom+1 {
		return nil, fmt.Errorf("relay sent invalid room state")
	}
	if resp.HostID != "" && !validHostSnapshot(resp.Host) {
		return nil, fmt.Errorf("relay sent invalid host state")
	}
	for _, p := range resp.Parts {
		if len(p.ID) == 0 || len(p.ID) > 64 || len(p.Media) > 128 {
			return nil, fmt.Errorf("relay sent invalid participant")
		}
	}
	return &relayState{host: resp.Host, seq: resp.Seq, hostID: resp.HostID, parts: resp.Parts}, nil
}

// relayLeave notifies the relay we left so the participant list clears
// immediately instead of aging out. Best effort: errors are ignored.
func relayLeave(endpoint string, insecure bool, secret, room, id string) {
	_, _ = relayRoundTrip(endpoint, insecure, map[string]any{
		"v": protocolVersion, "type": "leave", "room": room, "secret": secret, "id": id,
	})
}

type commonFlags struct {
	room       string
	sessionDir string
	endpoint   string
	secret     string
	insecure   bool
	id         string
	isURL      bool
	path       string
	size       int64
	mtime      int64
	url        string
	paused     bool
	pos        float64
	speed      float64
	duration   float64
	buffering  bool
	eof        bool
	driftTol   float64
	streamURL  string
	streamID   string
	mediaID    string
}

func addCommon(fs *flag.FlagSet, c *commonFlags) {
	fs.StringVar(&c.room, "room", "", "room code")
	fs.StringVar(&c.sessionDir, "session-dir", "", "session/cache directory")
	fs.StringVar(&c.endpoint, "endpoint", "", "relay host:port or tls://host:port (empty = local only)")
	fs.StringVar(&c.secret, "secret", "", "relay secret (request line only, never stored or logged)")
	fs.BoolVar(&c.insecure, "tls-insecure", false, "skip relay TLS verification (self-signed relays)")
	fs.StringVar(&c.id, "id", "", "this participant's id")
	fs.BoolVar(&c.isURL, "is-url", false, "current media is a URL")
	fs.StringVar(&c.path, "path", "", "local media path (never transmitted)")
	fs.Int64Var(&c.size, "size", 0, "local file size in bytes (never transmitted)")
	fs.Int64Var(&c.mtime, "mtime", 0, "local file mtime (never transmitted)")
	fs.StringVar(&c.url, "url", "", "media URL (credentials stripped before hashing)")
	fs.BoolVar(&c.paused, "paused", false, "local paused state")
	fs.Float64Var(&c.pos, "pos", 0, "local playback position in seconds")
	fs.Float64Var(&c.speed, "speed", 1, "local playback speed")
	fs.Float64Var(&c.duration, "duration", 0, "local media duration in seconds")
	fs.BoolVar(&c.buffering, "buffering", false, "local player is buffering")
	fs.BoolVar(&c.eof, "eof", false, "local player reached end of file")
	fs.Float64Var(&c.driftTol, "drift-tol", 1.5, "seek threshold in seconds")
	fs.StringVar(&c.streamURL, "stream-url", "", "host stream offer URL (http/https, published to the room)")
	fs.StringVar(&c.streamID, "stream-id", "", "host stream offer content identity (adopted by clients)")
	fs.StringVar(&c.mediaID, "media-id", "", "adopt an explicit content identity (client accepted a host stream)")
}

func checkCommon(c *commonFlags, needMedia bool) (string, bool) {
	if !validRoom(c.room) {
		fail("bad-request", "room code must be 3-32 chars: letters, digits, dashes")
	}
	if c.sessionDir == "" {
		c.sessionDir = defaultSessionDir()
	}
	if c.sessionDir == "" {
		fail("bad-request", "no session directory (pass --session-dir)")
	}
	if strings.TrimSpace(c.id) == "" || len(c.id) > 64 {
		fail("bad-request", "participant --id is required (max 64 chars)")
	}
	if c.driftTol < 0.2 || c.driftTol > 30 {
		c.driftTol = 1.5
	}
	if len(c.secret) > maxSecretLen {
		fail("bad-request", "relay secret too long")
	}
	if c.speed <= 0 || c.speed > 16 {
		c.speed = 1
	}
	if c.pos < 0 {
		c.pos = 0
	}
	if id := strings.TrimSpace(c.mediaID); id != "" {
		// Client accepted a host stream: adopt the advertised identity so
		// the room sees a match. Lua sets this only after an explicit
		// accept click; it is never derived from untrusted room data here.
		if !validMediaID(id) {
			fail("bad-request", "invalid --media-id (want file:<40 hex> or url:<40 hex>)")
		}
		return id, true
	}
	media, err := mediaIdentity(c.isURL, c.path, c.size, c.mtime, c.url)
	if needMedia && err != nil {
		fail("no-media", "no media loaded in mpv")
	}
	return media, err == nil
}

// relayPartInfos maps a relay presence list onto the menu's participant
// rows, truncating ids exactly like the local path so the "you" marker
// keeps matching.
func relayPartInfos(parts []relayPartOut, hostMedia string, now float64) []partInfo {
	out := make([]partInfo, 0, len(parts))
	for _, rp := range parts {
		short := rp.ID
		if len(short) > 8 {
			short = short[:8]
		}
		role := rp.Role
		if role != "host" && role != "client" {
			role = "client"
		}
		out = append(out, partInfo{
			ID: short, Role: role, Alive: now-rp.Seen <= partPruneAfter,
			Ready: rp.Ready, Match: rp.Media == hostMedia || rp.Media == "",
		})
	}
	return out
}

func snapshotParts(s *session, mine string) []partInfo {
	now := nowSec()
	out := make([]partInfo, 0, len(s.Parts))
	for id, p := range s.Parts {
		short := id
		if len(short) > 8 {
			short = short[:8]
		}
		out = append(out, partInfo{
			ID: short, Role: p.Role, Alive: now-p.Seen <= partPruneAfter,
			Ready: p.Ready, Match: p.Media == s.Host.MediaID || p.Media == "",
		})
		_ = mine
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Role != out[j].Role {
			return out[i].Role == "host"
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// decideAction is the single place remote state turns into a playback
// operation. The allowlist is structural: only pause, seek, speed nudge, or
// notify can ever come out; paths, commands, and file loads cannot.
func decideAction(role string, mine, host hostSnapshot, hostFresh, match, buffering bool, tol float64) *action {
	if role == "host" || !hostFresh || !match || buffering {
		return &action{Type: "none"}
	}
	if mine.Paused != host.Paused {
		return &action{Type: "set-paused", Paused: host.Paused}
	}
	if mine.Speed < host.Speed-0.001 || mine.Speed > host.Speed+0.001 {
		return &action{Type: "set-speed", Speed: host.Speed}
	}
	expected := host.Pos + (nowSec() - host.At)
	if expected < 0 {
		expected = 0
	}
	if host.EOF {
		return &action{Type: "notify", Event: "eof"}
	}
	if mine.EOF {
		return &action{Type: "seek", Pos: expected}
	}
	drift := expected - mine.Pos
	ad := drift
	if ad < 0 {
		ad = -ad
	}
	if ad > tol {
		return &action{Type: "seek", Pos: expected}
	}
	if ad > rateBandLow {
		factor := rateFactor
		if drift < 0 {
			factor = 1 / rateFactor
		}
		secs := ad
		if secs > rateMaxSeconds {
			secs = rateMaxSeconds
		}
		return &action{Type: "rate", Speed: host.Speed * factor, Seconds: secs}
	}
	return &action{Type: "none"}
}

func doSync(s *session, c *commonFlags, media string, haveMedia bool, role string) response {
	now := nowSec()
	p, ok := s.Parts[c.id]
	if !ok {
		fail("not-in-room", "not a participant of room %s (join first)", c.room)
	}
	role = p.Role
	p.Seen = now
	p.Ready = !c.buffering
	if haveMedia {
		p.Media = media
	}
	s.Parts[c.id] = p
	prune(s, now)

	if role == "host" && haveMedia {
		h := s.Host
		posJump := h.Pos - c.pos
		if posJump < 0 {
			posJump = -posJump
		}
		// Scrub untrusted-shaped offers before storing; the relay and Lua
		// validate again before display or load.
		su, si := c.streamURL, c.streamID
		if !validStreamOffer(su, si) {
			su, si = "", ""
		}
		if h.MediaID != media || h.Paused != c.paused || h.Speed != c.speed || h.EOF != c.eof || posJump > 1.0 || h.StreamURL != su || h.StreamID != si {
			s.Seq++
			s.Host = hostSnapshot{
				MediaID: media, Paused: c.paused, Pos: c.pos,
				Speed: c.speed, Duration: c.duration, Seq: s.Seq, At: now, EOF: c.eof,
				StreamURL: su, StreamID: si,
			}
		} else {
			s.Host.At = now
			s.Host.Pos = c.pos
			s.Host.Duration = c.duration
		}
	} else if role == "host" {
		s.Host.At = now
	}

	relayErr := ""
	if strings.TrimSpace(c.endpoint) != "" {
		// A host with nothing loaded still registers (empty media id) so
		// empty-handed rooms exist on the relay; sanitize the zero snapshot
		// into a valid one first. Match logic treats empty host media as
		// "nothing to follow", never as a match.
		snap := s.Host
		if snap.Speed <= 0 || snap.Speed > 16 {
			snap.Speed = 1
		}
		if snap.Pos < 0 {
			snap.Pos = 0
		}
		st, rerr := relaySync(c.endpoint, c.insecure, c.secret, c.room, c.id, p.Role, snap, media, !c.buffering)
		if rerr != nil {
			relayErr = rerr.Error()
		} else {
			// Internet rooms are relay-authoritative: adopt its role, host
			// snapshot, and presence list wholesale. Local files are only a
			// fallback cache for relay outages.
			if st.hostID == c.id {
				p.Role = "host"
			} else {
				p.Role = "client"
			}
			s.HostID = st.hostID
			s.Host = st.host
			s.Seq = st.seq
			s.Parts[c.id] = p
			prune(s, now)
			path := sessionPath(c.sessionDir, c.room)
			if err := saveSession(path, s); err != nil {
				fail("io", "cannot write session: %v", err)
			}
			role = p.Role
			mine := hostSnapshot{MediaID: media, Paused: c.paused, Pos: c.pos, Speed: c.speed, EOF: c.eof}
			hostFresh := now-s.Host.At <= hostStaleAfter
			match := haveMedia && s.Host.MediaID != "" && media == s.Host.MediaID
			status := "synced"
			switch {
			case role == "host":
				status = "hosting"
			case !haveMedia:
				status = "no-media"
			case !hostFresh:
				status = "host-gone"
			case s.Host.MediaID == "":
				status = "host-no-media"
			case !match:
				status = "mismatch"
			}
			return response{
				V: protocolVersion, OK: true, Room: c.room, Role: role, Seq: s.Seq,
				Status: status, MediaID: media, Match: match || role == "host",
				Action: decideAction(role, mine, s.Host, hostFresh, match, c.buffering, c.driftTol),
				Host:   &s.Host, Parts: relayPartInfos(st.parts, s.Host.MediaID, now),
			}
		}
	}

	path := sessionPath(c.sessionDir, c.room)
	if err := saveSession(path, s); err != nil {
		fail("io", "cannot write session: %v", err)
	}

	mine := hostSnapshot{MediaID: media, Paused: c.paused, Pos: c.pos, Speed: c.speed, EOF: c.eof}
	hostFresh := now-s.Host.At <= hostStaleAfter
	match := haveMedia && s.Host.MediaID != "" && media == s.Host.MediaID
	status := "synced"
	switch {
	case role == "host":
		status = "hosting"
	case !haveMedia:
		status = "no-media"
	case !hostFresh:
		status = "host-gone"
	case s.Host.MediaID == "":
		status = "host-no-media"
	case !match:
		status = "mismatch"
	}
	return response{
		V: protocolVersion, OK: true, Room: c.room, Role: role, Seq: s.Seq,
		Status: status, MediaID: media, Match: match || role == "host",
		Action: decideAction(role, mine, s.Host, hostFresh, match, c.buffering, c.driftTol),
		Host:   &s.Host, Parts: snapshotParts(s, c.id), RelayError: relayErr,
	}
}

func emit(r response) {
	r.V = protocolVersion
	out, _ := json.Marshal(r)
	fmt.Println(string(out))
}

func main() {
	if len(os.Args) < 2 {
		fail("bad-request", "usage: host|join|sync|leave|status --room CODE ... | serve --listen ADDR | serve-file --file F --secret S")
	}
	cmd := os.Args[1]
	switch cmd {
	case "host", "join", "sync":
		var c commonFlags
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		addCommon(fs, &c)
		if err := fs.Parse(os.Args[2:]); err != nil {
			os.Exit(2)
		}
		media, haveMedia := checkCommon(&c, false)
		// Hosting and joining without a loaded file is allowed: the
		// participant is present but unpublished until media loads.
		s, _, err := loadSession(c.sessionDir, c.room)
		if err != nil {
			if cmd == "sync" {
				fail("not-in-room", "not a participant of room %s (join first)", c.room)
			}
			if cmd == "join" && strings.TrimSpace(c.endpoint) == "" {
				fail("not-found", "room %s not found locally; the host must create it first", c.room)
			}
			s = &session{V: protocolVersion, Room: c.room, Endpoint: c.endpoint, Parts: map[string]participant{}}
		}
		if _, exists := s.Parts[c.id]; !exists {
			role := "client"
			if cmd == "host" || len(s.Parts) == 0 && cmd == "join" && s.HostID == "" {
				// First participant hosts; explicit host always hosts.
				// A second joiner becomes host only when the room is empty.
				role = "host"
			}
			if cmd == "host" {
				role = "host"
			}
			if strings.TrimSpace(c.endpoint) != "" {
				// Internet rooms are relay-authoritative: host/join only
				// declare intent here; the relay resolves the real role and
				// a join must never seize an empty room as host.
				role = "client"
				if cmd == "host" {
					role = "host"
				}
			}
			s.Parts[c.id] = participant{Role: role, Seen: nowSec(), Media: media, Ready: !c.buffering}
			if role == "host" {
				s.HostID = c.id
			}
		} else if strings.TrimSpace(c.endpoint) != "" && cmd != "sync" {
			// Re-declared intent (switching host/join on the same room).
			pp := s.Parts[c.id]
			pp.Role = "client"
			if cmd == "host" {
				pp.Role = "host"
			}
			s.Parts[c.id] = pp
		}
		emit(doSync(s, &c, media, haveMedia, ""))
	case "leave":
		var c commonFlags
		lfs := flag.NewFlagSet("leave", flag.ContinueOnError)
		lfs.StringVar(&c.room, "room", "", "room code")
		lfs.StringVar(&c.sessionDir, "session-dir", "", "session/cache directory")
		lfs.StringVar(&c.endpoint, "endpoint", "", "relay host:port or tls://host:port")
		lfs.StringVar(&c.secret, "secret", "", "relay secret")
		lfs.BoolVar(&c.insecure, "tls-insecure", false, "skip relay TLS verification")
		lfs.StringVar(&c.id, "id", "", "participant id")
		if err := lfs.Parse(os.Args[2:]); err != nil {
			os.Exit(2)
		}
		if !validRoom(c.room) {
			fail("bad-request", "invalid room code")
		}
		if c.sessionDir == "" {
			c.sessionDir = defaultSessionDir()
		}
		if strings.TrimSpace(c.endpoint) != "" {
			relayLeave(c.endpoint, c.insecure, c.secret, c.room, c.id)
		}
		s, path, err := loadSession(c.sessionDir, c.room)
		if err != nil {
			emit(response{OK: true, Room: c.room, Status: "left"})
			return
		}
		delete(s.Parts, c.id)
		if c.id == s.HostID {
			s.HostID = ""
			s.Host = hostSnapshot{}
		}
		if len(s.Parts) == 0 {
			_ = os.Remove(path)
		} else if err := saveSession(path, s); err != nil {
			fail("io", "cannot write session: %v", err)
		}
		emit(response{OK: true, Room: c.room, Status: "left"})
	case "status":
		var c commonFlags
		sfs := flag.NewFlagSet("status", flag.ContinueOnError)
		sfs.StringVar(&c.room, "room", "", "room code")
		sfs.StringVar(&c.sessionDir, "session-dir", "", "session/cache directory")
		if err := sfs.Parse(os.Args[2:]); err != nil {
			os.Exit(2)
		}
		if !validRoom(c.room) {
			fail("bad-request", "invalid room code")
		}
		if c.sessionDir == "" {
			c.sessionDir = defaultSessionDir()
		}
		s, _, err := loadSession(c.sessionDir, c.room)
		if err != nil {
			emit(response{OK: true, Room: c.room, Status: "idle"})
			return
		}
		prune(s, nowSec())
		emit(response{
			OK: true, Room: c.room, Role: "", Seq: s.Seq,
			Status: "room", Host: &s.Host, Parts: snapshotParts(s, ""),
		})
	default:
		if cmd == "serve" {
			sfs := flag.NewFlagSet("serve", flag.ContinueOnError)
			listen := sfs.String("listen", ":8989", "address to listen on (e.g. 0.0.0.0:8989)")
			secret := sfs.String("secret", "", "pre-shared relay secret (empty = open relay, LAN only)")
			certFile := sfs.String("tls-cert", "", "TLS certificate file (PEM)")
			keyFile := sfs.String("tls-key", "", "TLS key file (PEM)")
			selfSigned := sfs.Bool("self-signed", false, "generate an ephemeral self-signed TLS certificate")
			if err := sfs.Parse(os.Args[2:]); err != nil {
				os.Exit(2)
			}
			runServe(*listen, *secret, *certFile, *keyFile, *selfSigned)
			return
		}
		if cmd == "serve-file" {
			sfs := flag.NewFlagSet("serve-file", flag.ContinueOnError)
			listen := sfs.String("listen", "127.0.0.1:8999", "address to listen on (0.0.0.0:port needs --advertise)")
			advertise := sfs.String("advertise", "", "public host clients dial (default: the bound address)")
			file := sfs.String("file", "", "the single local file to stream (nothing else is served)")
			secret := sfs.String("secret", "", "room token required as ?wt= (never served, never logged)")
			certFile := sfs.String("tls-cert", "", "TLS certificate file (PEM)")
			keyFile := sfs.String("tls-key", "", "TLS key file (PEM)")
			selfSigned := sfs.Bool("self-signed", false, "generate an ephemeral self-signed TLS certificate")
			if err := sfs.Parse(os.Args[2:]); err != nil {
				os.Exit(2)
			}
			runServeFile(*listen, *advertise, *file, *secret, *certFile, *keyFile, *selfSigned)
			return
		}
		fail("bad-request", "unknown command %q (host|join|sync|leave|status|serve|serve-file)", cmd)
	}
}
