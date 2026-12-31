//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestPressScene(t *testing.T) {
	for _, c := range []struct {
		name  string
		s     pressScene
		block string // which of move, click, wheel, keys
	}{
		{"normal window", pressScene{}, ""},
		{"administrator window in front, pointer elsewhere", pressScene{front: true}, "wheel keys"},
		{"a program is coming to the front", pressScene{unknown: true}, "keys"},
		{"pointer on an administrator window", pressScene{pointer: true}, "click wheel"},
		{"both", pressScene{front: true, pointer: true}, "click wheel keys"},
		{"touch keyboard over an administrator window", pressScene{front: true, touchKeys: true}, "click wheel keys"},
		{"touch keyboard over a normal window", pressScene{touchKeys: true}, ""},
		{"administrator prompt", pressScene{winlogon: true}, "move click wheel keys"},
		{"lock screen", pressScene{winlogon: true, signIn: true}, ""},
		{"locked with an administrator prompt open", pressScene{winlogon: true, signIn: true, consent: true}, "move click wheel keys"},
	} {
		var got []string
		for at, name := range []string{"move", "click", "wheel", "keys"} {
			if c.s.blocked(pressAt(at)) {
				got = append(got, name)
			}
		}
		if g := strings.Join(got, " "); g != c.block {
			t.Errorf("%s: blocks %q, want %q", c.name, g, c.block)
		}
	}
}

func TestLockedOrEmpty(t *testing.T) {
	info := func(level, flags uint32, user byte) []byte {
		b := make([]byte, 224)
		b[0] = byte(level)
		for i := range 4 {
			b[16+i] = byte(flags >> (8 * i))
		}
		b[86] = user
		return b
	}
	for _, c := range []struct {
		name string
		b    []byte
		want bool
	}{
		{"locked", info(1, 0, 'A'), true},
		{"nobody signed in", info(1, 1, 0), true},
		{"signed in", info(1, 1, 'A'), false},
		{"unknown", info(1, 0xFFFFFFFF, 'A'), false},
		{"another structure", info(2, 0, 0), false},
		{"cut", info(1, 0, 0)[:40], false},
		{"nothing", nil, false},
	} {
		if got := lockedOrEmpty(c.b); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestProcessRights(t *testing.T) {
	level, ui, err := processRights(windows.GetCurrentProcessId())
	if err != nil || ui || level < 0x1000 || level > 0x4000 {
		t.Fatalf("own process: %#x %v %v", level, ui, err)
	}
	if _, _, err := processRights(0); err == nil {
		t.Error("a process that can't be read has rights")
	}
}

// fakeInput records input instead of injecting it.
func fakeInput(t *testing.T) *[]string {
	var got []string
	sm, sk, mm, ab, si := sendMouse, sendKey, moveMouse, adminBlocked, signInScreen
	t.Cleanup(func() { sendMouse, sendKey, moveMouse, adminBlocked, signInScreen = sm, sk, mm, ab, si })
	sendMouse = func(flags uint32, _ int32) { got = append(got, fmt.Sprintf("mouse %x", flags)) }
	sendKey = func(vk, scan uint16, flags uint32) { got = append(got, fmt.Sprintf("key %x %x %x", vk, scan, flags)) }
	moveMouse = func(x, y int) { got = append(got, "move") }
	adminBlocked = func(pressAt) bool { return false }
	signInScreen = func() bool { return false }
	return &got
}

func jsonKey(k any) json.RawMessage { b, _ := json.Marshal(k); return b }

// Without the permission nothing gets into an administrator window, and the
// viewer is told once.
func TestNoAdminNoInput(t *testing.T) {
	got := fakeInput(t)
	adminBlocked = func(at pressAt) bool { return true }
	ss, tr := testSession(t, fullPerms)
	ss.mon = Monitor{W: 100, H: 100}
	ss.srv.adminPC = true
	sas := 0
	ss.srv.sas = func() error { sas++; return nil }
	send := func() {
		for _, m := range []*clientMsg{{T: "mm"}, {T: "md"}, {T: "mu"}, {T: "click", N: 2}, {T: "wh", Dy: 120}, {T: "text", S: "hi"},
			{T: "key", K: jsonKey("Enter")}, {T: "kd", K: jsonKey("a")}, {T: "ku", K: jsonKey("a")}, {T: "combo", K: jsonKey([]string{"Control", "v"})},
			{T: "action", A: "desktop"}, {T: "action", A: "taskmgr"}, {T: "action", A: "cad"}} {
			ss.handle(m)
		}
	}
	send()
	if len(*got) != 0 || sas != 0 {
		t.Fatalf("reached the PC: %v, Ctrl+Alt+Del %d", *got, sas)
	}
	if m := <-tr.json; m["t"] != "error" || m["admin"] != true || m["msg"] == "" {
		t.Errorf("told %v", m)
	}
	if len(tr.json) != 0 {
		t.Errorf("told again: %v", <-tr.json)
	}

	signInScreen = func() bool { return true } // the way past the lock screen stays
	ss.handle(&clientMsg{T: "action", A: "cad"})
	if sas != 1 {
		t.Error("no Ctrl+Alt+Del at the sign-in screen")
	}

	ss.perm.Admin = true
	send()
	if len(*got) < 13 || sas != 2 {
		t.Errorf("with the permission: %v, Ctrl+Alt+Del %d", *got, sas)
	}
}

// Without service mode Windows does the refusing: the input goes out as
// before, and the viewer hears why nothing happens.
func TestNormalModeSaysWhy(t *testing.T) {
	got := fakeInput(t)
	adminBlocked = func(at pressAt) bool { return at == atKeys }
	ss, tr := testSession(t, fullPerms)
	ss.handle(&clientMsg{T: "md"})
	if m := tr.want(t, "error"); m["admin"] != true || !strings.Contains(m["msg"].(string), "Someone at that PC") {
		t.Errorf("%v", m)
	}
	if len(*got) != 1 {
		t.Errorf("sent %v", *got)
	}
	f := func(func()) error { return nil }
	ss.srv.elevate.Store(&f)
	ss.adminSaid.Store(0)
	ss.handle(&clientMsg{T: "key", K: jsonKey("a")})
	if m := tr.want(t, "error"); !strings.Contains(m["msg"].(string), "can allow it") {
		t.Errorf("%v", m)
	}
}

// A window that opens halfway through stops the rest; only what was pressed
// is released.
func TestAdminWindowAppears(t *testing.T) {
	got := fakeInput(t)
	left := 2
	adminBlocked = func(at pressAt) bool {
		if at == atMove {
			return false
		}
		left--
		return left < 0
	}
	ss, _ := testSession(t, fullPerms)
	ss.srv.adminPC = true
	ss.handle(&clientMsg{T: "text", S: "abcdef"})
	if len(*got) != 4 { // two characters, down and up
		t.Errorf("typed %v", *got)
	}
	*got, left = nil, 2
	ss.handle(&clientMsg{T: "key", K: jsonKey("taskmgr\nabc")}) // a text in place of a key's name
	if len(*got) != 4 {
		t.Errorf("typed as a key %v", *got)
	}
	*got, left = nil, 1
	ss.handle(&clientMsg{T: "click", N: 2})
	if !slices.Equal(*got, []string{"move", "mouse 2", "mouse 4"}) {
		t.Errorf("double-click: %v", *got)
	}
	*got, left = nil, 1
	ss.handle(&clientMsg{T: "kd", K: jsonKey("Shift")})
	ss.handle(&clientMsg{T: "ku", K: jsonKey("Shift")})
	ss.handle(&clientMsg{T: "ku", K: jsonKey("Alt")})
	ss.handle(&clientMsg{T: "mu"})
	if len(*got) != 2 {
		t.Errorf("held Shift, then releases: %v", *got)
	}
}

func TestAdminPermRules(t *testing.T) {
	got := fakeInput(t)
	admin := fullPerms
	admin.Admin = true
	if fullPerms.covers(admin) || !admin.covers(fullPerms) {
		t.Error("covers")
	}
	ss, tr := testSession(t, fullPerms)
	if ss.grantAdmin() {
		t.Error("granted on a PC where it means nothing")
	}
	ss.srv.adminPC = true
	if ss.setPerm(admin, false); ss.permissions().Admin {
		t.Error("the session card raised it")
	}
	tr.want(t, "perm")
	ss.perm = perms{Files: true}
	if ss.grantAdmin() {
		t.Error("granted without control")
	}
	ss.perm = perms{Input: true}
	if !ss.grantAdmin() || ss.permissions() != (perms{Input: true, Admin: true}) {
		t.Errorf("granted: %+v", ss.permissions())
	}
	if m := tr.want(t, "perm"); m["perm"].(map[string]any)["admin"] != true {
		t.Errorf("told %v", m)
	}
	ss.handle(&clientMsg{T: "kd", K: jsonKey("Shift")})
	*got = nil
	if !ss.setPerm(perms{Input: true}, true) || ss.permissions().Admin || len(*got) != 1 {
		t.Errorf("taken away: %+v, released %v", ss.permissions(), *got)
	}
	ss.perm = admin
	if ss.setPerm(perms{Clipboard: true, Admin: true}, true); ss.perm.Admin {
		t.Error("stays without control")
	}
	ss.perm = fullPerms
	if ss.freeze(); ss.grantAdmin() {
		t.Error("granted to a session that a resume replaced")
	}
}

func TestAdminForSignIns(t *testing.T) {
	s, _ := newTrustServer(t, options{})
	s.adminPC = true
	admin := fullPerms
	admin.Admin = true
	set := func(off bool) { s.auth.update(func(c *Config) error { c.NoUnattendedAdmin = off; return nil }) }
	trusted := func(d trustedDevice) bool { cfg := s.auth.config(); return s.trustedPerms(&cfg, d).Admin }

	var old trustedDevice // as 3.6.0 wrote it
	json.Unmarshal([]byte(`{"pub":"x","perm":{"input":true,"clipboard":true,"files":true}}`), &old)
	watcher := old
	watcher.Perm = viewPerms
	s.grantTrust(&deviceKey{pub: "cA==", id: "1"}, "no", fullPerms, 0, viaInteractive, nil)
	s.grantTrust(&deviceKey{pub: "cB==", id: "2"}, "yes", admin, 0, viaInteractive, nil)
	l := trustedList(s)
	if !trusted(old) || trusted(watcher) || trusted(l[0]) || !trusted(l[1]) || l[1].Perm != fullPerms || !s.unattendedPerms().Admin {
		t.Error("trusted devices and password, setting on")
	}
	set(true)
	if trusted(old) || trusted(l[1]) || s.unattendedPerms() != fullPerms {
		t.Error("setting off")
	}
	set(false)
	s.adminPC = false
	if trusted(old) || s.unattendedPerms().Admin {
		t.Error("a PC where it means nothing")
	}
}

func TestAdminOverThePipe(t *testing.T) {
	svc, _ := newTrustServer(t, options{})
	link := newSvcLink(svc, nil)
	for _, action := range []string{"accept", "view", "reject"} {
		resetAskLimits(svc)
		svcSide, helperSide := pipePair(t, nil)
		helperSide.onCtrl = func(b []byte) {
			var m ctrlMsg
			if json.Unmarshal(b, &m) == nil && m.T == "ask" {
				go helperSide.sendCtrl(ctrlMsg{T: "answer", Rid: m.Rid, Action: action, Admin: true})
			}
		}
		link.attach(svcSide)
		if got := link.ask(context.Background(), "Bob", "192.0.2.1", nil); got != (askAnswer{action: action, admin: action == "accept"}) {
			t.Errorf("%s: %+v", action, got)
		}
		link.detach(svcSide)
	}
}

func TestAskAdmin(t *testing.T) {
	ss, tr := testSession(t, fullPerms)
	s := ss.srv
	answer, asked := make(chan bool), make(chan bool, 1)
	s.adminPrompt = func(_ context.Context, _ string, install bool) (bool, error) { asked <- install; return <-answer, nil }
	ask := func(want string) {
		t.Helper()
		ss.handle(&clientMsg{T: "askadmin"})
		select {
		case m := <-tr.json:
			if m["admin"] != true || !strings.Contains(m["msg"].(string), want) {
				t.Errorf("told %v, want %q", m, want)
			}
		case <-asked:
			t.Errorf("asked, want %q", want)
		case <-time.After(5 * time.Second):
			t.Errorf("nothing, want %q", want)
		}
	}
	idle := func() {
		t.Helper()
		if !waitFor(5*time.Second, func() bool { return !s.adminAsking.Load() }) {
			t.Fatal("still asking")
		}
		if s.asks.reserved != 0 {
			t.Error("ask slot leaked")
		}
	}
	ask("needs Administrator chosen")
	s.adminPC = true
	ss.perm.Input = false
	ss.handle(&clientMsg{T: "askadmin"})
	if m := <-tr.json; !strings.Contains(m["msg"].(string), "control") {
		t.Errorf("without control: %v", m)
	}
	ss.perm.Input = true

	ss.handle(&clientMsg{T: "askadmin"})
	if <-asked {
		t.Error("offers to install")
	}
	ask("already being asked")
	answer <- false
	if m := tr.want(t, "error"); !strings.Contains(m["msg"].(string), "not allowed") {
		t.Errorf("denied: %v", m)
	}
	idle()
	ask("ask again in")
	again := &session{srv: s, info: ss.info}
	if d := s.adminNoWait(again.adminKey()); d < 50*time.Second || d > time.Minute {
		t.Errorf("wait after connecting again %v", d)
	}
	if s.adminDenied(ss.adminKey()); s.adminNoWait(ss.adminKey()) < 110*time.Second || s.adminNoWait("another") > 0 {
		t.Error("second No, or another viewer")
	}
	s.adminNo = nil

	// The card only opens the prompt too. What it takes away goes first.
	h := trustUI(s)
	ss.sid = "s1"
	s.addSession(ss)
	s.adminDenied(ss.adminKey())
	if code, _ := uiCall(t, h, "POST", "/ui/api/sessions/s1/perm", `{"input":true,"files":true,"admin":true}`); code != 409 || ss.permissions().Clipboard {
		t.Errorf("clipboard off while nobody can be asked: %d %+v", code, ss.permissions())
	}
	s.adminNo = nil
	if code, m := uiCall(t, h, "POST", "/ui/api/sessions/s1/perm", `{"input":true,"clipboard":true,"files":true,"admin":true}`); code != 200 {
		t.Fatalf("card: %d %v", code, m)
	}
	<-asked
	if ss.permissions().Admin {
		t.Error("the card granted it")
	}
	answer <- true
	waitFor(5*time.Second, func() bool { return ss.permissions().Admin })
	idle()
	if !ss.permissions().Admin {
		t.Error("not granted")
	}
}

func TestElevate(t *testing.T) {
	ss, tr := testSession(t, fullPerms)
	s := ss.srv
	s.adminPrompt = func(_ context.Context, _ string, install bool) (bool, error) { return install, nil }
	result := errUACDeclined
	f := func(leaving func()) error {
		if result == nil {
			leaving()
		}
		return result
	}
	s.elevate.Store(&f)
	for _, c := range []struct {
		err  error
		t, m string
	}{{errUACDeclined, "error", "not approved"}, {errors.New("exit code 1"), "error", "could not switch"}, {nil, "elevating", ""}} {
		result = c.err
		ss.handle(&clientMsg{T: "askadmin"})
		m := <-tr.json
		if msg, _ := m["msg"].(string); m["t"] != c.t || !strings.Contains(msg, c.m) {
			t.Errorf("%v: %v", c.err, m)
		}
		waitFor(5*time.Second, func() bool { return !s.adminAsking.Load() })
	}
	if ss.permissions().Admin {
		t.Error("granted without service mode")
	}
	s.auth.update(func(c *Config) error { c.NoInteractive = true; return nil })
	if s.elevator() != nil {
		t.Error("offered while nobody could let the viewer in again")
	}
}

func TestCheckKeepsID(t *testing.T) {
	write := func() (dir, id string) {
		dir = t.TempDir()
		ident, _ := newIdentity()
		c := &Config{path: filepath.Join(dir, "config.json")}
		c.IdentityKey, _ = ident.pkcs8()
		if err := c.save(); err != nil {
			t.Fatal(err)
		}
		return dir, deriveID(ident.spki)
	}
	user, id := write()
	fresh := filepath.Join(t.TempDir(), "none")
	if err := checkKeepsID(fresh, user, id); err != nil {
		t.Errorf("first time: %v", err)
	}
	if _, err := os.Stat(fresh); err == nil {
		t.Error("created something")
	}
	if checkKeepsID(fresh, "relative", id) == nil || checkKeepsID(fresh, t.TempDir(), id) == nil {
		t.Error("accepted a folder without this PC's key")
	}
	machine, other := write()
	if checkKeepsID(machine, user, id) == nil {
		t.Error("the service's old settings have another ID")
	}
	if err := checkKeepsID(machine, user, other); err != nil {
		t.Error(err)
	}
	updateConfigFile(machine, func(c *Config) (bool, error) { c.NoInteractive = true; return true, nil })
	if checkKeepsID(machine, user, other) == nil {
		t.Error("nobody could connect again")
	}
	if err := serviceCommand("uninstall", "", id); err == nil || !strings.Contains(err.Error(), "-keep-id") {
		t.Error("-keep-id without install")
	}
}

func TestMachineUnattendedAdmin(t *testing.T) {
	applied, used := 0, true
	m := &machineSettings{inUse: func() bool { return used }, elevate: func(p *machinePatch) error { applied++; return nil }}
	mux := http.NewServeMux()
	m.routes(mux)
	if code, _ := uiCall(t, mux, "POST", "/ui/api/settings", `{"unattended_admin":true}`); code != 409 || applied != 0 {
		t.Errorf("switched on while someone is connected: %d", code)
	}
	if code, _ := uiCall(t, mux, "POST", "/ui/api/settings", `{"unattended_admin":false}`); code != 200 || applied != 1 {
		t.Errorf("off: %d", code)
	}
	used = false
	if code, _ := uiCall(t, mux, "POST", "/ui/api/settings", `{"unattended_admin":true}`); code != 200 || applied != 2 {
		t.Errorf("on: %d", code)
	}
	var c Config
	off := false
	if (&settingsPatch{UnattendedAdmin: &off}).apply(&c); !c.NoUnattendedAdmin {
		t.Error("not applied")
	}
}

// The prompt itself, on a desktop of its own that is never shown.
func TestTaskDialog(t *testing.T) {
	type result struct {
		button  int
		checked bool
		took    time.Duration
		err     error
	}
	run := func(d *taskDialog, timeout time.Duration, act func(hwnd uintptr, post func(hwnd, msg, w, l uintptr))) result {
		t.Helper()
		name, _ := windows.UTF16PtrFromString(fmt.Sprintf("MyDeskTest-%d-%d", os.Getpid(), time.Now().UnixNano()))
		desk, _, e := pCreateDesktopW.Call(uintptr(unsafe.Pointer(name)), 0, 0, 0, desktopGenericAll, 0)
		if desk == 0 {
			t.Skipf("no desktop: %v", e)
		}
		defer pCloseDesktop.Call(desk)
		on := func(f func()) {
			runtime.LockOSThread() // never unlocked: the thread ends on that desktop
			if r, _, e := pSetThreadDesktop.Call(desk); r == 0 {
				t.Errorf("SetThreadDesktop: %v", e)
				return
			}
			f()
		}
		out := make(chan result, 1)
		go on(func() {
			start := time.Now()
			b, _, c, err := d.show(timeout)
			out <- result{b, c, time.Since(start), err}
		})
		go on(func() {
			title := utf16z(d.title)
			var hwnd uintptr
			for end := time.Now().Add(5 * time.Second); hwnd == 0 && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				hwnd, _, _ = pFindWindow.Call(0, uintptr(unsafe.Pointer(&title[0])))
			}
			if hwnd != 0 {
				act(hwnd, func(h, msg, w, l uintptr) { pTrPostMessage.Call(h, msg, w, l) })
			}
		})
		select {
		case r := <-out:
			return r
		case <-time.After(20 * time.Second):
			t.Fatal("the prompt stays open")
			return result{}
		}
	}
	const wmKeyDown, wmChar, clickVerification = 0x100, 0x102, 0x400 + 113
	focus := func(hwnd uintptr) uintptr {
		tid, _, _ := pGetWindowThreadProcID.Call(hwnd, 0)
		gi := guiThreadInfo{}
		gi.Size = uint32(unsafe.Sizeof(gi))
		pGetGUIThreadInfo.Call(tid, uintptr(unsafe.Pointer(&gi)))
		return gi.Focus
	}

	r := run(incomingDialog("Bob", "", "1300016715", true, true), 10*time.Second, func(hwnd uintptr, post func(h, m, w, l uintptr)) {
		time.Sleep(200 * time.Millisecond)
		for _, h := range []uintptr{hwnd, focus(hwnd)} { // someone was typing
			post(h, wmKeyDown, 'Y', 0)
			post(h, wmChar, 'y', 0)
			post(h, wmKeyDown, 0x0D, 0)
		}
		post(hwnd, tdmClickButton, tpAllow, 0)
		post(hwnd, clickVerification, 1, 0)
		for range 20 { // on a busy PC the first second starts late
			time.Sleep(200 * time.Millisecond)
			post(hwnd, tdmClickButton, tpAllow, 0)
		}
	})
	if r.err != nil || r.button != tpAllow || !r.checked || r.took < promptGrace {
		t.Errorf("allow with the box ticked: %+v", r)
	}
	r = run(adminDialog("Bob", false), 1500*time.Millisecond, func(uintptr, func(h, m, w, l uintptr)) {})
	if r.err != nil || r.button != tpReject {
		t.Errorf("timeout: %+v", r)
	}
	gone := make(chan struct{})
	d := adminDialog("Bob", true)
	d.gone = func() bool {
		select {
		case <-gone:
			return true
		default:
			return false
		}
	}
	r = run(d, 15*time.Second, func(uintptr, func(h, m, w, l uintptr)) { close(gone) })
	if r.err != nil || r.button != tpReject || r.took > 5*time.Second {
		t.Errorf("the session ended: %+v", r)
	}
	r = run(supportDialog, 10*time.Second, func(hwnd uintptr, post func(h, m, w, l uintptr)) {
		time.Sleep(1300 * time.Millisecond)
		post(focus(hwnd), wmKeyDown, 0x0D, 0)
	})
	if r.err != nil || r.button != tpReject {
		t.Errorf("Enter: %+v", r)
	}
}
