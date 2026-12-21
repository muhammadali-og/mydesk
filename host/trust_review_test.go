package main

// Regression tests for the security review of trusted devices (M2, M3, M4,
// L1, L4).

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// pwAuth is a password sign-in with this device's proof.
func pwAuth(t *testing.T, s *server, dev *identity, extra map[string]any) func(th []byte) map[string]any {
	return func(th []byte) map[string]any {
		m := authMsgFor(t, "password", dev, extra)(th)
		m["proof"] = b64.EncodeToString(passwordProof(s.auth.config().PassHash, th))
		return m
	}
}

// liveSession waits for a running session that is not one of skip.
func liveSession(t *testing.T, s *server, skip ...*session) *session {
	t.Helper()
	for i := 0; i < 250; i++ {
		for _, ss := range s.listSessions() {
			old := false
			for _, x := range skip {
				old = old || ss == x
			}
			if !old {
				return ss
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no new session")
	return nil
}

func viaOf(t *testing.T, s *server, dev *identity) string {
	t.Helper()
	d, ok := findTrusted(trustedList(s), b64.EncodeToString(dev.spki), s.auth.now().Unix())
	if !ok {
		t.Fatal("device not trusted")
	}
	return d.Via
}

func setPassword(t *testing.T, s *server, pw string) {
	t.Helper()
	if err := s.auth.update(func(c *Config) error { return c.setPassword(pw) }); err != nil {
		t.Fatal(err)
	}
}

// M2: "Trust this device" on a session that came in with the password is
// stored via "password", so rotating the password removes it. Also through
// a device entry a password minted, and through a resume.
func TestReviewCardTrustOfPasswordLineageDiesWithPassword(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	s, _ := newTrustServer(t, options{})
	ui := trustUI(s)
	setPassword(t, s, "leaked-password-1")
	dev := newDevice(t)
	cardTrust := func(ss *session) {
		t.Helper()
		if c, m := uiCall(t, ui, http.MethodPost, "/ui/api/sessions/"+ss.sid+"/trust", `{"days":90}`); c != http.StatusOK {
			t.Fatal(c, m)
		}
	}

	// password sign-in -> card trust
	r, _, cp := dialAuth(ctx, t, s, "Intruder", pwAuth(t, s, dev, nil))
	if r.T != "auth_ok" {
		t.Fatalf("password: %+v", r)
	}
	ss := waitSession(t, s)
	cardTrust(ss)
	if v := viaOf(t, s, dev); v != viaPassword {
		t.Fatalf("card trust of a password session stored via %q", v)
	}

	// resume of that session -> card trust: still password
	cp.Close()
	r2, _, cp2 := dialAuth(ctx, t, s, "Intruder", authMsgFor(t, "resume", nil, map[string]any{"ticket": r.Resume}))
	if r2.T != "auth_ok" {
		t.Fatalf("resume: %+v", r2)
	}
	ss2 := liveSession(t, s, ss)
	if !ss2.info.pwLineage {
		t.Fatal("resumed session lost its password lineage")
	}
	cardTrust(ss2)
	if v := viaOf(t, s, dev); v != viaPassword {
		t.Fatalf("card trust after resume stored via %q", v)
	}
	cp2.Close()
	waitNoSessions(t, s)

	// device sign-in whose entry a password minted -> card trust: password,
	// even after the entry itself is gone (lineage, not the current entry)
	r3, _, cp3 := dialAuth(ctx, t, s, "Intruder", authMsgFor(t, "device", dev, nil))
	defer cp3.Close()
	if r3.T != "auth_ok" {
		t.Fatalf("device: %+v", r3)
	}
	ss3 := waitSession(t, s)
	if !ss3.info.pwLineage {
		t.Fatal("device sign-in through a password entry must carry password lineage")
	}
	uiCall(t, ui, http.MethodPost, "/ui/api/trusted/clear", "")
	cardTrust(ss3)
	if v := viaOf(t, s, dev); v != viaPassword {
		t.Fatalf("card trust of a device session (password entry) stored via %q", v)
	}

	// rotating the password removes it
	setPassword(t, s, "rotated-password-2")
	if l := trustedList(s); len(l) != 0 {
		t.Fatalf("password-lineage trust survived the rotation: %+v", l)
	}
}

// M2 follow-up: a viewer that signed in with the password (directly or as a
// device whose entry a password minted) and is still connected after the
// password was rotated can't mint new password trust from its session card.
func TestReviewCardTrustRefusedAfterPasswordRotation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	s, _ := newTrustServer(t, options{})
	ui := trustUI(s)
	setPassword(t, s, "leaked-password-1")
	pwDev, entryDev, okDev := newDevice(t), newDevice(t), newDevice(t)
	s.grantTrust(keyOf(entryDev), "Tablet", fullPerms, 0, viaPassword, nil)

	r, _, cp1 := dialAuth(ctx, t, s, "Intruder", pwAuth(t, s, pwDev, nil))
	defer cp1.Close()
	if r.T != "auth_ok" {
		t.Fatalf("password: %+v", r)
	}
	pwSess := waitSession(t, s)
	r, _, cp2 := dialAuth(ctx, t, s, "Tablet", authMsgFor(t, "device", entryDev, nil))
	defer cp2.Close()
	if r.T != "auth_ok" {
		t.Fatalf("device: %+v", r)
	}
	devSess := liveSession(t, s, pwSess)
	answerPending(t, s, ui, `{"action":"accept"}`)
	r, _, cp3 := dialAuth(ctx, t, s, "Owner", authMsgFor(t, "interactive", okDev, nil))
	defer cp3.Close()
	if r.T != "auth_ok" {
		t.Fatalf("interactive: %+v", r)
	}
	iaSess := liveSession(t, s, pwSess, devSess)

	trust := func(ss *session) (int, map[string]any) {
		return uiCall(t, ui, http.MethodPost, "/ui/api/sessions/"+ss.sid+"/trust", `{"days":30}`)
	}
	if c, m := trust(pwSess); c != http.StatusOK { // same password: allowed (stored via password)
		t.Fatal(c, m)
	}

	setPassword(t, s, "rotated-password-2")
	for name, ss := range map[string]*session{"password sign-in": pwSess, "password-minted device": devSess} {
		c, m := trust(ss)
		if c != http.StatusConflict || m["error"] != "The password changed since this viewer signed in" {
			t.Fatalf("%s after rotation: %d %v", name, c, m)
		}
	}
	for _, d := range trustedList(s) {
		if d.Via == viaPassword {
			t.Fatalf("password trust minted after the rotation: %+v", d)
		}
	}
	if c, m := trust(iaSess); c != http.StatusOK { // host-approved lineage is unaffected
		t.Fatalf("interactive after rotation: %d %v", c, m)
	}
}

// M2: an interactive (host-approved) session's card trust stays "session",
// except that re-trusting an entry a password minted keeps "password".
func TestReviewCardTrustViaRules(t *testing.T) {
	s, _ := newTrustServer(t, options{})
	k := keyOf(newDevice(t))
	ss := &session{info: sessionInfo{device: k}}
	if v := sessionTrustVia(ss); v != viaSession {
		t.Fatalf("interactive lineage: %q", v)
	}
	ss.info.pwLineage = true
	if v := sessionTrustVia(ss); v != viaPassword {
		t.Fatalf("password lineage: %q", v)
	}

	s.grantTrust(k, "A", fullPerms, 0, viaPassword, nil)
	s.grantTrust(k, "A", fullPerms, 0, viaSession, nil)
	if l := trustedList(s); len(l) != 1 || l[0].Via != viaPassword {
		t.Fatalf("re-trust of a password entry: %+v", l)
	}
	s.grantTrust(k, "A", fullPerms, 0, viaInteractive, nil) // a fresh Accept by the PC user
	if l := trustedList(s); l[0].Via != viaInteractive {
		t.Fatalf("accept re-trust: %+v", l)
	}
	s.grantTrust(k, "A", fullPerms, 0, viaSession, nil)
	if l := trustedList(s); l[0].Via != viaSession {
		t.Fatalf("session re-trust of an interactive entry: %+v", l)
	}
}

// M3: the PC user's Disconnect also removes the device's trust; the
// viewer's own bye does not.
func TestReviewHostDisconnectUntrusts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s, _ := newTrustServer(t, options{})
	ui := trustUI(s)
	dev := newDevice(t)
	s.grantTrust(keyOf(dev), "Phone", fullPerms, 0, viaInteractive, nil)

	// viewer bye: trust stays
	r, ch, cp := dialAuth(ctx, t, s, "Phone", authMsgFor(t, "device", dev, nil))
	if r.T != "auth_ok" {
		t.Fatalf("device: %+v", r)
	}
	waitSession(t, s)
	ch.SendJSON(ctx, map[string]string{"t": "bye"})
	waitNoSessions(t, s)
	cp.Close()
	if len(trustedList(s)) != 1 {
		t.Fatal("the viewer's bye must not untrust")
	}

	// a plain host Disconnect ends the session and keeps the trust
	r, ch, cp = dialAuth(ctx, t, s, "Phone", authMsgFor(t, "device", dev, nil))
	ss := waitSession(t, s)
	if c, m := uiCall(t, ui, http.MethodPost, "/ui/api/sessions/"+ss.sid+"/disconnect", ""); c != http.StatusOK || m["untrusted"] != false {
		t.Fatalf("plain disconnect: %d %v", c, m)
	}
	nextMsg(t, ch, "bye")
	cp.Close()
	waitNoSessions(t, s)
	if len(trustedList(s)) != 1 {
		t.Fatal("a plain disconnect must keep the trust")
	}

	// Disconnect and remove trust: response says so, viewer told -1 then bye
	r, ch, cp = dialAuth(ctx, t, s, "Phone", authMsgFor(t, "device", dev, nil))
	if r.T != "auth_ok" {
		t.Fatalf("trusted device after a plain disconnect: %+v", r)
	}
	defer cp.Close()
	ss = waitSession(t, s)
	c, m := uiCall(t, ui, http.MethodPost, "/ui/api/sessions/"+ss.sid+"/disconnect", `{"untrust":true}`)
	if c != http.StatusOK || m["untrusted"] != true {
		t.Fatalf("disconnect: %d %v", c, m)
	}
	if l := trustedList(s); len(l) != 0 {
		t.Fatalf("still trusted: %+v", l)
	}
	if msg := nextMsg(t, ch, "trusted"); msg["until"] != float64(-1) {
		t.Fatalf("trusted message: %v", msg)
	}
	nextMsg(t, ch, "bye")
	r, _, cp2 := dialAuth(ctx, t, s, "Phone", authMsgFor(t, "device", dev, nil))
	cp2.Close()
	if r.T != "auth_fail" || r.Reason != "not_trusted" {
		t.Fatalf("after disconnect: %+v", r)
	}

	// a session without trust: nothing to remove
	answerPending(t, s, ui, `{"action":"accept"}`)
	r, _, cp3 := dialAuth(ctx, t, s, "Other", authMsgFor(t, "interactive", newDevice(t), nil))
	defer cp3.Close()
	ss = liveSession(t, s)
	if c, m := uiCall(t, ui, http.MethodPost, "/ui/api/sessions/"+ss.sid+"/disconnect", ""); c != http.StatusOK || m["untrusted"] != false {
		t.Fatalf("disconnect untrusted session: %d %v", c, m)
	}
}

// M4: removing (or clearing, or switching off) a device's trust revokes the
// resume tickets of its device sign-ins; the live session keeps running.
// Interactive sessions of the same device keep theirs.
func TestReviewUntrustRevokesDeviceResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s, adv := newTrustServer(t, options{})
	ui := trustUI(s)
	dev := newDevice(t)
	key := trustKey(b64.EncodeToString(dev.spki))

	cases := map[string]func(){
		"remove":     func() { uiCall(t, ui, http.MethodPost, "/ui/api/trusted/"+key+"/remove", "") },
		"clear":      func() { uiCall(t, ui, http.MethodPost, "/ui/api/trusted/clear", "") },
		"switch off": func() { uiCall(t, ui, http.MethodPost, "/ui/api/settings", `{"trust_enabled":false}`) },
	}
	for name, revoke := range cases {
		uiCall(t, ui, http.MethodPost, "/ui/api/settings", `{"trust_enabled":true}`)
		s.grantTrust(keyOf(dev), "Phone", fullPerms, 0, viaInteractive, nil)
		r, ch, cp := dialAuth(ctx, t, s, "Phone", authMsgFor(t, "device", dev, nil))
		if r.T != "auth_ok" || r.Resume == "" {
			t.Fatalf("%s: device: %+v", name, r)
		}
		ss := waitSession(t, s)
		revoke()
		if msg := nextMsg(t, ch, "trusted"); msg["until"] != float64(-1) {
			t.Fatalf("%s: %v", name, msg)
		}
		s.resume.mu.Lock()
		revoked := ss.info.link.grant.revoked && s.resume.m[ss.info.link.key] == nil
		s.resume.mu.Unlock()
		if !revoked {
			t.Fatalf("%s: the device lineage's ticket survived the untrust", name)
		}
		time.Sleep(100 * time.Millisecond)
		if s.findSession(ss.sid) == nil {
			t.Fatalf("%s: revoking trust ended the live session", name)
		}
		cp.Close() // the network drops
		waitNoSessions(t, s)
		r2, _, cp2 := dialAuth(ctx, t, s, "Phone", authMsgFor(t, "resume", nil, map[string]any{"ticket": r.Resume}))
		cp2.Close()
		if r2.T != "auth_fail" || r2.Reason != "resume_failed" {
			t.Fatalf("%s: resume after untrust: %+v", name, r2)
		}
	}

	// defence in depth: the entry expires with no store change at all
	uiCall(t, ui, http.MethodPost, "/ui/api/settings", `{"trust_enabled":true}`)
	until, _ := trustUntil(1, s.auth.now())
	s.grantTrust(keyOf(dev), "Phone", fullPerms, until, viaInteractive, nil)
	r, _, cp := dialAuth(ctx, t, s, "Phone", authMsgFor(t, "device", dev, nil))
	waitSession(t, s)
	cp.Close()
	waitNoSessions(t, s)
	adv(24*time.Hour + time.Second)
	r2, _, cp2 := dialAuth(ctx, t, s, "Phone", authMsgFor(t, "resume", nil, map[string]any{"ticket": r.Resume}))
	cp2.Close()
	if r2.T != "auth_fail" || r2.Reason != "resume_failed" {
		t.Fatalf("resume after expiry: %+v", r2)
	}

	// an interactive session of the same device is not a device lineage
	s.grantTrust(keyOf(dev), "Phone", fullPerms, 0, viaInteractive, nil)
	answerPending(t, s, ui, `{"action":"accept"}`)
	r, _, cp = dialAuth(ctx, t, s, "Phone", authMsgFor(t, "interactive", dev, nil))
	old := waitSession(t, s)
	uiCall(t, ui, http.MethodPost, "/ui/api/trusted/"+key+"/remove", "")
	cp.Close()
	r2, _, cp2 = dialAuth(ctx, t, s, "Phone", authMsgFor(t, "resume", nil, map[string]any{"ticket": r.Resume}))
	defer cp2.Close()
	if r2.T != "auth_ok" {
		t.Fatalf("interactive lineage resume after untrust: %+v", r2)
	}
	if ss := liveSession(t, s, old); ss.info.device == nil {
		t.Fatal("resumed interactive session lost its device")
	}
}

// M4: revokeWhere invalidates tickets but leaves a live session alone.
func TestReviewRevokeWhereKeepsLiveSession(t *testing.T) {
	r, _ := newTestResume()
	k := keyOf(newDevice(t))
	g := r.newGrantFor("Phone", k, false, true)
	tk, l := r.issue(fullPerms, g, r.currentEpoch())
	stopped := false
	ss := &session{srv: &server{}, perm: fullPerms, stop: func() { stopped = true }}
	if !r.attach(l, ss) {
		t.Fatal("attach")
	}
	other, _ := iss(r, fullPerms)
	r.revokeWhere(func(g *grant) bool { return g.deviceAuth })
	if stopped || ss.frozen {
		t.Fatal("revoking a grant must not stop or freeze its live session")
	}
	if _, _, ok := red(r, tk); ok {
		t.Fatal("ticket of a revoked device lineage redeemed")
	}
	if _, _, ok := red(r, other); !ok {
		t.Fatal("unrelated ticket revoked")
	}
}

// L1: a background write right after `mydesk -set-password` in another
// process must not restore the old password (or its remembered devices).
func TestReviewUpdateReloadsBeforeSaving(t *testing.T) {
	s, _ := newTrustServer(t, options{})
	setPassword(t, s, "old-password-1")
	s.grantTrust(&deviceKey{pub: "cA==", id: "1"}, "pw", fullPerms, 0, viaPassword, nil)
	path := s.auth.cfgPath

	c, err := loadConfig(filepath.Dir(path)) // the other process
	if err != nil {
		t.Fatal(err)
	}
	c.setPassword("new-password-2")
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	os.Chtimes(path, future, future)

	s.recordHistory("", "x", "interactive", false) // a background writer, before the watcher ran
	after, err := loadConfig(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if !after.checkPassword("new-password-2") || after.checkPassword("old-password-1") {
		t.Fatal("the other process's password change was overwritten")
	}
	if len(after.Trusted) != 0 || len(s.auth.config().Trusted) != 0 {
		t.Fatalf("password-minted trust came back: %+v", after.Trusted)
	}
	if len(after.History) != 1 {
		t.Fatal("the background write itself was lost")
	}
}

// L4: the device ID's slow KDF runs only after the request passed its own
// gate: never for a device sign-in (stored ID), a wrong password or a
// rate-limited request.
func TestReviewDeviceIDDerivedLazily(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var n atomic.Int32
	orig := deriveDeviceID
	deriveDeviceID = func(b []byte) string { n.Add(1); return orig(b) }
	defer func() { deriveDeviceID = orig }()

	s, _ := newTrustServer(t, options{})
	ui := trustUI(s)
	setPassword(t, s, "the-password-1")
	dev, stranger := newDevice(t), newDevice(t)
	s.grantTrust(keyOf(dev), "Phone", fullPerms, 0, viaInteractive, nil)
	expect := func(what string, want int32) {
		t.Helper()
		if got := n.Swap(0); got != want {
			t.Fatalf("%s: %d derivations, want %d", what, got, want)
		}
	}
	dial := func(name string, mk func(th []byte) map[string]any) trustReply {
		r, _, cp := dialAuth(ctx, t, s, name, mk)
		cp.Close()
		return r
	}

	if r := dial("Phone", authMsgFor(t, "device", dev, nil)); r.T != "auth_ok" {
		t.Fatalf("device: %+v", r)
	}
	expect("trusted device sign-in", 0)
	if r := dial("X", authMsgFor(t, "device", stranger, nil)); r.Reason != "not_trusted" {
		t.Fatalf("stranger: %+v", r)
	}
	expect("unknown device", 0)

	if r := dial("X", func(th []byte) map[string]any {
		m := authMsgFor(t, "password", stranger, nil)(th)
		m["proof"] = b64.EncodeToString(make([]byte, 32))
		return m
	}); r.Reason != "wrong_password" {
		t.Fatalf("wrong password: %+v", r)
	}
	expect("wrong password", 0)
	if r := dial("X", pwAuth(t, s, stranger, nil)); r.T != "auth_ok" {
		t.Fatalf("password: %+v", r)
	}
	expect("right password", 1)

	// interactive: over the per-address ask limit -> rejected, no KDF
	s.asks.mu.Lock()
	if s.asks.pending == nil {
		s.asks.pending, s.asks.recent = map[string]*pendingAsk{}, map[string][]time.Time{}
	}
	now := time.Now()
	s.asks.recent["p2p"] = []time.Time{now, now, now}
	s.asks.mu.Unlock()
	if r := dial("X", authMsgFor(t, "interactive", stranger, nil)); r.Reason != "rejected" {
		t.Fatalf("rate limited: %+v", r)
	}
	expect("rate-limited request", 0)
	s.asks.mu.Lock()
	s.asks.recent = map[string][]time.Time{}
	s.asks.mu.Unlock()
	got := answerPending(t, s, ui, `{"action":"reject"}`)
	dial("X", authMsgFor(t, "interactive", stranger, nil))
	if id := <-got; id != deriveID(stranger.spki) {
		t.Fatalf("pending device_id = %q", id)
	}
	expect("admitted request", 1)
}
