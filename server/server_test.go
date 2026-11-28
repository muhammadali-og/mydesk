package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
)

func newTestServer(t *testing.T, dir, key string) (*Server, *httptest.Server) {
	t.Helper()
	s, err := newServer(Config{DataDir: dir, Key: key}, fstest.MapFS{"index.html": {Data: []byte("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(func() { ts.Close(); s.Close() })
	return s, ts
}

func wsURL(ts *httptest.Server, path string) string {
	return "ws" + strings.TrimPrefix(ts.URL, "http") + path
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func pubB64(t *testing.T, k *ecdsa.PrivateKey) string {
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

func sign(t *testing.T, k *ecdsa.PrivateKey, nonce []byte) string {
	sum := sha256.Sum256(append([]byte(registerContext), nonce...))
	r, s, err := ecdsa.Sign(rand.Reader, k, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return base64.StdEncoding.EncodeToString(sig)
}

func wsSendJSON(t *testing.T, ctx context.Context, c *websocket.Conn, v any) {
	b, _ := json.Marshal(v)
	if err := c.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

func wsRecvJSON(t *testing.T, ctx context.Context, c *websocket.Conn) map[string]any {
	t.Helper()
	typ, b, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if typ != websocket.MessageText {
		t.Fatalf("expected text message, got binary")
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// registerHost runs the register flow. When tamper is set the signature is corrupted.
func registerHost(t *testing.T, ts *httptest.Server, key string, k *ecdsa.PrivateKey, tamper bool) (*websocket.Conn, map[string]any) {
	t.Helper()
	ctx := ctxT(t)
	c, _, err := websocket.Dial(ctx, wsURL(ts, "/host"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	wsSendJSON(t, ctx, c, map[string]string{"t": "register", "pub": pubB64(t, k), "name": "TEST-PC", "key": key, "ver": "2.0.0"})
	ch := wsRecvJSON(t, ctx, c)
	if ch["t"] != "challenge" {
		return c, ch
	}
	nonce, _ := base64.StdEncoding.DecodeString(ch["nonce"].(string))
	if len(nonce) != 32 {
		t.Fatalf("nonce len %d", len(nonce))
	}
	if tamper {
		nonce[0] ^= 0xff
	}
	wsSendJSON(t, ctx, c, map[string]string{"t": "prove", "sig": sign(t, k, nonce)})
	return c, wsRecvJSON(t, ctx, c)
}

func postJSON(t *testing.T, url string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

func TestInfoAndCORS(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "secret")
	resp, err := http.Get(ts.URL + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	if m["name"] != "mydesk-server" || m["needKey"] != true || m["version"] != "2.0.0" {
		t.Fatalf("info: %v", m)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("missing CORS header")
	}
	req, _ := http.NewRequest(http.MethodOptions, ts.URL+"/api/connect", nil)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != 204 {
		t.Fatalf("OPTIONS status %d", r2.StatusCode)
	}
	r3, _ := http.Get(ts.URL + "/")
	r3.Body.Close()
	if r3.Header.Get("X-Frame-Options") != "DENY" || r3.Header.Get("Content-Security-Policy") == "" {
		t.Fatal("static security headers missing")
	}
}

func TestRegisterHappyPath(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "")
	_, m := registerHost(t, ts, "", newKey(t), false)
	if m["t"] != "registered" {
		t.Fatalf("got %v", m)
	}
	id := m["id"].(string)
	if !validID(id) {
		t.Fatalf("bad id %q", id)
	}
}

func TestRegisterBadSignature(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "")
	_, m := registerHost(t, ts, "", newKey(t), true)
	if m["t"] != "error" {
		t.Fatalf("expected error, got %v", m)
	}
}

func TestRegisterRejectsNonP256(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "")
	ctx := ctxT(t)
	c, _, err := websocket.Dial(ctx, wsURL(ts, "/host"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	k, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	wsSendJSON(t, ctx, c, map[string]string{"t": "register", "pub": base64.StdEncoding.EncodeToString(der)})
	if m := wsRecvJSON(t, ctx, c); m["t"] != "error" {
		t.Fatalf("expected error, got %v", m)
	}
}

func TestRegisterWrongServerKey(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "right")
	_, m := registerHost(t, ts, "wrong", newKey(t), false)
	if m["t"] != "error" || m["msg"] != "invalid server key" {
		t.Fatalf("got %v", m)
	}
	_, m = registerHost(t, ts, "right", newKey(t), false)
	if m["t"] != "registered" {
		t.Fatalf("got %v", m)
	}
}

func TestSameKeySameIDAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	k := newKey(t)
	s1, ts1 := newTestServer(t, dir, "")
	_, m1 := registerHost(t, ts1, "", k, false)
	ts1.Close()
	s1.Close()

	_, ts2 := newTestServer(t, dir, "")
	_, m2 := registerHost(t, ts2, "", k, false)
	if m1["id"] == nil || m1["id"] != m2["id"] {
		t.Fatalf("ids differ: %v vs %v", m1, m2)
	}
	_, m3 := registerHost(t, ts2, "", newKey(t), false)
	if m3["id"] == m1["id"] {
		t.Fatal("different keys must get different IDs")
	}
}

func TestConnectOfflineIs404(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "")
	code, m := postJSON(t, ts.URL+"/api/connect", map[string]string{"id": "123456789", "name": "x"})
	if code != 404 || m["error"] == nil {
		t.Fatalf("got %d %v", code, m)
	}
	code, _ = postJSON(t, ts.URL+"/api/connect", map[string]string{"id": "12ab", "name": "x"})
	if code != 400 {
		t.Fatalf("bad id: got %d", code)
	}
}

func TestPresence(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "")
	_, m := registerHost(t, ts, "", newKey(t), false)
	id := m["id"].(string)
	code, res := postJSON(t, ts.URL+"/api/presence", map[string]any{"ids": []string{id, "987654321", "bogus"}})
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	on := res["online"].(map[string]any)
	if on[id] != true || on["987654321"] != false || on["bogus"] != false {
		t.Fatalf("online map: %v", on)
	}
}

func TestNewestRegistrationWins(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "")
	k := newKey(t)
	old, m := registerHost(t, ts, "", k, false)
	_, m2 := registerHost(t, ts, "", k, false)
	if m["id"] != m2["id"] {
		t.Fatal("id changed")
	}
	ctx := ctxT(t)
	if _, _, err := old.Read(ctx); err == nil {
		t.Fatal("old connection should have been closed")
	}
}

func attachRelay(t *testing.T, ts *httptest.Server, sid, role string) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.Dial(ctxT(t), wsURL(ts, "/relay?sid="+sid+"&role="+role), nil)
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadLimit(8 << 20)
	t.Cleanup(func() { c.CloseNow() })
	return c
}

func TestFullRelayFlow(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "")
	host, m := registerHost(t, ts, "", newKey(t), false)
	id := m["id"].(string)
	ctx := ctxT(t)

	code, res := postJSON(t, ts.URL+"/api/connect", map[string]string{"id": id, "name": "Ali's\x00 phone"})
	if code != 200 {
		t.Fatalf("connect: %d %v", code, res)
	}
	sid := res["sid"].(string)
	if len(sid) != 22 || res["name"] != "TEST-PC" || res["pub"] == "" {
		t.Fatalf("connect resp: %v", res)
	}
	inc := wsRecvJSON(t, ctx, host)
	from := inc["from"].(map[string]any)
	if inc["t"] != "incoming" || inc["sid"] != sid || from["ip"] != "127.0.0.1" || from["name"] != "Ali's phone" {
		t.Fatalf("incoming: %v", inc)
	}

	hr := attachRelay(t, ts, sid, "host")
	cl := attachRelay(t, ts, sid, "client")
	for _, c := range []*websocket.Conn{hr, cl} {
		if p := wsRecvJSON(t, ctx, c); p["t"] != "paired" {
			t.Fatalf("expected paired, got %v", p)
		}
	}

	// Text from a peer is never forwarded; binary is, verbatim and in order.
	if err := cl.Write(ctx, websocket.MessageText, []byte(`{"t":"evil"}`)); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 1<<20)
	rand.Read(big)
	msgs := [][]byte{{0x01, 'a'}, big, {0x10, 1, 2, 3}}
	for _, b := range msgs {
		if err := cl.Write(ctx, websocket.MessageBinary, b); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range msgs {
		typ, got, err := hr.Read(ctx)
		if err != nil || typ != websocket.MessageBinary || !bytes.Equal(got, want) {
			t.Fatalf("c->h msg %d mismatch (err=%v typ=%v len=%d)", i, err, typ, len(got))
		}
	}
	for i, want := range [][]byte{big, {0x02}} {
		if err := hr.Write(ctx, websocket.MessageBinary, want); err != nil {
			t.Fatal(err)
		}
		typ, got, err := cl.Read(ctx)
		if err != nil || typ != websocket.MessageBinary || !bytes.Equal(got, want) {
			t.Fatalf("h->c msg %d mismatch (err=%v)", i, err)
		}
	}

	// Closing one side closes the other.
	_ = cl.Close(websocket.StatusNormalClosure, "bye")
	if _, _, err := hr.Read(ctx); err == nil {
		t.Fatal("host side should be closed")
	}

	// The sid cannot be reused.
	c := attachRelay(t, ts, sid, "client")
	if m := wsRecvJSON(t, ctx, c); m["t"] != "error" {
		t.Fatalf("reuse: %v", m)
	}
}

func TestRelayUnknownSid(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "")
	ctx := ctxT(t)
	c := attachRelay(t, ts, "nope", "client")
	if m := wsRecvJSON(t, ctx, c); m["t"] != "error" {
		t.Fatalf("got %v", m)
	}
	if _, _, err := c.Read(ctx); err == nil {
		t.Fatal("expected close")
	}
}

func TestRelayDuplicateRoleAndTimeout(t *testing.T) {
	old := pendingTTL
	pendingTTL = 700 * time.Millisecond
	defer func() { pendingTTL = old }()
	s, ts := newTestServer(t, t.TempDir(), "")
	ctx := ctxT(t)
	s.hub.newPending("sidA", "123456789", "127.0.0.1")

	first := attachRelay(t, ts, "sidA", "host")
	dup := attachRelay(t, ts, "sidA", "host")
	if m := wsRecvJSON(t, ctx, dup); m["t"] != "error" {
		t.Fatalf("dup: %v", m)
	}
	m := wsRecvJSON(t, ctx, first)
	if m["t"] != "error" {
		t.Fatalf("timeout: %v", m)
	}
}

func TestRateLimitConnect(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "")
	var last int
	var m map[string]any
	for i := 0; i < 31; i++ {
		last, m = postJSON(t, ts.URL+"/api/connect", map[string]string{"id": "123456789"})
		if i < 30 && last == 429 {
			t.Fatalf("limited too early at %d", i)
		}
	}
	if last != 429 || m["retry_after"] == nil {
		t.Fatalf("expected 429 with retry_after, got %d %v", last, m)
	}
}

func TestClientIPRules(t *testing.T) {
	s := &Server{}
	mk := func(remote string, hdrs ...string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		for i := 0; i+1 < len(hdrs); i += 2 {
			r.Header.Set(hdrs[i], hdrs[i+1])
		}
		return r
	}
	xff := "X-Forwarded-For"
	cf := "Cf-Connecting-Ip"
	// Rightmost XFF entry wins; the leftmost is client-controlled.
	if got := s.clientIP(mk("127.0.0.1:1", xff, "6.6.6.6, 9.9.9.9, 1.1.1.1")); got != "1.1.1.1" {
		t.Fatalf("loopback rightmost: %s", got)
	}
	if got := s.clientIP(mk("127.0.0.1:1", xff, "not-an-ip")); got != "127.0.0.1" {
		t.Fatalf("invalid xff: %s", got)
	}
	if got := s.clientIP(mk("127.0.0.1:1", cf, "bogus", xff, "1.1.1.1")); got != "127.0.0.1" {
		t.Fatalf("invalid cf: %s", got)
	}
	if got := s.clientIP(mk("[::1]:1", cf, "2.2.2.2", xff, "1.1.1.1")); got != "2.2.2.2" {
		t.Fatalf("loopback cf: %s", got)
	}
	// Untrusted peer: spoofed headers are ignored.
	if got := s.clientIP(mk("8.8.8.8:1", xff, "9.9.9.9")); got != "8.8.8.8" {
		t.Fatalf("untrusted xff: %s", got)
	}
	if got := s.clientIP(mk("8.8.8.8:1", cf, "7.7.7.7", xff, "9.9.9.9")); got != "8.8.8.8" {
		t.Fatalf("spoofed cf from non-loopback: %s", got)
	}
	s.cfg.TrustProxy = true
	if got := s.clientIP(mk("8.8.8.8:1", xff, "6.6.6.6, 9.9.9.9")); got != "9.9.9.9" {
		t.Fatalf("trust-proxy rightmost: %s", got)
	}
	if got := s.clientIP(mk("8.8.8.8:1", cf, "7.7.7.7", xff, "9.9.9.9")); got != "7.7.7.7" {
		t.Fatalf("trust-proxy cf: %s", got)
	}
}

func TestPendingCapPerHost(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "")
	_, m := registerHost(t, ts, "", newKey(t), false)
	id := m["id"].(string)
	for i := 0; i < maxPendingPerHost; i++ {
		if code, res := postJSON(t, ts.URL+"/api/connect", map[string]string{"id": id}); code != 200 {
			t.Fatalf("connect %d: %d %v", i, code, res)
		}
	}
	code, res := postJSON(t, ts.URL+"/api/connect", map[string]string{"id": id})
	if code != 429 || res["error"] == nil {
		t.Fatalf("expected 429 over per-host pending cap, got %d %v", code, res)
	}
}

func TestRelayPerIPPairingCap(t *testing.T) {
	_, ts := newTestServer(t, t.TempDir(), "")
	_, m := registerHost(t, ts, "", newKey(t), false)
	id := m["id"].(string)
	ctx := ctxT(t)
	for i := 0; i < maxRelaysPerIP; i++ {
		code, res := postJSON(t, ts.URL+"/api/connect", map[string]string{"id": id})
		if code != 200 {
			t.Fatalf("connect %d: %d %v", i, code, res)
		}
		sid := res["sid"].(string)
		h := attachRelay(t, ts, sid, "host")
		c := attachRelay(t, ts, sid, "client")
		for _, conn := range []*websocket.Conn{h, c} {
			if got := wsRecvJSON(t, ctx, conn); got["t"] != "paired" {
				t.Fatalf("pair %d: %v", i, got)
			}
		}
	}
	code, res := postJSON(t, ts.URL+"/api/connect", map[string]string{"id": id})
	if code != 503 || res["error"] == nil {
		t.Fatalf("expected 503 over per-IP relay cap, got %d %v", code, res)
	}
}

func TestRegistryCapsAndThrottle(t *testing.T) {
	dir := t.TempDir()
	r, err := openRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	d, err := r.Register("pubA", "one")
	if err != nil {
		t.Fatal(err)
	}
	st1, _ := os.Stat(r.path)
	time.Sleep(20 * time.Millisecond)
	if _, err := r.Register("pubA", "one"); err != nil { // lastSeen-only: no write
		t.Fatal(err)
	}
	r.Touch(d.ID)
	if st2, _ := os.Stat(r.path); !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatal("lastSeen update rewrote devices.json within the throttle window")
	}
	if _, err := r.Register("pubA", "renamed"); err != nil { // name change saves
		t.Fatal(err)
	}
	if st3, _ := os.Stat(r.path); st3.ModTime().Equal(st1.ModTime()) {
		t.Fatal("rename should save immediately")
	}
	// Prune: stale device is dropped at open, fresh one kept.
	r.mu.Lock()
	r.devices[d.ID].LastSeen = time.Now().Add(-deviceRetention - time.Hour)
	r.devices["999999999"] = &Device{ID: "999999999", Pub: "pubB", LastSeen: time.Now()}
	_ = r.saveLocked()
	r.mu.Unlock()
	r2, err := openRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r2.Get(d.ID); ok {
		t.Fatal("stale device should be pruned")
	}
	if _, ok := r2.Get("999999999"); !ok {
		t.Fatal("fresh device should be kept")
	}
	// Device cap.
	r2.mu.Lock()
	for i := len(r2.devices); i < maxDevices; i++ {
		id := "1" + strconv.Itoa(10000000+i)
		r2.devices[id] = &Device{ID: id, Pub: "p" + id}
	}
	r2.mu.Unlock()
	if _, err := r2.Register("pubNew", "x"); !errors.Is(err, errServerFull) {
		t.Fatalf("expected errServerFull, got %v", err)
	}
	if _, err := r2.Register("pubB", ""); err != nil {
		t.Fatalf("existing device must still register when full: %v", err)
	}
}
