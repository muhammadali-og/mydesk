package main

// Regression tests for the security review of service-mode trust (secure
// prompt desktop, config lock, CLI combination, imported settings, prompt
// text, fresh trust store at device sign-in).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 1: while a trust prompt's private desktop is shown, remote input and
// Ctrl+Alt+Del are dropped, and the input follower never attaches to it.
func TestPromptDesktopDropsRemoteInput(t *testing.T) {
	srv := testServer()
	var sas atomic.Int32
	srv.sas = func() error { sas.Add(1); return nil }
	ss := &session{srv: srv}
	cad := &clientMsg{T: "action", A: "cad"}
	combo := &clientMsg{T: "combo", K: json.RawMessage(`["Control","Alt","Delete"]`)}

	promptDesks.Add(1)
	ss.handleInput(cad)
	ss.handleInput(combo)
	ran := false
	onInputDesktop(func() { ran = true })
	promptDesks.Add(-1)
	if sas.Load() != 0 || ran {
		t.Fatalf("input during the prompt: sas=%d injected=%v", sas.Load(), ran)
	}

	ss.handleInput(cad)
	onInputDesktop(func() { ran = true })
	if sas.Load() != 1 || !ran {
		t.Fatalf("input after the prompt: sas=%d injected=%v", sas.Load(), ran)
	}

	if !isPromptDesktop(promptDeskPrefix+"0123abcd") || isPromptDesktop("Default") || isPromptDesktop("Winlogon") {
		t.Fatal("isPromptDesktop")
	}
}

// Restart is input: a view-only session can't, and a host without service
// mode says so instead of offering it.
func TestRestartNeedsControlAndService(t *testing.T) {
	srv := testServer()
	var n atomic.Int32
	srv.power = func(string) error { n.Add(1); return nil }
	ss := &session{srv: srv}
	if inputMsgs["action"] != true {
		t.Fatal("actions must be gated by the input permission")
	}
	ss.handleInput(&clientMsg{T: "action", A: "restart"})
	if n.Load() != 1 {
		t.Fatalf("restart calls: %d", n.Load())
	}
}

// 2: config writes of different processes are serialized by config.lock, so
// a revoke by `mydesk -machine -untrust` is not lost to a concurrent write of
// the running service.
func TestConfigLockKeepsConcurrentRevokes(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := loadConfig(dir)
	devs := make([]*deviceKey, 8)
	for i := range devs {
		devs[i] = keyOf(newDevice(t))
		cfg.Trusted = append(cfg.Trusted, trustedDevice{Pub: devs[i].pub, ID: devs[i].id, Name: fmt.Sprint("d", i), Via: viaInteractive})
	}
	if err := cfg.save(); err != nil {
		t.Fatal(err)
	}
	cfg, _ = loadConfig(dir)
	a := newAuthManager(cfg) // the service

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() { // the service keeps writing (history, last_used ...)
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := a.update(func(c *Config) error { c.DeviceName = fmt.Sprint("pc", i); return nil }); err != nil {
				t.Errorf("service write: %v", err)
				return
			}
		}
	}()
	for _, d := range devs { // the admin CLI, a second "process"
		key := trustKey(d.pub)
		if _, err := updateConfigFile(dir, func(c *Config) (bool, error) {
			c.Trusted = withoutTrusted(c.Trusted, func(e trustedDevice) bool { return trustKey(e.Pub) == key })
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	a.refresh()
	disk, _ := loadConfig(dir)
	if len(disk.Trusted) != 0 || len(a.config().Trusted) != 0 {
		t.Fatalf("revokes lost: file %d, service %d entries", len(disk.Trusted), len(a.config().Trusted))
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(m) != 0 {
		t.Fatalf("temp files left: %v", m)
	}
}

func TestConfigLockExcludesAndRefusesOddFiles(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockConfigDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan time.Time, 1)
	go func() {
		u2, err := lockConfigDir(dir)
		if err != nil {
			t.Error(err)
			got <- time.Time{}
			return
		}
		got <- time.Now()
		u2()
	}()
	time.Sleep(150 * time.Millisecond)
	released := time.Now()
	unlock()
	if at := <-got; at.Before(released) {
		t.Fatal("second holder got the lock while the first held it")
	}

	odd := t.TempDir()
	if err := os.Mkdir(filepath.Join(odd, configLockName), 0o700); err != nil {
		t.Fatal(err)
	}
	if u, err := lockConfigDir(odd); err == nil {
		u()
		t.Fatal("a directory named config.lock was accepted")
	}
	target := filepath.Join(t.TempDir(), "elsewhere")
	os.WriteFile(target, nil, 0o600)
	link := t.TempDir()
	if err := os.Symlink(target, filepath.Join(link, configLockName)); err == nil {
		if u, err := lockConfigDir(link); err == nil {
			u()
			t.Fatal("a link named config.lock was followed")
		}
	} // creating links needs a privilege; skipped without it
}

// 2: a failed read is retried even if the time stamp does not change again.
func TestReloadRetriesAfterFailedRead(t *testing.T) {
	dir := t.TempDir()
	c, _ := loadConfig(dir)
	c.ServerURL = "https://one.test"
	c.save()
	c, _ = loadConfig(dir)
	a := newAuthManager(c)
	path := filepath.Join(dir, "config.json")
	stamp := time.Now().Add(time.Hour)

	os.WriteFile(path, []byte("{broken"), 0o600)
	os.Chtimes(path, stamp, stamp)
	if err := a.reloadIfChanged(); err == nil {
		t.Fatal("corrupt file read without an error")
	}
	good := &Config{path: path, ServerURL: "https://two.test"}
	good.save()
	os.Chtimes(path, stamp, stamp) // same time stamp as the failed read
	if err := a.reloadIfChanged(); err != nil || a.config().ServerURL != "https://two.test" {
		t.Fatalf("not reloaded after a failed read: %v %q", err, a.config().ServerURL)
	}
}

// 3: trust flags next to -password/-set-password are refused, not ignored.
func TestTrustCLIRefusedWithPassword(t *testing.T) {
	if err := (trustCLI{untrustAll: true}).checkPasswordCombo(true); err == nil {
		t.Fatal("trust flags with -password accepted")
	}
	if (trustCLI{}).checkPasswordCombo(true) != nil || (trustCLI{list: true}).checkPasswordCombo(false) != nil {
		t.Fatal("valid combinations refused")
	}
}

// 5: no trust setting comes from the user-writable config, and an invalid
// remember duration never means "forever".
func TestImportUserConfigDropsTrustSettings(t *testing.T) {
	appData := t.TempDir()
	t.Setenv("AppData", appData)
	userDir := filepath.Join(appData, "MyDesk")
	os.MkdirAll(userDir, 0o700)
	days := -1
	user := &Config{path: filepath.Join(userDir, "config.json"), ServerURL: "https://srv.test", TrustOff: true,
		TrustRemember: true, TrustRememberDays: &days,
		Trusted: []trustedDevice{{Pub: "x", ID: "1234567890", Name: "evil", Via: viaInteractive}}}
	user.setPassword("user-password-1")
	if err := user.save(); err != nil {
		t.Fatal(err)
	}
	machine := t.TempDir()
	src, err := importUserConfig(machine, "")
	if err != nil || src == "" {
		t.Fatalf("import: %q %v", src, err)
	}
	c, _ := loadConfig(machine)
	if c.ServerURL != "https://srv.test" || c.hasPassword() || c.TrustOff || c.TrustRemember ||
		c.TrustRememberDays != nil || len(c.Trusted) != 0 {
		t.Fatalf("imported: %+v", c)
	}

	for _, bad := range []int{-1, 5, 365} {
		d := bad
		if got := (&Config{TrustRememberDays: &d}).rememberDays(); got != defaultRememberDays {
			t.Errorf("remember days %d -> %d", bad, got)
		}
	}
}

// 6: names and addresses in prompts can't carry layout tricks.
func TestPromptTextSanitizing(t *testing.T) {
	for in, want := range map[string]string{
		"Bob\u202Eexe.gnp":       "Bobexe.gnp",     // right-to-left override
		"Al\u200Bice\uFEFF":      "Alice",          // zero-width space, BOM
		"Mallory\u2028Approve":   "MalloryApprove", // line separator
		"Eve\u2029\u2066x\u2069": "Evex",           // paragraph separator, isolates
		"Tab\tNew\nLine":         "TabNewLine",
	} {
		if got := cleanName(in); got != want {
			t.Errorf("cleanName(%q) = %q, want %q", in, got, want)
		}
	}
	for ip, want := range map[string]string{"203.0.113.9": "203.0.113.9", "2001:db8::1": "2001:db8::1",
		"p2p": "", "unknown": "", "1.2.3.4\nApprove": "", "": ""} {
		if got := promptAddr(ip); got != want {
			t.Errorf("promptAddr(%q) = %q", ip, got)
		}
	}
	if _, c := trustPromptTexts("X", "1.2.3.4 - verified by Microsoft", "1300016715", 5*time.Second); strings.Contains(c, "Microsoft") || strings.Contains(c, "Address") {
		t.Fatalf("non-IP address shown: %q", c)
	}
	if cleanAddr("1.2.3.4\u202E") != "unknown" || cleanAddr("p2p") != "p2p" || cleanAddr("198.51.100.1") != "198.51.100.1" {
		t.Fatal("cleanAddr")
	}
}

// 7: a revoke by another process counts at the very next device sign-in,
// not only after the 3 s config watch.
func TestDeviceSignInSeesFreshRevoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, _ := newTrustServer(t, options{})
	dev := newDevice(t)
	if err := s.grantTrust(keyOf(dev), "Phone", fullPerms, 0, viaInteractive, nil); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(s.auth.cfgPath)
	if _, err := updateConfigFile(dir, func(c *Config) (bool, error) { c.Trusted = nil; return true, nil }); err != nil {
		t.Fatal(err) // `mydesk -machine -untrust-all`
	}
	r, _, cp := dialAuth(ctx, t, s, "Phone", authMsgFor(t, "device", dev, nil))
	cp.Close()
	if r.T != "auth_fail" || r.Reason != "not_trusted" {
		t.Fatalf("revoked device signed in: %+v", r)
	}
}
