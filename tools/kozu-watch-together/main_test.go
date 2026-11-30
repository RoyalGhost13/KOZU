package main

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func mkHost(media string, paused bool, pos, speed float64, at float64) hostSnapshot {
	return hostSnapshot{MediaID: media, Paused: paused, Pos: pos, Speed: speed, Duration: 100, Seq: 7, At: at}
}

func TestDecideAction(t *testing.T) {
	now := nowSec()
	host := mkHost("file:abc", false, 100, 1, now)
	mine := hostSnapshot{MediaID: "file:abc", Paused: false, Pos: 100, Speed: 1}

	if got := decideAction("host", mine, host, true, true, false, 1.5); got.Type != "none" {
		t.Errorf("host must never be corrected, got %v", got.Type)
	}
	if got := decideAction("client", mine, host, false, true, false, 1.5); got.Type != "none" {
		t.Errorf("stale host must yield none, got %v", got.Type)
	}
	if got := decideAction("client", mine, host, true, false, false, 1.5); got.Type != "none" {
		t.Errorf("mismatch must stay unsynchronized, got %v", got.Type)
	}
	if got := decideAction("client", mine, host, true, true, true, 1.5); got.Type != "none" {
		t.Errorf("buffering client must not seek, got %v", got.Type)
	}

	paused := mine
	paused.Paused = true
	if got := decideAction("client", paused, host, true, true, false, 1.5); got.Type != "set-paused" || got.Paused {
		t.Errorf("pause mismatch must unpause, got %+v", got)
	}

	behind := mine
	behind.Pos = 90
	if got := decideAction("client", behind, host, true, true, false, 1.5); got.Type != "seek" || got.Pos < 99 {
		t.Errorf("drift above tol must seek to host, got %+v", got)
	}

	drifted := mine
	drifted.Pos = 100.8
	if got := decideAction("client", drifted, host, true, true, false, 1.5); got.Type != "rate" {
		t.Errorf("small drift must nudge rate, got %+v", got)
	}

	steady := mine
	steady.Pos = 100.1
	if got := decideAction("client", steady, host, true, true, false, 1.5); got.Type != "none" {
		t.Errorf("drift inside dead band must be none, got %v", got.Type)
	}

	fast := mine
	fast.Speed = 2
	if got := decideAction("client", fast, host, true, true, false, 1.5); got.Type != "set-speed" || got.Speed != 1 {
		t.Errorf("speed mismatch must follow host, got %+v", got)
	}

	ended := host
	ended.EOF = true
	if got := decideAction("client", mine, ended, true, true, false, 1.5); got.Type != "notify" {
		t.Errorf("host EOF must notify, got %v", got.Type)
	}

	eofMine := mine
	eofMine.EOF = true
	if got := decideAction("client", eofMine, host, true, true, false, 1.5); got.Type != "seek" {
		t.Errorf("client EOF behind a live host must seek back, got %v", got.Type)
	}

	dup := mkHost("file:abc", false, 100, 1, now)
	dupAgain := decideAction("client", behind, dup, true, true, false, 1.5)
	dupAgain2 := decideAction("client", behind, dup, true, true, false, 1.5)
	if dupAgain.Type != dupAgain2.Type || dupAgain.Pos != dupAgain2.Pos {
		t.Errorf("same input must give same action, got %+v vs %+v", dupAgain, dupAgain2)
	}
}

func TestValidRoom(t *testing.T) {
	for _, good := range []string{"abc", "movie-night-2", "A1-", "xyz-123-ABC"} {
		if !validRoom(good) {
			t.Errorf("room %q should be valid", good)
		}
	}
	for _, bad := range []string{"", "ab", "../x", "a b", "room!", "toolong-room-code-0123456789abcdef", "-ok?"} {
		if validRoom(bad) {
			t.Errorf("room %q should be rejected", bad)
		}
	}
}

func TestMediaIdentity(t *testing.T) {
	a, err := mediaIdentity(false, `C:\Vids\Movie.mkv`, 123, 456, "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := mediaIdentity(false, "c:/vids/movie.mkv", 123, 456, "")
	if a != b {
		t.Errorf("path normalization must be stable: %q vs %q", a, b)
	}
	c, _ := mediaIdentity(false, `C:\Vids\Movie.mkv`, 124, 456, "")
	if a == c {
		t.Error("size change must alter identity")
	}
	u1, err := mediaIdentity(true, "", 0, 0, "https://user:pass@example.com/watch?v=9bZ&token=secret#frag")
	if err != nil {
		t.Fatal(err)
	}
	u2, _ := mediaIdentity(true, "", 0, 0, "https://example.com/watch?v=9bZ")
	if u1 != u2 {
		t.Errorf("credentials, secrets and fragments must not affect identity: %q vs %q", u1, u2)
	}
	if _, err := mediaIdentity(false, "", 0, 0, ""); err == nil {
		t.Error("empty path must fail")
	}
	if _, err := mediaIdentity(true, "", 0, 0, "not a url"); err == nil {
		t.Error("bad URL must fail")
	}
}

func TestPruneKeepsHost(t *testing.T) {
	now := nowSec()
	s := &session{HostID: "h", Parts: map[string]participant{
		"h":    {Role: "host", Seen: now - 1000},
		"gone": {Role: "client", Seen: now - 1000},
		"here": {Role: "client", Seen: now},
	}}
	prune(s, now)
	if _, ok := s.Parts["h"]; !ok {
		t.Error("host must survive pruning")
	}
	if _, ok := s.Parts["gone"]; ok {
		t.Error("stale client must be pruned")
	}
	if _, ok := s.Parts["here"]; !ok {
		t.Error("fresh client must survive")
	}
}

func relayHostReq(id string, pos float64, at float64) relayRequest {
	return relayRequest{V: protocolVersion, Type: "sync", Room: "room-1", ID: id, Role: "host",
		Host:  hostSnapshot{MediaID: "file:x", Paused: false, Pos: pos, Speed: 1, Duration: 100, Seq: 3, At: at},
		Media: "file:x", Ready: true}
}

func relayClientReq(id string) relayRequest {
	return relayRequest{V: protocolVersion, Type: "sync", Room: "room-1", ID: id, Role: "client", Media: "file:x", Ready: true}
}

func findPart(parts []relayPartOut, id string) *relayPartOut {
	for i := range parts {
		if parts[i].ID == id {
			return &parts[i]
		}
	}
	return nil
}

func TestRelayFirstHostWins(t *testing.T) {
	srv := &relayServer{rooms: map[string]*relayRoom{}}
	now := 1000.0
	if r := srv.handle(relayClientReq("c1"), now); !r.OK || r.HostID != "" {
		t.Fatalf("client alone must wait with no host, got %+v", r)
	}
	if r := srv.handle(relayHostReq("h1", 10, now), now); !r.OK || r.HostID != "h1" {
		t.Fatalf("first host publisher must own the room, got %+v", r)
	}
	if r := srv.handle(relayHostReq("h2", 50, now+1), now+1); !r.OK || r.HostID != "h1" {
		t.Fatalf("rival host must be demoted, got %+v", r)
	} else if p := findPart(r.Parts, "h2"); p == nil || p.Role != "client" {
		t.Fatalf("rival must be listed as client, got %+v", r.Parts)
	} else if r.Host.Pos != 10 {
		t.Fatalf("rival snapshot must be ignored, got %+v", r.Host)
	}
	if r := srv.handle(relayClientReq("c1"), now+2); r.HostID != "h1" || r.Host.MediaID != "file:x" {
		t.Fatalf("client must see the live host snapshot, got %+v", r)
	}
}

func TestRelayStaleTakeover(t *testing.T) {
	srv := &relayServer{rooms: map[string]*relayRoom{}}
	now := 1000.0
	srv.handle(relayHostReq("h1", 10, now), now)
	// Host goes quiet past hostStaleAfter: a lone client must not seize the room.
	if r := srv.handle(relayClientReq("c1"), now+hostStaleAfter+1); !r.OK || r.HostID != "" {
		t.Fatalf("stale room must read empty for clients, got %+v", r)
	}
	// A new host publisher takes over; the old host id is gone.
	if r := srv.handle(relayHostReq("h2", 40, now+hostStaleAfter+2), now+hostStaleAfter+2); !r.OK || r.HostID != "h2" {
		t.Fatalf("takeover must assign the new host, got %+v", r)
	}
	// Leaving clears a host immediately instead of aging out.
	lv := relayRequest{V: protocolVersion, Type: "leave", Room: "room-1", ID: "h2"}
	if r := srv.handle(lv, now+hostStaleAfter+3); !r.OK {
		t.Fatalf("leave must succeed, got %+v", r)
	}
	if r := srv.handle(relayClientReq("c1"), now+hostStaleAfter+3); r.HostID != "" {
		t.Fatalf("host must be gone after leave, got %+v", r)
	}
}

func TestRelaySecret(t *testing.T) {
	srv := &relayServer{rooms: map[string]*relayRoom{}, secret: "s3cr3t"}
	bad := relayClientReq("a")
	bad.Secret = "wrong"
	if r := srv.handle(bad, 1); r.OK || r.Error != "relay refused" {
		t.Fatalf("wrong secret must be refused, got %+v", r)
	}
	good := relayClientReq("a")
	good.Secret = "s3cr3t"
	if r := srv.handle(good, 1); !r.OK {
		t.Fatalf("right secret must pass, got %+v", r)
	}
	open := &relayServer{rooms: map[string]*relayRoom{}}
	if r := open.handle(relayClientReq("a"), 1); !r.OK {
		t.Fatalf("secretless relay stays open, got %+v", r)
	}
}

func TestRelayValidation(t *testing.T) {
	srv := &relayServer{rooms: map[string]*relayRoom{}}
	now := 1.0
	cases := []relayRequest{
		{V: 999, Type: "sync", Room: "room-1", ID: "a", Role: "client"},
		{V: 1, Type: "sync", Room: "../x", ID: "a", Role: "client"},
		{V: 1, Type: "bogus", Room: "room-1", ID: "a", Role: "client"},
		{V: 1, Type: "sync", Room: "room-1", ID: "", Role: "client"},
		{V: 1, Type: "sync", Room: "room-1", ID: "a", Role: "admin"},
		{V: 1, Type: "sync", Room: "room-1", ID: "a", Role: "host",
			Host: hostSnapshot{MediaID: "file:x", Speed: 99, At: now}},
	}
	for i, req := range cases {
		if r := srv.handle(req, now); r.OK {
			t.Errorf("case %d must be refused, got %+v", i, r)
		}
	}
	for i := 0; i < maxPartsPerRoom; i++ {
		req := relayClientReq("p")
		req.ID = string(rune('a'+i)) + "xxxxxxxx"
		if r := srv.handle(req, now); !r.OK {
			t.Fatalf("room must accept %d participants", maxPartsPerRoom)
		}
	}
	full := relayClientReq("overflow-1")
	if r := srv.handle(full, now); r.OK || r.Error != "room full" {
		t.Errorf("overfull room must refuse, got %+v", r)
	}
}

func startTestRelay(t *testing.T, srv *relayServer, useTLS bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if useTLS {
		cert, err := selfSignedCert()
		if err != nil {
			t.Fatal(err)
		}
		ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}})
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveConn(srv, conn)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String()
}

func TestRelayWireTCP(t *testing.T) {
	srv := &relayServer{rooms: map[string]*relayRoom{}, secret: "pw"}
	addr := startTestRelay(t, srv, false)
	now := nowSec()
	snap := hostSnapshot{MediaID: "file:m", Pos: 5, Speed: 1, Duration: 60, Seq: 1, At: now}
	if _, err := relaySync(addr, false, "nope", "net-room", "h1", "host", snap, "file:m", true); err == nil {
		t.Fatal("wrong secret must fail over the wire")
	}
	st, err := relaySync(addr, false, "pw", "net-room", "h1", "host", snap, "file:m", true)
	if err != nil || st.hostID != "h1" {
		t.Fatalf("host must register, err=%v state=%+v", err, st)
	}
	st2, err := relaySync(addr, false, "pw", "net-room", "c9", "client", hostSnapshot{}, "file:m", true)
	if err != nil {
		t.Fatal(err)
	}
	if st2.hostID != "h1" || st2.host.MediaID != "file:m" {
		t.Fatalf("client must adopt the relay host, got %+v", st2)
	}
	if len(st2.parts) != 2 {
		t.Fatalf("both peers must be visible, got %+v", st2.parts)
	}
	relayLeave(addr, false, "pw", "net-room", "h1")
	st3, err := relaySync(addr, false, "pw", "net-room", "c9", "client", hostSnapshot{}, "file:m", true)
	if err != nil || st3.hostID != "" {
		t.Fatalf("host must be gone after leave, err=%v state=%+v", err, st3)
	}
	// Garbage line gets no response, just a closed connection.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = conn.Write([]byte("garbage\n"))
	buf := make([]byte, 1024)
	n, _ := conn.Read(buf)
	if n != 0 {
		t.Fatalf("garbage must get no response, got %q", buf[:n])
	}
}

func TestRelayWireTLS(t *testing.T) {
	srv := &relayServer{rooms: map[string]*relayRoom{}}
	addr := startTestRelay(t, srv, true)
	snap := hostSnapshot{MediaID: "file:m", Pos: 5, Speed: 1, Duration: 60, Seq: 1, At: nowSec()}
	st, err := relaySync("tls://"+addr, true, "", "tls-room", "h1", "host", snap, "file:m", true)
	if err != nil || st.hostID != "h1" {
		t.Fatalf("self-signed TLS round trip must work, err=%v state=%+v", err, st)
	}
}

func TestValidStreamOffer(t *testing.T) {
	id := "file:" + strings.Repeat("a", 40)
	if !validStreamOffer("", "") {
		t.Error("empty offer must be valid (no offer)")
	}
	if !validStreamOffer("http://192.168.1.5:8999/stream?wt=x", id) {
		t.Error("http offer with good id must be valid")
	}
	if !validStreamOffer("https://example.com:8999/stream?wt=x", "url:"+strings.Repeat("b", 40)) {
		t.Error("https offer with good url id must be valid")
	}
	bad := [][2]string{
		{"http://h/stream", ""},              // id required with url
		{"", id},                             // url required with id
		{"javascript:alert(1)", id},          // scheme allowlist
		{"ftp://h:21/stream?wt=x", id},       // scheme allowlist
		{"http://h/stream?wt=x", "nope"},     // id shape
		{"http://h/stream?wt=x", "file:xyz"}, // id hex
		{"http://h/stream?wt=x", "file:" + strings.Repeat("a", 39)},
		{"http://" + strings.Repeat("h", 600), id}, // length cap
	}
	for i, c := range bad {
		if validStreamOffer(c[0], c[1]) {
			t.Errorf("case %d must be refused", i)
		}
	}
	// Host snapshots carry the offer through relay validation.
	snap := mkHost(id, false, 10, 1, nowSec())
	snap.StreamURL = "javascript:alert(1)"
	snap.StreamID = id
	if validHostSnapshot(snap) {
		t.Error("snapshot with non-http offer must be invalid")
	}
	snap.StreamURL = "http://127.0.0.1:8999/stream?wt=x"
	if !validHostSnapshot(snap) {
		t.Error("snapshot with http offer must stay valid")
	}
}

func TestWtStrippedFromIdentity(t *testing.T) {
	a, err := mediaIdentity(true, "", 0, 0, "http://192.168.1.5:8999/stream?v=9bZ&wt=s3cr3t")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := mediaIdentity(true, "", 0, 0, "http://192.168.1.5:8999/stream?v=9bZ")
	if a != b {
		t.Errorf("stream token must not affect identity: %q vs %q", a, b)
	}
}

func TestMediaIDOverride(t *testing.T) {
	id := "file:" + strings.Repeat("c", 40)
	c := &commonFlags{room: "abc", sessionDir: t.TempDir(), id: "p1", mediaID: id}
	media, have := checkCommon(c, true)
	if !have || media != id {
		t.Fatalf("valid --media-id must be adopted, got %q,%v", media, have)
	}
	for _, bad := range []string{"file:xyz", "url:" + strings.Repeat("g", 40), "plain", id + "00"} {
		if validMediaID(bad) {
			t.Errorf("--media-id %q must be refused", bad)
		}
	}
}

func writeStreamFixture(t *testing.T, size int) string {
	t.Helper()
	body := make([]byte, size)
	for i := range body {
		body[i] = byte('a' + i%26)
	}
	path := t.TempDir() + string(os.PathSeparator) + "movie.mkv"
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStreamHandlerGate(t *testing.T) {
	path := writeStreamFixture(t, 4096)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(makeStreamHandler(path, info, "tok"))
	defer srv.Close()
	full, _ := os.ReadFile(path)

	if r, _ := http.Get(srv.URL + "/anything"); r.StatusCode != http.StatusNotFound {
		r.Body.Close()
		t.Errorf("missing token must 404, got %d", r.StatusCode)
	} else {
		r.Body.Close()
	}
	if r, _ := http.Get(srv.URL + "/stream?wt=wrong"); r.StatusCode != http.StatusNotFound {
		r.Body.Close()
		t.Errorf("wrong token must 404, got %d", r.StatusCode)
	} else {
		r.Body.Close()
	}
	r, err := http.Get(srv.URL + "/stream?wt=tok")
	if err != nil || r.StatusCode != http.StatusOK {
		t.Fatalf("right token must 200, got %v %v", r, err)
	}
	got, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if string(got) != string(full) {
		t.Error("full body must match the file exactly")
	}
	if r.Header.Get("Accept-Ranges") != "bytes" {
		t.Error("server must advertise Accept-Ranges for seeking")
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/stream?wt=tok", nil)
	req.Header.Set("Range", "bytes=0-99")
	rr, err := http.DefaultClient.Do(req)
	if err != nil || rr.StatusCode != http.StatusPartialContent {
		t.Fatalf("range request must 206, got %v %v", rr, err)
	}
	part, _ := io.ReadAll(rr.Body)
	rr.Body.Close()
	if string(part) != string(full[:100]) {
		t.Error("range body must be the requested bytes")
	}

	hreq, _ := http.NewRequest(http.MethodHead, srv.URL+"/stream?wt=tok", nil)
	hr, err := http.DefaultClient.Do(hreq)
	if err != nil || hr.StatusCode != http.StatusOK {
		t.Fatalf("HEAD must 200, got %v %v", hr, err)
	}
	hr.Body.Close()

	preq, _ := http.NewRequest(http.MethodPost, srv.URL+"/stream?wt=tok", nil)
	pr, err := http.DefaultClient.Do(preq)
	if err != nil {
		t.Fatal(err)
	}
	pr.Body.Close()
	if pr.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST must 405, got %d", pr.StatusCode)
	}
}

func TestSplitAdvertiseHost(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if h, err := splitAdvertiseHost("", ln); err != nil || h != "127.0.0.1" {
		t.Errorf("loopback bind must advertise itself, got %q,%v", h, err)
	}
	if h, err := splitAdvertiseHost("public.example:8999", ln); err != nil || h != "public.example" {
		t.Errorf("explicit advertise must win, got %q,%v", h, err)
	}
	wild, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer wild.Close()
	if _, err := splitAdvertiseHost("", wild); err == nil {
		t.Error("wildcard bind without --advertise must fail loudly")
	}
}

// A host publishes an offer, the room stores it, and a client adopting the advertised identity matches.
func TestDoSyncStreamOffer(t *testing.T) {
	media := "file:" + strings.Repeat("d", 40)
	url := "http://127.0.0.1:8999/stream?wt=tok"
	hs := &session{V: protocolVersion, Room: "stream-room",
		Parts: map[string]participant{"host-abc": {Role: "host", Seen: nowSec(), Media: media, Ready: true}}}
	hc := &commonFlags{room: "stream-room", sessionDir: t.TempDir(),
		id: "host-abc", pos: 100, speed: 1, driftTol: 1.5, streamURL: url, streamID: media}
	rh := doSync(hs, hc, media, true, "")
	if rh.Host == nil || rh.Host.StreamURL != url || rh.Host.StreamID != media {
		t.Fatalf("host offer must be stored in the snapshot, got %+v", rh.Host)
	}
	// Garbage offers are scrubbed, never stored.
	hc2 := &commonFlags{room: "stream-room", sessionDir: t.TempDir(),
		id: "host-abc", pos: 100, speed: 1, driftTol: 1.5,
		streamURL: "javascript:alert(1)", streamID: media}
	rh2 := doSync(hs, hc2, media, true, "")
	if rh2.Host == nil || rh2.Host.StreamURL != "" || rh2.Host.StreamID != "" {
		t.Fatalf("bad offer must be scrubbed, got %+v", rh2.Host)
	}
	// Client adopting the advertised identity (via --media-id upstream)
	// matches and gets synced like a local-file peer.
	cs := &session{V: protocolVersion, Room: "stream-room", HostID: "host-abc",
		Host:  hostSnapshot{MediaID: media, Paused: false, Pos: 100, Speed: 1, Duration: 200, At: nowSec(), StreamURL: url, StreamID: media},
		Parts: map[string]participant{"client-xyz": {Role: "client", Seen: nowSec(), Media: media, Ready: true}}}
	cc := &commonFlags{room: "stream-room", sessionDir: t.TempDir(),
		id: "client-xyz", pos: 100, speed: 1, driftTol: 1.5}
	rc := doSync(cs, cc, media, true, "")
	if !rc.Match || rc.Status == "mismatch" {
		t.Fatalf("adopted identity must match, got %+v", rc)
	}
}

// TestDoSyncNoMedia: hosting and joining without a loaded file is allowed;
// the room sees presence, nobody publishes, nobody is corrected.
func TestDoSyncNoMedia(t *testing.T) {
	srv := &relayServer{rooms: map[string]*relayRoom{}}
	addr := startTestRelay(t, srv, false)
	hs := &session{V: protocolVersion, Room: "nomedia",
		Parts: map[string]participant{"h1": {Role: "host", Seen: nowSec(), Media: "", Ready: true}}}
	hc := &commonFlags{room: "nomedia", sessionDir: t.TempDir(), endpoint: addr, id: "h1", driftTol: 1.5}
	if rh := doSync(hs, hc, "", false, ""); rh.Role != "host" || rh.Status != "hosting" {
		t.Fatalf("medialess host must host, got %+v", rh)
	}
	// A client with a real file against an empty-handed host gets
	// host-no-media (not mismatch), and no correction.
	cs := &session{V: protocolVersion, Room: "nomedia",
		Parts: map[string]participant{"c1": {Role: "client", Seen: nowSec(), Media: "file:real", Ready: true}}}
	cc := &commonFlags{room: "nomedia", sessionDir: t.TempDir(), endpoint: addr, id: "c1", driftTol: 1.5}
	rc := doSync(cs, cc, "file:real", true, "")
	if rc.Role != "client" || rc.Status != "host-no-media" {
		t.Fatalf("client against medialess host must read host-no-media, got %+v", rc)
	}
	if rc.Action == nil || rc.Action.Type != "none" {
		t.Fatalf("client against medialess host must get no action, got %+v", rc.Action)
	}
	// A client with nothing loaded waits as no-media.
	cs.Parts["c2"] = participant{Role: "client", Seen: nowSec(), Media: "", Ready: true}
	cc2 := &commonFlags{room: "nomedia", sessionDir: cc.sessionDir, endpoint: addr, id: "c2", driftTol: 1.5}
	rc2 := doSync(cs, cc2, "", false, "")
	if rc2.Role != "client" || rc2.Status != "no-media" {
		t.Fatalf("medialess joiner must wait as no-media, got %+v", rc2)
	}
}

// TestDoSyncAdoptsRelayRole is the internet proof: two session dirs share
// nothing, yet the joiner adopts client and gets a seek correction.
func TestDoSyncAdoptsRelayRole(t *testing.T) {
	srv := &relayServer{rooms: map[string]*relayRoom{}}
	addr := startTestRelay(t, srv, false)
	media := "file:nettest"
	hs := &session{V: protocolVersion, Room: "adopt-room",
		Parts: map[string]participant{"host-abc": {Role: "host", Seen: nowSec(), Media: media, Ready: true}}}
	hc := &commonFlags{room: "adopt-room", sessionDir: t.TempDir(), endpoint: addr,
		id: "host-abc", pos: 100, speed: 1, driftTol: 1.5}
	if rh := doSync(hs, hc, media, true, ""); rh.Role != "host" || rh.Status != "hosting" {
		t.Fatalf("host must stay host, got %+v", rh)
	}
	cs := &session{V: protocolVersion, Room: "adopt-room",
		Parts: map[string]participant{"client-xyz": {Role: "client", Seen: nowSec(), Media: media, Ready: true}}}
	cc := &commonFlags{room: "adopt-room", sessionDir: t.TempDir(), endpoint: addr,
		id: "client-xyz", pos: 0, speed: 1, driftTol: 1.5}
	rc := doSync(cs, cc, media, true, "")
	if rc.Role != "client" {
		t.Fatalf("joiner must adopt client from the relay, got %+v", rc)
	}
	if rc.Action == nil || rc.Action.Type != "seek" {
		t.Fatalf("joiner at 0 behind host at 100 must seek, got %+v", rc.Action)
	}
	if len(rc.Parts) != 2 {
		t.Fatalf("both peers must be visible across machines, got %+v", rc.Parts)
	}
}
