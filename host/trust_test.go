package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- helpers ----------

// newTrustServer is a host with its own config folder and a fake wall clock.
func newTrustServer(t *testing.T, opts options) (*server, func(time.Duration)) {
	t.Helper()
	cfg, err := loadConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	auth := newAuthManager(cfg)
	var mu sync.Mutex
	now := time.Unix(1_800_000_000, 0)
	auth.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	opts.noPrompt = true
	s := newServer(auth, opts, log.New(io.Discard, "", 0))
	return s, func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
}

func newDevice(t *testing.T) *identity {
	t.Helper()
	id, err := newIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// proofFor returns dpub, dsig for th, as a viewer sends them.
func proofFor(t *testing.T, dev *identity, th []byte) (string, string) {
	t.Helper()
	sig, err := dev.signRaw(append([]byte(deviceProofPrefix), th...))
	if err != nil {
		t.Fatal(err)
	}
	return b64.EncodeToString(dev.spki), b64.EncodeToString(sig)
}

func keyOf(dev *identity) *deviceKey {
	return &deviceKey{pub: b64.EncodeToString(dev.spki), id: deriveID(dev.spki)}
}

type trustReply struct {
	T       string `json:"t"`
	Reason  string `json:"reason"`
	Perm    perms  `json:"perm"`
	Resume  string `json:"resume"`
	Trusted *struct {
		Until int64 `json:"until"`
	} `json:"trusted"`
}

// dialAuth connects a viewer named name to s.authAndServe with the hello s
// advertises; mk builds the auth message from the transcript hash.
func dialAuth(ctx context.Context, t *testing.T, s *server, name string, mk func(th []byte) map[string]any) (trustReply, *secureChannel, *duplexPipe) {
	t.Helper()
	hp, cp := newDuplex()
	ai := s.helloAuth(s.auth.config())
	go func() {
		ch, th, _, err := hostHandshake(ctx, hp, s.ident, "1234567890", "PC", ai)
		if err == nil {
			s.authAndServe(ctx, ch, th, name, "p2p", ai, "1234567890")
		}
	}()
	ch, hello, th, err := clientHandshake(ctx, cp, s.ident.spki, name)
	if err != nil {
		t.Fatal(err)
	}
	if hello.Auth.Device != ai.Device || hello.Auth.Remember != ai.Remember {
		t.Fatalf("hello.auth = %+v, want %+v", hello.Auth, ai)
	}
	if err := ch.SendJSON(ctx, mk(th)); err != nil {
		t.Fatal(err)
	}
	for {
		inner, data, err := ch.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var r trustReply
		if inner == innerJSON && json.Unmarshal(data, &r) == nil && (r.T == "auth_ok" || r.T == "auth_fail") {
			return r, ch, cp
		}
	}
}

// authMsgFor builds an auth message of mode with this device's proof.
func authMsgFor(t *testing.T, mode string, dev *identity, extra map[string]any) func(th []byte) map[string]any {
	return func(th []byte) map[string]any {
		m := map[string]any{"t": "auth", "mode": mode}
		if dev != nil {
			m["dpub"], m["dsig"] = proofFor(t, dev, th)
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
}

// nextMsg reads session messages until one of type want arrives.
func nextMsg(t *testing.T, ch *secureChannel, want string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		inner, data, err := ch.Recv(ctx)
		if err != nil {
			t.Fatalf("waiting for %q: %v", want, err)
		}
		var m map[string]any
		if inner == innerJSON && json.Unmarshal(data, &m) == nil && m["t"] == want {
			return m
		}
	}
}

func trustUI(s *server) http.Handler {
	u := &localUI{srv: s, addr: "127.0.0.1:1", token: "tok"}
	return u.routes()
}

func uiCall(t *testing.T, h http.Handler, method, path, body string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, "http://127.0.0.1:1"+path, strings.NewReader(body))
	r.Header.Set("X-MyDesk-UI", "tok")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w.Code, m
}

// answerPending waits for the next access request and answers it through
// the control-window API; it yields the request's device_id.
func answerPending(t *testing.T, s *server, h http.Handler, body string) <-chan string {
	got := make(chan string, 1)
	go func() {
		defer close(got)
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if l := s.asks.list(); len(l) > 0 {
				if code, m := uiCall(t, h, http.MethodPost, "/ui/api/pending/"+l[0].rid, body); code != http.StatusOK {
					t.Errorf("answer %s: %d %v", body, code, m)
				}
				got <- l[0].deviceID
				return
			}
		}
		t.Error("no access request arrived")
	}()
	return got
}

func waitNoSessions(t *testing.T, s *server) {
	t.Helper()
	for i := 0; i < 250; i++ {
		if len(s.listSessions()) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("old session did not end")
}

func trustedList(s *server) []trustedDevice { return s.auth.config().Trusted }

const day = int64(24 * 3600)

// ---------- proof ----------

func TestVerifyDeviceProof(t *testing.T) {
	dev := newDevice(t)
	th := make([]byte, 32)
	rand.Read(th)
	dpub, dsig := proofFor(t, dev, th)

	k, err := verifyDeviceProof(dpub, dsig, th)
	if err != nil {
		t.Fatalf("valid proof refused: %v", err)
	}
	if k.pub != dpub || k.id != "" {
		t.Fatalf("device = %+v (the ID must not be derived while verifying)", k)
	}
	if k.ensureID(); k.id != deriveID(dev.spki) {
		t.Fatalf("ensureID = %q", k.id)
	}

	sig, _ := b64.DecodeString(dsig)
	flip := append([]byte(nil), sig...)
	flip[10] ^= 1
	other := append([]byte(nil), th...)
	other[0] ^= 1
	signed := func(msg []byte) string {
		s, err := dev.signRaw(msg)
		if err != nil {
			t.Fatal(err)
		}
		return b64.EncodeToString(s)
	}
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	spki384, _ := x509.MarshalPKIXPublicKey(&p384.PublicKey)
	edPub, _, _ := ed25519.GenerateKey(rand.Reader)
	spkiEd, _ := x509.MarshalPKIXPublicKey(edPub)
	trailing := b64.EncodeToString(append(append([]byte(nil), dev.spki...), 0))

	bad := map[string][2]string{
		"bad signature":      {dpub, b64.EncodeToString(flip)},
		"other transcript":   {dpub, signed(append([]byte(deviceProofPrefix), other...))},
		"no prefix":          {dpub, signed(th)},
		"password prefix":    {dpub, signed(append([]byte("MDP1 auth"), th...))},
		"P-384 key":          {b64.EncodeToString(spki384), dsig},
		"Ed25519 key":        {b64.EncodeToString(spkiEd), dsig},
		"another P-256 key":  {b64.EncodeToString(newDevice(t).spki), dsig},
		"trailing DER bytes": {trailing, dsig},
		"empty pub":          {"", dsig},
		"empty sig":          {dpub, ""},
		"not base64":         {"!!!", dsig},
		"garbage pub":        {b64.EncodeToString([]byte("garbage")), dsig},
		"short sig":          {dpub, b64.EncodeToString(sig[:63])},
		"long sig":           {dpub, b64.EncodeToString(append(append([]byte(nil), sig...), 0))},
		"huge pub":           {b64.EncodeToString(make([]byte, 4096)), dsig},
	}
	for name, c := range bad {
		if _, err := verifyDeviceProof(c[0], c[1], th); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The cross-language vector in docs/test-vectors.json (made by a WebCrypto
// client) must verify, and its tampered signature must not.
func TestDeviceProofVector(t *testing.T) {
	data, err := os.ReadFile("../docs/test-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		DeviceProof struct {
			TH      string `json:"th"`
			Dpub    string `json:"dpub"`
			Dsig    string `json:"dsig"`
			DsigBad string `json:"dsig_bad"`
		} `json:"device_proof"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	dp := v.DeviceProof
	th, err := b64.DecodeString(dp.TH)
	if err != nil || len(th) != 32 || dp.Dpub == "" {
		t.Fatalf("device_proof vector missing or malformed (th %d bytes, %v)", len(th), err)
	}
	if _, err := verifyDeviceProof(dp.Dpub, dp.Dsig, th); err != nil {
		t.Fatalf("dsig: %v", err)
	}
	if _, err := verifyDeviceProof(dp.Dpub, dp.DsigBad, th); err == nil {
		t.Fatal("dsig_bad verified")
	}
}

// ---------- store ----------

func TestTrustStoreGrantReplaceExpire(t *testing.T) {
	s, adv := newTrustServer(t, options{})
	a := keyOf(newDevice(t))
	now := s.auth.now()

	if _, ok := s.lookupTrusted(a); ok {
		t.Fatal("unknown device trusted")
	}
	until, _ := trustUntil(1, now)
	if err := s.grantTrust(a, "Phone", fullPerms, until, viaInteractive, nil); err != nil {
		t.Fatal(err)
	}
	d, ok := s.lookupTrusted(a)
	if !ok || d.Name != "Phone" || d.Perm != fullPerms || d.Until != now.Unix()+day || d.ID != a.id || d.Via != viaInteractive || d.Added != now.Unix() {
		t.Fatalf("entry = %+v %v", d, ok)
	}

	// re-trusting the same key replaces the entry
	if err := s.grantTrust(a, "Phone 2", viewPerms, 0, viaSession, nil); err != nil {
		t.Fatal(err)
	}
	if l := trustedList(s); len(l) != 1 || l[0].Name != "Phone 2" || l[0].Perm != viewPerms || l[0].Until != 0 || l[0].Via != viaSession {
		t.Fatalf("after re-trust: %+v", l)
	}

	// wall-clock expiry: dropped on lookup
	b := keyOf(newDevice(t))
	s.grantTrust(b, "Tablet", fullPerms, until, viaInteractive, nil)
	adv(24*time.Hour + time.Second)
	if _, ok := s.lookupTrusted(b); ok {
		t.Fatal("expired trust accepted")
	}
	if l := trustedList(s); len(l) != 1 || l[0].Pub != a.pub {
		t.Fatalf("expired entry not dropped: %+v", l)
	}
	if _, ok := s.lookupTrusted(a); !ok {
		t.Fatal("no-expiry entry lost")
	}
}

func TestTrustDurations(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, d := range []int{1, 7, 30, 90} {
		if u, err := trustUntil(d, now); err != nil || u != now.Unix()+int64(d)*day {
			t.Errorf("%d days: %d %v", d, u, err)
		}
	}
	if u, err := trustUntil(-1, now); err != nil || u != 0 {
		t.Errorf("no expiry: %d %v", u, err)
	}
	for _, d := range []int{0, 2, 14, 365, -2} {
		if _, err := trustUntil(d, now); err == nil {
			t.Errorf("%d days accepted", d)
		}
	}
	for d, ok := range map[int]bool{0: true, 7: true, 30: true, 90: true, 1: false, -1: false, 60: false} {
		if validRememberDays(d) != ok {
			t.Errorf("remember %d: %v", d, !ok)
		}
	}
}

func TestTrustStoreCap(t *testing.T) {
	s, _ := newTrustServer(t, options{})
	var first *deviceKey
	for i := 0; i < maxTrusted; i++ {
		k := keyOf(newDevice(t))
		if first == nil {
			first = k
		}
		if err := s.grantTrust(k, "D", fullPerms, 0, viaSession, nil); err != nil {
			t.Fatalf("grant %d: %v", i, err)
		}
	}
	if err := s.grantTrust(keyOf(newDevice(t)), "21st", fullPerms, 0, viaSession, nil); err != errTrustFull {
		t.Fatalf("21st grant: %v", err)
	}
	if err := s.grantTrust(first, "D again", viewPerms, 0, viaSession, nil); err != nil {
		t.Fatalf("re-trusting a stored key when full: %v", err)
	}
	if n := len(trustedList(s)); n != maxTrusted {
		t.Fatalf("%d entries", n)
	}
}

func TestTrustStoreRemoveClearAndFeatureSwitch(t *testing.T) {
	s, _ := newTrustServer(t, options{})
	a, b := keyOf(newDevice(t)), keyOf(newDevice(t))
	s.grantTrust(a, "A", fullPerms, 0, viaSession, nil)
	s.grantTrust(b, "B", fullPerms, 0, viaSession, nil)

	if found, err := s.removeTrusted(trustKey(a.pub)); !found || err != nil {
		t.Fatalf("remove: %v %v", found, err)
	}
	if found, _ := s.removeTrusted(trustKey(a.pub)); found {
		t.Fatal("removed twice")
	}
	if _, ok := s.lookupTrusted(a); ok {
		t.Fatal("removed device still trusted")
	}

	s.auth.update(func(c *Config) error { c.TrustOff = true; return nil })
	if _, ok := s.lookupTrusted(b); ok {
		t.Fatal("trust switched off but device accepted")
	}
	if len(trustedList(s)) != 1 {
		t.Fatal("switching off must keep the list")
	}
	if err := s.grantTrust(a, "A", fullPerms, 0, viaSession, nil); err != errTrustOff {
		t.Fatalf("grant while off: %v", err)
	}
	s.auth.update(func(c *Config) error { c.TrustOff = false; return nil })
	if _, ok := s.lookupTrusted(b); !ok {
		t.Fatal("switched back on: device refused")
	}

	if err := s.clearTrusted(); err != nil || len(trustedList(s)) != 0 {
		t.Fatalf("clear: %v %+v", err, trustedList(s))
	}
}

// Setting, changing (in this process or in the file by another one) or
// importing a password removes exactly the via:"password" entries.
func TestTrustPasswordChangeRemovesOnlyPasswordEntries(t *testing.T) {
	s, _ := newTrustServer(t, options{})
	grantAll := func() {
		s.grantTrust(&deviceKey{pub: "cA==", id: "1"}, "pw", fullPerms, 0, viaPassword, nil)
		s.grantTrust(&deviceKey{pub: "cB==", id: "2"}, "ia", fullPerms, 0, viaInteractive, nil)
		s.grantTrust(&deviceKey{pub: "cC==", id: "3"}, "ss", fullPerms, 0, viaSession, nil)
	}
	check := func(when string) {
		t.Helper()
		l := trustedList(s)
		if len(l) != 2 {
			t.Fatalf("%s: %+v", when, l)
		}
		for _, d := range l {
			if d.Via == viaPassword {
				t.Fatalf("%s: via password entry kept", when)
			}
		}
	}

	grantAll()
	if err := s.auth.update(func(c *Config) error { return c.setPassword("first-password-1") }); err != nil {
		t.Fatal(err)
	}
	check("set")
	grantAll()
	s.auth.update(func(c *Config) error { return c.setPassword("second-password-2") })
	check("change")
	grantAll()
	s.auth.update(func(c *Config) error { c.PassHash, c.Salt = nil, nil; return nil })
	check("clear")

	// changed in the file by another process (e.g. a hand edit) and reloaded
	grantAll()
	path := s.auth.cfgPath
	c, err := loadConfig(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	c.PassHash, c.Salt, c.Iter = []byte("0123456789abcdef0123456789abcdef"), []byte("salt-salt-salt-1"), 1000
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	os.Chtimes(path, future, future)
	s.auth.reloadIfChanged()
	check("reload")
	if c2, _ := loadConfig(filepath.Dir(path)); len(c2.Trusted) != 2 {
		t.Fatalf("reload did not persist the removal: %+v", c2.Trusted)
	}

	// the CLI path (`mydesk -set-password`) drops them too
	c3 := &Config{Trusted: []trustedDevice{{Pub: "x", Via: viaPassword}, {Pub: "y", Via: viaSession}}}
	c3.setPassword("third-password-3")
	if len(c3.Trusted) != 1 || c3.Trusted[0].Via != viaSession {
		t.Fatalf("setPassword: %+v", c3.Trusted)
	}

	// unrelated changes keep everything
	grantAll()
	n := len(trustedList(s))
	s.auth.update(func(c *Config) error { c.DeviceName = "x"; return nil })
	if len(trustedList(s)) != n {
		t.Fatal("unrelated change removed entries")
	}
}

func TestTrustStorePersistence(t *testing.T) {
	s, _ := newTrustServer(t, options{})
	a := keyOf(newDevice(t))
	until := time.Now().Add(48 * time.Hour).Unix()
	if err := s.grantTrust(a, "Phone", perms{Clipboard: true}, until, viaInteractive, nil); err != nil {
		t.Fatal(err)
	}
	days := 90
	s.auth.update(func(c *Config) error {
		c.TrustRemember, c.TrustRememberDays, c.TrustOff = true, &days, true
		// an entry that ran out (wall clock) while the host was off
		c.Trusted = append(append([]trustedDevice(nil), c.Trusted...), trustedDevice{Pub: "b2xk", Until: time.Now().Unix() - 10, Via: viaSession})
		return nil
	})
	c, err := loadConfig(filepath.Dir(s.auth.cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Trusted) != 1 {
		t.Fatalf("loaded %+v (expired entry must be dropped on load)", c.Trusted)
	}
	want := trustedList(s)[0]
	if c.Trusted[0] != want {
		t.Fatalf("round trip: %+v != %+v", c.Trusted[0], want)
	}
	if !c.TrustRemember || c.rememberDays() != 90 || !c.TrustOff {
		t.Fatalf("settings: %+v %d", c, c.rememberDays())
	}
	if (&Config{}).rememberDays() != defaultRememberDays {
		t.Fatal("default remember_days")
	}
	zero := 0
	if (&Config{TrustRememberDays: &zero}).rememberDays() != 0 {
		t.Fatal("remember_days 0 = no expiry must survive")
	}
}

func TestFailLogLimiter(t *testing.T) {
	l := newFailLogLimiter(time.Minute)
	now := time.Unix(0, 0)
	l.now = func() time.Time { return now }
	if !l.allow("a") || l.allow("a") || !l.allow("b") {
		t.Fatal("one line per address per minute")
	}
	now = now.Add(time.Minute + time.Second)
	if !l.allow("a") {
		t.Fatal("must log again after a minute")
	}
}

// ---------- end to end through authAndServe ----------

// Accept with "trust 7 days" -> the device later connects with no prompt,
// under the name it has now, with the stored permissions cut down by the
// host-wide limits.
func TestTrustInteractiveThenDeviceE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s, _ := newTrustServer(t, options{noFiles: true})
	ui := trustUI(s)
	dev := newDevice(t)
	now := s.auth.now().Unix()

	devID := answerPending(t, s, ui, `{"action":"accept","trust_days":7}`)
	r, _, cp := dialAuth(ctx, t, s, "Ali's phone", authMsgFor(t, "interactive", dev, nil))
	if got := <-devID; got != deriveID(dev.spki) {
		t.Fatalf("pending device_id = %q", got)
	}
	if r.T != "auth_ok" || r.Trusted == nil || r.Trusted.Until != now+7*day {
		t.Fatalf("accept with trust: %+v %+v", r, r.Trusted)
	}
	l := trustedList(s)
	if len(l) != 1 || l[0].Name != "Ali's phone" || l[0].Perm != fullPerms || l[0].Via != viaInteractive || l[0].ID != deriveID(dev.spki) {
		t.Fatalf("store: %+v", l)
	}
	waitSession(t, s)
	cp.Close()
	waitNoSessions(t, s)

	s.askHook = func(context.Context, string, string, *deviceKey) askAnswer {
		t.Error("a trusted device must not be prompted for")
		return askAnswer{action: "reject"}
	}
	r, _, cp = dialAuth(ctx, t, s, "Ali's new phone", authMsgFor(t, "device", dev, nil))
	defer cp.Close()
	if r.T != "auth_ok" || r.Trusted == nil || r.Trusted.Until != now+7*day {
		t.Fatalf("device auth: %+v", r)
	}
	if r.Perm != (perms{Input: true, Clipboard: true}) {
		t.Fatalf("perms not cut by -no-files: %+v", r.Perm)
	}
	ss := waitSession(t, s)
	if ss.info.Name != "Ali's new phone" || trustedList(s)[0].Name != "Ali's new phone" || ss.info.device == nil || ss.info.device.id != deriveID(dev.spki) {
		t.Fatalf("session: name %q device %+v", ss.info.Name, ss.info.device)
	}
	if h := s.auth.config().History; len(h) == 0 || h[0].Mode != "trusted" || h[0].Name != "Ali's new phone" {
		t.Fatalf("history: %+v", h)
	}
	if len(s.asks.list()) != 0 {
		t.Fatal("a request was queued for a trusted device")
	}

	code, st := uiCall(t, ui, http.MethodGet, "/ui/api/state", "")
	if code != http.StatusOK {
		t.Fatal(code)
	}
	sess := st["sessions"].([]any)[0].(map[string]any)
	if sess["device_id"] != deriveID(dev.spki) || sess["trusted_until"] != float64(now+7*day) {
		t.Fatalf("state session: %v", sess)
	}
	tr := st["trusted"].([]any)[0].(map[string]any)
	if tr["key"] != trustKey(b64.EncodeToString(dev.spki)) || tr["name"] != "Ali's new phone" || tr["via"] != "interactive" ||
		tr["until"] != float64(now+7*day) || tr["id"] != deriveID(dev.spki) {
		t.Fatalf("state trusted: %v", tr)
	}
	trust := st["trust"].(map[string]any)
	if trust["enabled"] != true || trust["remember"] != false || trust["remember_days"] != float64(30) {
		t.Fatalf("state trust: %v", trust)
	}
}

func TestTrustDeviceRefusedE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	s, adv := newTrustServer(t, options{})
	ui := trustUI(s)
	dev := newDevice(t)
	expect := func(what string, mk func(th []byte) map[string]any, reason string) {
		t.Helper()
		r, _, cp := dialAuth(ctx, t, s, "Viewer", mk)
		cp.Close()
		if r.T != "auth_fail" || r.Reason != reason {
			t.Fatalf("%s: %+v, want %s", what, r, reason)
		}
	}
	ok := func(what string) {
		t.Helper()
		r, _, cp := dialAuth(ctx, t, s, "Viewer", authMsgFor(t, "device", dev, nil))
		cp.Close()
		if r.T != "auth_ok" {
			t.Fatalf("%s: %+v", what, r)
		}
	}
	device := authMsgFor(t, "device", dev, nil)

	expect("unknown key", device, "not_trusted")
	until, _ := trustUntil(1, s.auth.now())
	if err := s.grantTrust(keyOf(dev), "Viewer", fullPerms, until, viaSession, nil); err != nil {
		t.Fatal(err)
	}
	ok("trusted")

	if c, m := uiCall(t, ui, http.MethodPost, "/ui/api/settings", `{"trust_enabled":false}`); c != http.StatusOK {
		t.Fatal(c, m)
	}
	expect("feature off", device, "not_trusted")
	uiCall(t, ui, http.MethodPost, "/ui/api/settings", `{"trust_enabled":true}`)
	ok("feature back on")

	adv(24*time.Hour + time.Second)
	expect("expired", device, "not_trusted")

	s.grantTrust(keyOf(dev), "Viewer", fullPerms, 0, viaSession, nil)
	ok("re-trusted")
	if c, m := uiCall(t, ui, http.MethodPost, "/ui/api/trusted/"+trustKey(b64.EncodeToString(dev.spki))+"/remove", ""); c != http.StatusOK {
		t.Fatal(c, m)
	}
	expect("revoked", device, "not_trusted")

	s.grantTrust(keyOf(dev), "Viewer", fullPerms, 0, viaSession, nil)
	uiCall(t, ui, http.MethodPost, "/ui/api/trusted/clear", "")
	expect("cleared", device, "not_trusted")

	// malformed or invalid proofs: bad_device, in every mode that carries one
	s.grantTrust(keyOf(dev), "Viewer", fullPerms, 0, viaSession, nil)
	s.auth.update(func(c *Config) error { return c.setPassword("the-password-1") })
	wrongTH := func(th []byte) map[string]any {
		other := append([]byte(nil), th...)
		other[0] ^= 1
		dpub, dsig := proofFor(t, dev, other)
		return map[string]any{"t": "auth", "mode": "device", "dpub": dpub, "dsig": dsig}
	}
	expect("proof for another connection", wrongTH, "bad_device")
	expect("device without proof", authMsgFor(t, "device", nil, nil), "bad_device")
	expect("password with garbage dpub", func(th []byte) map[string]any {
		return map[string]any{"t": "auth", "mode": "password", "proof": b64.EncodeToString(make([]byte, 32)), "dpub": "AAAA", "dsig": "AAAA"}
	}, "bad_device")
	expect("interactive with dpub only", func(th []byte) map[string]any {
		return map[string]any{"t": "auth", "mode": "interactive", "dpub": b64.EncodeToString(dev.spki)}
	}, "bad_device")

	// none of that was a password-lockout strike
	r, _, cp := dialAuth(ctx, t, s, "Viewer", func(th []byte) map[string]any {
		return map[string]any{"t": "auth", "mode": "password", "proof": b64.EncodeToString(passwordProof(s.auth.config().PassHash, th))}
	})
	cp.Close()
	if r.T != "auth_ok" {
		t.Fatalf("password after device failures: %+v", r)
	}
}

func TestTrustRememberE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s, _ := newTrustServer(t, options{})
	ui := trustUI(s)
	if c, m := uiCall(t, ui, http.MethodPost, "/ui/api/password", `{"password":"the-password-1"}`); c != http.StatusOK {
		t.Fatal(c, m)
	}
	dev := newDevice(t)
	password := func(dev *identity, remember bool) func(th []byte) map[string]any {
		return func(th []byte) map[string]any {
			m := authMsgFor(t, "password", dev, map[string]any{"remember": remember})(th)
			m["proof"] = b64.EncodeToString(passwordProof(s.auth.config().PassHash, th))
			return m
		}
	}

	r, _, cp := dialAuth(ctx, t, s, "Laptop", password(dev, true))
	cp.Close()
	if r.T != "auth_ok" || r.Trusted != nil || len(trustedList(s)) != 0 {
		t.Fatalf("remember with the setting off: %+v %+v", r, trustedList(s))
	}

	for body, want := range map[string]int{
		`{"trust_remember_days":5}`:                        http.StatusBadRequest,
		`{"trust_remember_days":-1}`:                       http.StatusBadRequest,
		`{"trust_remember_days":"x"}`:                      http.StatusBadRequest,
		`{"trust_remember":"yes"}`:                         http.StatusBadRequest,
		`{"trust_remember":true,"trust_remember_days":90}`: http.StatusOK,
	} {
		if c, m := uiCall(t, ui, http.MethodPost, "/ui/api/settings", body); c != want {
			t.Fatalf("settings %s: %d %v", body, c, m)
		}
	}

	r, _, cp = dialAuth(ctx, t, s, "Laptop", password(nil, true)) // remember without a device proof
	cp.Close()
	if r.T != "auth_ok" || r.Trusted != nil || len(trustedList(s)) != 0 {
		t.Fatalf("remember without proof: %+v", r)
	}
	r, _, cp = dialAuth(ctx, t, s, "Laptop", password(dev, false))
	cp.Close()
	if r.T != "auth_ok" || r.Trusted != nil || len(trustedList(s)) != 0 {
		t.Fatalf("proof without remember: %+v", r)
	}

	r, _, cp = dialAuth(ctx, t, s, "Laptop", password(dev, true))
	cp.Close()
	now := s.auth.now().Unix()
	if r.T != "auth_ok" || r.Trusted == nil || r.Trusted.Until != now+90*day {
		t.Fatalf("remember with the setting on: %+v", r)
	}
	if l := trustedList(s); len(l) != 1 || l[0].Via != viaPassword || l[0].Perm != fullPerms || l[0].Name != "Laptop" {
		t.Fatalf("store: %+v", l)
	}

	uiCall(t, ui, http.MethodPost, "/ui/api/settings", `{"trust_remember_days":0}`)
	other := newDevice(t)
	r, _, cp = dialAuth(ctx, t, s, "Desktop", password(other, true))
	cp.Close()
	if r.Trusted == nil || r.Trusted.Until != 0 {
		t.Fatalf("remember_days 0 = no expiry: %+v", r.Trusted)
	}
	s.grantTrust(keyOf(newDevice(t)), "Kept", fullPerms, 0, viaSession, nil)

	// a new password removes what the old one minted, nothing else
	if c, m := uiCall(t, ui, http.MethodPost, "/ui/api/password", `{"password":"another-password-2"}`); c != http.StatusOK {
		t.Fatal(c, m)
	}
	if l := trustedList(s); len(l) != 1 || l[0].Name != "Kept" {
		t.Fatalf("after password change: %+v", l)
	}
	r, _, cp = dialAuth(ctx, t, s, "Laptop", authMsgFor(t, "device", dev, nil))
	cp.Close()
	if r.T != "auth_fail" || r.Reason != "not_trusted" {
		t.Fatalf("remembered device after password change: %+v", r)
	}
}

// "Trust this device" on a running session, then "Remove trust": the viewer
// is told both times and stays connected.
func TestTrustSessionEndpointE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s, _ := newTrustServer(t, options{})
	ui := trustUI(s)
	dev := newDevice(t)
	now := s.auth.now().Unix()

	answerPending(t, s, ui, `{"action":"accept","trust_days":0}`)
	r, ch, cp := dialAuth(ctx, t, s, "Phone", authMsgFor(t, "interactive", dev, nil))
	defer cp.Close()
	if r.T != "auth_ok" || r.Trusted != nil || len(trustedList(s)) != 0 {
		t.Fatalf("accept without trust: %+v", r)
	}
	ss := waitSession(t, s)
	ss.setPerm(perms{Clipboard: true}, true) // the PC user reduces it first
	path := "/ui/api/sessions/" + ss.sid + "/trust"

	for body, want := range map[string]int{
		`{"days":0}`:  http.StatusBadRequest,
		`{"days":5}`:  http.StatusBadRequest,
		`{"days":-2}`: http.StatusBadRequest,
		`{}`:          http.StatusBadRequest,
		`nope`:        http.StatusBadRequest,
	} {
		if c, _ := uiCall(t, ui, http.MethodPost, path, body); c != want {
			t.Fatalf("trust %s: %d", body, c)
		}
	}
	if c, _ := uiCall(t, ui, http.MethodPost, "/ui/api/sessions/nosuch/trust", `{"days":7}`); c != http.StatusNotFound {
		t.Fatalf("unknown session: %d", c)
	}

	if c, m := uiCall(t, ui, http.MethodPost, path, `{"days":30}`); c != http.StatusOK {
		t.Fatal(c, m)
	}
	if m := nextMsg(t, ch, "trusted"); m["until"] != float64(now+30*day) {
		t.Fatalf("trusted message: %v", m)
	}
	l := trustedList(s)
	if len(l) != 1 || l[0].Via != viaSession || l[0].Perm != (perms{Clipboard: true}) || l[0].Name != "Phone" {
		t.Fatalf("store: %+v", l)
	}
	_, st := uiCall(t, ui, http.MethodGet, "/ui/api/state", "")
	if sess := st["sessions"].([]any)[0].(map[string]any); sess["trusted_until"] != float64(now+30*day) {
		t.Fatalf("state: %v", sess)
	}

	key := trustKey(b64.EncodeToString(dev.spki))
	for p, want := range map[string]int{
		"/ui/api/trusted/NOTHEX0123456789/remove": http.StatusBadRequest,
		"/ui/api/trusted/0123/remove":             http.StatusBadRequest,
		"/ui/api/trusted/0123456789abcdef/remove": http.StatusNotFound,
	} {
		if c, _ := uiCall(t, ui, http.MethodPost, p, ""); c != want {
			t.Fatalf("%s: %d", p, c)
		}
	}
	if c, m := uiCall(t, ui, http.MethodPost, "/ui/api/trusted/"+key+"/remove", ""); c != http.StatusOK {
		t.Fatal(c, m)
	}
	if m := nextMsg(t, ch, "trusted"); m["until"] != float64(-1) {
		t.Fatalf("removal message: %v", m)
	}
	if s.findSession(ss.sid) == nil {
		t.Fatal("removing trust must not disconnect")
	}
	_, st = uiCall(t, ui, http.MethodGet, "/ui/api/state", "")
	if sess := st["sessions"].([]any)[0].(map[string]any); sess["trusted_until"] != nil {
		t.Fatalf("state after removal: %v", sess)
	}

	uiCall(t, ui, http.MethodPost, path, `{"days":-1}`)
	if m := nextMsg(t, ch, "trusted"); m["until"] != float64(0) {
		t.Fatalf("no-expiry message: %v", m)
	}
	uiCall(t, ui, http.MethodPost, "/ui/api/settings", `{"trust_enabled":false}`)
	if m := nextMsg(t, ch, "trusted"); m["until"] != float64(-1) {
		t.Fatalf("feature off message: %v", m)
	}
	if c, _ := uiCall(t, ui, http.MethodPost, path, `{"days":7}`); c != http.StatusConflict {
		t.Fatalf("trust while switched off: %d", c)
	}
	uiCall(t, ui, http.MethodPost, "/ui/api/settings", `{"trust_enabled":true}`)
	if m := nextMsg(t, ch, "trusted"); m["until"] != float64(0) {
		t.Fatalf("feature on message: %v", m)
	}
	uiCall(t, ui, http.MethodPost, "/ui/api/trusted/clear", "")
	if m := nextMsg(t, ch, "trusted"); m["until"] != float64(-1) {
		t.Fatalf("clear message: %v", m)
	}
}

func TestTrustSessionWithoutDevice(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, _ := newTrustServer(t, options{})
	ui := trustUI(s)
	devID := answerPending(t, s, ui, `{"action":"accept","trust_days":7}`) // ignored: no device
	r, _, cp := dialAuth(ctx, t, s, "Old client", authMsgFor(t, "interactive", nil, nil))
	defer cp.Close()
	if got := <-devID; got != "" || r.T != "auth_ok" || r.Trusted != nil || len(trustedList(s)) != 0 {
		t.Fatalf("no device: %q %+v %+v", got, r, trustedList(s))
	}
	ss := waitSession(t, s)
	if c, _ := uiCall(t, ui, http.MethodPost, "/ui/api/sessions/"+ss.sid+"/trust", `{"days":7}`); c != http.StatusBadRequest {
		t.Fatalf("trust without a device key: %d", c)
	}
	_, st := uiCall(t, ui, http.MethodGet, "/ui/api/state", "")
	sess := st["sessions"].([]any)[0].(map[string]any)
	if v, ok := sess["device_id"]; !ok || v != "" {
		t.Fatalf("device_id must be \"\": %v", sess)
	}
	if _, ok := sess["trusted_until"]; ok {
		t.Fatalf("trusted_until must be absent: %v", sess)
	}
}

func TestTrustPendingValidation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, _ := newTrustServer(t, options{})
	ui := trustUI(s)
	for i := 0; i < maxTrusted; i++ {
		s.grantTrust(keyOf(newDevice(t)), "D", fullPerms, 0, viaSession, nil)
	}
	done := make(chan trustReply, 1)
	go func() {
		r, _, cp := dialAuth(ctx, t, s, "Phone", authMsgFor(t, "interactive", newDevice(t), nil))
		cp.Close()
		done <- r
	}()
	var rid string
	for i := 0; i < 500 && rid == ""; i++ {
		if l := s.asks.list(); len(l) > 0 {
			rid = l[0].rid
		}
		time.Sleep(10 * time.Millisecond)
	}
	path := "/ui/api/pending/" + rid
	for body, want := range map[string]int{
		`{"action":"accept","trust_days":5}`:   http.StatusBadRequest,
		`{"action":"accept","trust_days":"x"}`: http.StatusBadRequest,
		`{"action":"accept","trust_days":7}`:   http.StatusConflict, // 20 already trusted
	} {
		if c, m := uiCall(t, ui, http.MethodPost, path, body); c != want {
			t.Fatalf("%s: %d %v", body, c, m)
		}
	}
	if c, _ := uiCall(t, ui, http.MethodPost, path, `{"action":"reject","trust_days":5}`); c != http.StatusOK {
		t.Fatalf("trust_days is ignored for reject: %d", c)
	}
	if r := <-done; r.T != "auth_fail" || r.Reason != "rejected" {
		t.Fatalf("rejected: %+v", r)
	}
}

// A session resumed from a device session keeps the device identity, so its
// trust and "Trust this device" keep working.
func TestTrustResumeKeepsDeviceE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s, _ := newTrustServer(t, options{})
	ui := trustUI(s)
	dev := newDevice(t)
	now := s.auth.now().Unix()

	answerPending(t, s, ui, `{"action":"accept","trust_days":1}`)
	first, _, cp := dialAuth(ctx, t, s, "Phone", authMsgFor(t, "interactive", dev, nil))
	if first.T != "auth_ok" || first.Resume == "" || first.Trusted == nil {
		t.Fatalf("first: %+v", first)
	}
	old := waitSession(t, s)
	cp.Close() // network drop

	second, ch, cp2 := dialAuth(ctx, t, s, "Other", authMsgFor(t, "resume", nil, map[string]any{"ticket": first.Resume}))
	defer cp2.Close()
	if second.T != "auth_ok" || second.Trusted == nil || second.Trusted.Until != now+day {
		t.Fatalf("resume: %+v %+v", second, second.Trusted)
	}
	var ss *session // the resumed session, once the old one is gone
	for i := 0; i < 250 && ss == nil; i++ {
		if l := s.listSessions(); len(l) == 1 && l[0] != old {
			ss = l[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ss == nil {
		t.Fatal("resumed session not alone")
	}
	if ss.info.Name != "Phone" {
		t.Fatalf("resumed session named %q", ss.info.Name)
	}
	if ss.info.device == nil || ss.info.device.id != deriveID(dev.spki) {
		t.Fatalf("resumed session lost its device: %+v", ss.info.device)
	}
	if c, m := uiCall(t, ui, http.MethodPost, "/ui/api/sessions/"+ss.sid+"/trust", `{"days":90}`); c != http.StatusOK {
		t.Fatal(c, m)
	}
	if m := nextMsg(t, ch, "trusted"); m["until"] != float64(now+90*day) {
		t.Fatalf("trusted after resume: %v", m)
	}
}

// Service mode forwards sessions to the desktop helper. Device auth is
// offered there (the service runs it and does every grant, B3b); session
// resume is not.
func TestTrustForwardModeOffersDeviceNotResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, _ := newTrustServer(t, options{})
	forwarded := make(chan sessionInfo, 1)
	s.forwardSession = func(_ context.Context, _ rawChannel, info sessionInfo) { forwarded <- info }
	dev := newDevice(t)
	s.grantTrust(keyOf(dev), "Phone", fullPerms, 0, viaSession, nil)
	if ai := s.helloAuth(s.auth.config()); !ai.Device || ai.Remember || ai.Resume {
		t.Fatalf("forward mode hello: %+v", ai)
	}
	s.auth.update(func(c *Config) error { c.TrustRemember = true; return nil })
	if ai := s.helloAuth(s.auth.config()); !ai.Device || !ai.Remember || ai.Resume {
		t.Fatalf("forward mode hello with remember: %+v", ai)
	}
	r, _, cp := dialAuth(ctx, t, s, "New phone", authMsgFor(t, "device", dev, nil))
	defer cp.Close()
	if r.T != "auth_ok" || r.Trusted == nil || r.Trusted.Until != 0 || r.Resume != "" {
		t.Fatalf("forward-mode device auth: %+v", r)
	}
	info := <-forwarded
	if info.Name != "New phone" || info.device == nil || info.device.id != deriveID(dev.spki) || info.trustSent != 0 {
		t.Fatalf("forwarded info: %+v", info)
	}
	if w := info.toWire(); w.DeviceID != info.device.id || w.DevicePub != info.device.pub || w.TrustSent == nil || *w.TrustSent != 0 {
		t.Fatalf("wire info: %+v", w)
	}
}

func TestTrustManagedControlWindowCannotGrant(t *testing.T) {
	s, _ := newTrustServer(t, options{})
	s.managed = true
	ui := trustUI(s)
	// Remove / Remove all are allowed there (they only reduce access; see
	// TestServiceTrustE2E, where the service performs them).
	for p, body := range map[string]string{
		"/ui/api/sessions/x/trust": `{"days":7}`,
		"/ui/api/settings":         `{"trust_remember":true}`,
	} {
		if c, _ := uiCall(t, ui, http.MethodPost, p, body); c != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", p, c)
		}
	}
}
