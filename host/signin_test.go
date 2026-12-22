package main

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWeakPassword(t *testing.T) {
	for _, pw := range []string{"password123", "P@ssw0rd2024!", "1234567890", "qwertyuiop", "asdfghjkl;", "aaaaaaaaaaaa", "abababababab",
		"abcdefgh12", "Administrator1", "03001234567", "welcome!!!!", "mydesk12345", "2024!2024!2024", "0987654321", "qwerty12345"} {
		if !weakPassword(pw) {
			t.Errorf("%q should be refused", pw)
		}
	}
	for _, pw := range []string{"correct horse", "goodpassword", "a-new-password", "pcb-test-4471", "first-password-1", "Kettle9Vantrop", "my dog ate it", "پاسورڈ میرا اپنا"} {
		if weakPassword(pw) {
			t.Errorf("%q should be fine", pw)
		}
	}
}

// RFC 6238 appendix B, SHA-1 (last six of its eight digits).
func TestTOTPVectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037"} {
		if got := totpCode(secret, at/totpStep); got != want {
			t.Errorf("t=%d: %s, want %s", at, got, want)
		}
	}
}

// signIn runs one real handshake with what the host really offers.
func signIn(ctx context.Context, t *testing.T, s *server, msg func(ai authInfo, th []byte) map[string]any) (resumeReply, *duplexPipe) {
	t.Helper()
	hp, cp := newDuplex()
	cfg := s.auth.config()
	ai := s.helloAuth(cfg)
	go func() {
		ch, th, _, err := hostHandshake(ctx, hp, s.ident, "1234567890", "PC", ai)
		if err == nil {
			s.authAndServe(ctx, ch, th, "Viewer", "p2p", ai, "1234567890")
		}
	}()
	ch, hello, th, err := clientHandshake(ctx, cp, s.ident.spki, "Viewer")
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.SendJSON(ctx, msg(hello.Auth, th)); err != nil {
		t.Fatal(err)
	}
	return recvReply(ctx, t, ch), cp
}

func pwProof(t *testing.T, pw, salt string, iter int, th []byte) string {
	t.Helper()
	b, err := b64.DecodeString(salt)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := pbkdf2.Key(sha256.New, pw, b, iter, 32)
	return b64.EncodeToString(passwordProof(k, th))
}

func TestTwoStepSignIn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s := newResumeServer(t)
	s.auth.failDelay = 0
	var clock atomic.Int64
	clock.Store(1_800_000_000)
	s.auth.now = func() time.Time { return time.Unix(clock.Load(), 0) }
	const pw = "kettle vantrop 9"
	secret := newTOTPSecret()
	code := func() string { return totpCode(secret, clock.Load()/totpStep) }
	if _, err := s.auth.enableTOTP(secret, code()); err != errTOTPNeedsPassword {
		t.Fatalf("without a password: %v", err)
	}
	if err := s.auth.update(func(c *Config) error { return c.setPassword(pw) }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.auth.enableTOTP(secret, "000000"); err != errTOTPCode {
		t.Fatalf("wrong setup code: %v", err)
	}
	backup, err := s.auth.enableTOTP(secret, code())
	if err != nil || len(backup) != backupCodes {
		t.Fatalf("enable: %v, %d codes", err, len(backup))
	}

	try := func(password, code string) string {
		t.Helper()
		s.auth.mu.Lock()
		s.auth.fails = map[string]*failRecord{} // the lockout has its own test
		s.auth.mu.Unlock()
		r, p := signIn(ctx, t, s, func(ai authInfo, th []byte) map[string]any {
			if !ai.TOTP {
				t.Error("hello does not announce two-step codes")
			}
			return map[string]any{"t": "auth", "mode": "password", "proof": pwProof(t, password, ai.Salt, ai.Iter, th), "code": code}
		})
		p.Close()
		if r.T == "auth_ok" {
			return "ok"
		}
		return r.Reason
	}
	if got := try(pw, code()); got != "wrong_password" {
		t.Errorf("the setup code used again: %s", got)
	}
	clock.Add(totpStep)
	if got := try(pw, ""); got != "code_required" {
		t.Errorf("no code: %s", got)
	}
	if got := try(pw, "123456"); got != "wrong_password" {
		t.Errorf("wrong code: %s", got)
	}
	if got := try("not the password", code()); got != "wrong_password" {
		t.Errorf("wrong password, right code: %s", got)
	}
	if got := try(pw, code()); got != "ok" {
		t.Errorf("right password and code: %s", got)
	}
	if got := try(pw, code()); got != "wrong_password" {
		t.Errorf("replayed code: %s", got)
	}
	if got := try(pw, strings.ToLower(backup[0])); got != "ok" {
		t.Errorf("backup code: %s", got)
	}
	if got := try(pw, backup[0]); got != "wrong_password" {
		t.Errorf("backup code twice: %s", got)
	}

	// On disk: nothing readable, one backup code fewer, and still enforced.
	dir := filepath.Dir(s.auth.cfgPath)
	raw, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	if bytes.Contains(raw, []byte(b64.EncodeToString(secret))) || !bytes.Contains(raw, []byte("totp_dpapi")) {
		t.Error("the two-step secret must be stored encrypted")
	}
	c, err := loadConfig(dir)
	if err != nil || c.totp == nil || !bytes.Equal(c.totp.Secret, secret) || c.backupLeft() != backupCodes-1 {
		t.Fatalf("reloaded config: %v, %+v", err, c.totp)
	}
	c.TOTPDP = []byte("from another PC")
	if err := os.WriteFile(filepath.Join(dir, "config.json"), bytes.Replace(raw, []byte(`"totp_dpapi": "`), []byte(`"totp_dpapi": "AAAA`), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := loadConfig(dir); err != nil || c.hasPassword() {
		t.Errorf("an unreadable two-step secret must switch the password off (err %v)", err)
	}
}

func TestSupportCode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s := newResumeServer(t)
	s.auth.failDelay = 0
	if s.helloAuth(s.auth.config()).Support != nil {
		t.Fatal("offered without a code")
	}
	try := func(code string) (resumeReply, *duplexPipe) {
		t.Helper()
		return signIn(ctx, t, s, func(ai authInfo, th []byte) map[string]any {
			if ai.Support == nil {
				return map[string]any{"t": "auth", "mode": "support", "proof": "AAAA"}
			}
			return map[string]any{"t": "auth", "mode": "support", "proof": pwProof(t, code, ai.Support.Salt, ai.Support.Iter, th)}
		})
	}
	if err := s.newSupportCode(); err != nil {
		t.Fatal(err)
	}
	code, left := s.support.current(time.Now())
	if len(code) != supportCodeLen || left <= 9*time.Minute {
		t.Fatalf("code %q, %v left", code, left)
	}
	if r, p := try("AAAAAAAA"); r.Reason != "wrong_code" {
		t.Fatalf("wrong code: %+v", r)
	} else {
		p.Close()
	}
	r, p := try(code)
	if r.T != "auth_ok" || r.Perm != fullPerms || r.Resume == "" {
		t.Fatalf("right code: %+v", r)
	}
	waitSession(t, s) // the history is written just before
	if s.newSupportCode() == nil {
		t.Error("a code was made while a session could read it")
	}
	if h := s.auth.config().History; len(h) == 0 || h[0].Mode != "support" {
		t.Errorf("history: %+v", h)
	}
	p.Close()
	if r, _ := try(code); r.T != "auth_fail" || r.Reason != "unavailable" {
		t.Fatalf("the code worked twice: %+v", r)
	}

	// expiry and too many guesses
	var c supportCode
	now := time.Now()
	c.issue(now)
	if c.offer(now.Add(supportCodeTTL)) != nil {
		t.Error("offered after it expired")
	}
	for range supportMaxFails {
		c.redeem([]byte("th"), []byte("wrong"), now)
	}
	if code, _ := c.current(now); code != "" {
		t.Error("still valid after too many wrong codes")
	}
}

func TestIdleEndsAndLocks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s := newResumeServer(t)
	s.idleTick = 20 * time.Millisecond
	var clock atomic.Int64
	clock.Store(time.Now().Unix())
	s.auth.now = func() time.Time { return time.Unix(clock.Load(), 0) }
	locked := make(chan bool, 2)
	s.lockPC = func() { locked <- true }
	s.auth.update(func(c *Config) error { c.IdleMin, c.LockOnEnd = 5, true; return nil })

	_, p := dial(ctx, t, s, map[string]any{"t": "auth", "mode": "interactive"})
	defer p.Close()
	ss := waitSession(t, s)
	time.Sleep(100 * time.Millisecond)
	if len(s.listSessions()) != 1 {
		t.Fatal("ended while active")
	}
	clock.Add(4 * 60)
	ss.handle(&clientMsg{T: "chat"}) // activity
	clock.Add(4 * 60)
	time.Sleep(100 * time.Millisecond)
	if len(s.listSessions()) != 1 {
		t.Fatal("activity did not count")
	}
	ss.handle(&clientMsg{T: "ack"}) // the viewer app itself: not activity
	clock.Add(2 * 60)
	select {
	case <-locked:
	case <-time.After(5 * time.Second):
		t.Fatal("not locked after the idle timeout")
	}
	if len(s.listSessions()) != 0 || !ss.normal.Load() {
		t.Error("the session should be gone, with no way to resume it")
	}

	// The person at the PC ends it: they are there, so don't lock.
	s2 := waitDial(ctx, t, s)
	s2.disconnectByHost()
	select {
	case <-locked:
		t.Error("locked although the PC user ended the session")
	case <-time.After(300 * time.Millisecond):
	}
}

func waitDial(ctx context.Context, t *testing.T, s *server) *session {
	t.Helper()
	dial(ctx, t, s, map[string]any{"t": "auth", "mode": "interactive"})
	return waitSession(t, s)
}
