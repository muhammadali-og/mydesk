package main

import (
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// Service mode: the window changes settings after an administrator approved,
// and only exactly what was approved.
func TestSettingsWithApproval(t *testing.T) {
	u := testUI(t)
	dir := t.TempDir()
	cfg, err := loadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	u.srv.auth = newAuthManager(cfg)
	u.srv.auth.readOnly = true
	u.srv.managed = true
	ts := httptest.NewServer(nil)
	defer ts.Close()
	u.addr = ts.Listener.Addr().String()
	ts.Config.Handler = u.routes()

	f := newServiceFront()
	f.endpoint = func() (string, string, error) { return u.addr, u.token, nil }
	approve := func(args ...string) error {
		b, _ := os.ReadFile(args[2])
		if strings.Contains(string(b), "correct horse") {
			t.Error("the password itself is in the file")
		}
		return applyMachinePatch(dir, args[2], args[4])
	}
	answer, asked := approve, 0
	var file string
	f.runAdmin = func(args ...string) error { asked++; file = args[2]; return answer(args...) }
	call := func(path, body string, want int) map[string]any {
		t.Helper()
		code, m := uiCall(t, f.handler(), "POST", "/ui/api/"+path, body)
		if code != want {
			t.Fatalf("%s %s: %d %v", path, body, code, m)
		}
		if _, err := os.Stat(file); file != "" && err == nil {
			t.Error("the file with the change stays behind")
		}
		return m
	}
	state := func() map[string]any {
		_, m := uiCall(t, f.handler(), "GET", "/ui/api/state", "")
		return m
	}

	if m := state(); m["elevate"] != true || m["password_set"] != false {
		t.Fatalf("state %v", m)
	}
	call("password", `{"password":"short"}`, 400)
	call("settings", `{"idle_minutes":7}`, 400)
	if asked != 0 {
		t.Error("Windows asked for approval of a change that can't be made")
	}
	call("password", `{"password":"correct horse 47 battery"}`, 200)
	call("settings", `{"idle_minutes":15,"name":"Office PC"}`, 200)
	c := u.srv.auth.config()
	if !c.checkPassword("correct horse 47 battery") || c.IdleMin != 15 || state()["name"] != "Office PC" {
		t.Errorf("not applied at once: %+v", c)
	}

	before := asked
	call("settings", `{"name":"Kitchen PC"}`, 200)
	if asked != before || state()["name"] != "Kitchen PC" {
		t.Errorf("a new name: asked %d times, called %v", asked-before, state()["name"])
	}

	back := 0
	f.back = func() { back++ }
	answer = func(...string) error { return errUACDeclined }
	call("settings", `{"idle_minutes":30}`, 409)
	if back != 1 {
		t.Error("the window stays behind the others after Windows' prompt")
	}
	answer = func(args ...string) error { // another program swaps the file
		os.WriteFile(args[2], []byte(`{"settings":{"trust_enabled":true,"idle_minutes":60}}`), 0o600)
		if err := approve(args...); !errors.Is(err, errPatch) {
			t.Errorf("a swapped file: %v", err)
		}
		return errPatch
	}
	call("settings", `{"idle_minutes":30}`, 409)
	if c := u.srv.auth.config(); c.IdleMin != 15 {
		t.Errorf("changed without approval: %d", c.IdleMin)
	}

	answer = approve
	f.sessions.Store(1) // whoever is connected could click the prompt too
	call("password", `{"password":"another horse 47 battery"}`, 409)
	f.sessions.Store(0)
	call("totp", `{"action":"enable","code":"123456"}`, 409)
}

func TestTOTPWithApproval(t *testing.T) {
	dir := t.TempDir()
	if _, err := updateConfigFile(dir, func(c *Config) (bool, error) { return true, c.setPassword("correct horse 47 battery") }); err != nil {
		t.Fatal(err)
	}
	m := &machineSettings{inUse: func() bool { return false }, name: func() string { return "PC" }, elevate: func(p *machinePatch) error {
		path, sum, err := p.write(t.TempDir())
		if err != nil {
			return err
		}
		return applyMachinePatch(dir, path, sum)
	}}
	call := func(body string, want int) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		m.handleTOTP(w, httptest.NewRequest("POST", "/", strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
		return nil
	}
	enabled := func() int {
		c, err := loadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		return c.backupLeft()
	}
	call(`{"action":"begin"}`, 200)
	call(`{"action":"enable","code":"1"}`, 400)
	call(`{"action":"enable","code":"`+totpCode(m.secret, time.Now().Unix()/30)+`"}`, 200)
	if enabled() == 0 {
		t.Error("two-step codes are not on")
	}
	call(`{"action":"disable"}`, 200)
	if enabled() != 0 {
		t.Error("two-step codes are still on")
	}
}
