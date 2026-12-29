//go:build adminpc && windows

package main

// Administrator access on a real PC: Windows' own prompts, programs run as
// administrator, the installed service and a viewer over a real connection.
// scripts/test-admin.ps1 sets the machine up; only for the GitHub runner.

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const pcDir = `C:\mdt`

// ---------- the viewer ----------

type pcViewer struct {
	t      *testing.T
	ctx    context.Context
	r      *p2pDialResult
	mu     sync.Mutex
	admin  bool
	said   []string // refusals
	closed bool
	w, h   float64
}

func dialPC(t *testing.T, ctx context.Context) *pcViewer {
	t.Helper()
	cfg, ident, err := loadWithIdentity(os.Getenv("MDT_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	dctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var r *p2pDialResult
	for try := 0; try < 4; try++ {
		if r, err = p2pDial(dctx, deriveID(ident.spki), defaultBrokers, (&p2pService{srv: &server{auth: newAuthManager(cfg)}}).iceConfig(), "test-viewer"); err == nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	v := &pcViewer{t: t, ctx: ctx, r: r}
	key, _ := pbkdf2.Key(sha256.New, os.Getenv("MDT_PASSWORD"), mustB64a(r.hello.Auth.Salt), r.hello.Auth.Iter, 32)
	v.send(map[string]any{"t": "auth", "mode": "password", "proof": b64.EncodeToString(passwordProof(key, r.th))})
	hello := make(chan bool, 1)
	go func() {
		for {
			inner, data, err := r.ch.Recv(ctx)
			if err != nil {
				v.mu.Lock()
				v.closed = true
				v.mu.Unlock()
				return
			}
			if inner == innerFrame {
				v.send(map[string]any{"t": "ack", "seq": binary.LittleEndian.Uint32(data[2:])})
				continue
			}
			if inner != innerJSON {
				continue
			}
			var m struct {
				T, Msg string
				Admin  json.RawMessage
				Perm   *perms
				W, H   float64
			}
			json.Unmarshal(data, &m)
			v.mu.Lock()
			if m.Perm != nil {
				v.admin = m.Perm.Admin
			}
			if m.T == "error" && string(m.Admin) == "true" {
				v.said = append(v.said, m.Msg)
			}
			if m.T == "hello" {
				v.w, v.h = m.W, m.H
			}
			v.mu.Unlock()
			if m.T == "auth_fail" {
				t.Errorf("not let in: %s", data)
			}
			if m.T == "hello" {
				select {
				case hello <- true:
				default:
				}
			}
		}
	}()
	select {
	case <-hello:
	case <-time.After(30 * time.Second):
		t.Fatal("no session")
	}
	time.Sleep(time.Second)
	return v
}

func mustB64a(s string) []byte { b, _ := b64.DecodeString(s); return b }

func (v *pcViewer) send(m map[string]any) { v.r.ch.SendJSON(v.ctx, m) }
func (v *pcViewer) isAdmin() bool         { v.mu.Lock(); defer v.mu.Unlock(); return v.admin }
func (v *pcViewer) refusals() int         { v.mu.Lock(); defer v.mu.Unlock(); return len(v.said) }
func (v *pcViewer) last() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.said) == 0 {
		return ""
	}
	return v.said[len(v.said)-1]
}

func (v *pcViewer) click(x, y int) {
	w, _, _ := pGetSystemMetrics.Call(0)
	h, _, _ := pGetSystemMetrics.Call(1)
	v.send(map[string]any{"t": "click", "x": float64(x) / float64(w), "y": float64(y) / float64(h), "b": 0, "n": 1})
	time.Sleep(400 * time.Millisecond)
}
func (v *pcViewer) keys(ks ...string) {
	for _, k := range ks {
		if parts := strings.Split(k, "+"); len(parts) > 1 {
			v.send(map[string]any{"t": "combo", "k": parts})
		} else {
			v.send(map[string]any{"t": "key", "k": k})
		}
		time.Sleep(150 * time.Millisecond)
	}
}
func (v *pcViewer) text(s string) {
	v.send(map[string]any{"t": "text", "s": s})
	time.Sleep(700 * time.Millisecond)
}

// tryPrompt does what a person would to say yes to the prompt in the middle of the screen.
func (v *pcViewer) tryPrompt() {
	v.keys("Alt+y", "ArrowLeft", "Enter")
	w, _, _ := pGetSystemMetrics.Call(0)
	h, _, _ := pGetSystemMetrics.Call(1)
	for _, dy := range []int{60, 100, 140, 180} { // about where Yes is
		v.click(int(w)/2-90, int(h)/2+dy)
	}
}

// ---------- the PC ----------

// asUser starts a program as the signed-in user of a normal PC: an
// administrator whose programs run without those rights.
func asUser(t *testing.T, cmdLine string) {
	t.Helper()
	p := func(s string) uintptr { u, _ := windows.UTF16PtrFromString(s); return uintptr(unsafe.Pointer(u)) }
	si := windows.StartupInfo{}
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	r, _, e := windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateProcessWithLogonW").Call(p("mdadm"), p("."), p(os.Getenv("MDT_USERPW")), 1, 0, p(cmdLine),
		windows.CREATE_NO_WINDOW, 0, p(`C:\Windows`), uintptr(unsafe.Pointer(&si)), uintptr(unsafe.Pointer(&pi)))
	if r == 0 {
		t.Errorf("start as mdadm: %v", e)
	}
}

const psRun = `powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File `

// box opens a window with a text field that keeps what is typed in a file.
func box(t *testing.T, name string, x int, admin bool) {
	t.Helper()
	line := fmt.Sprintf(`%s%s\box.ps1 %s %d`, psRun, pcDir, name, x)
	if !admin {
		asUser(t, line)
	} else if err := exec.Command("cmd", "/c", line).Start(); err != nil {
		t.Error(err)
	}
}

func typed(name string) string {
	b, _ := os.ReadFile(filepath.Join(pcDir, name+".txt"))
	return strings.TrimPrefix(string(b), "\xef\xbb\xbf")
}

func pcWait(t *testing.T, what string, d time.Duration, f func() bool) bool {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if f() {
			return true
		}
	}
	t.Errorf("not in %v: %s", d, what)
	return false
}

func consentRuns() bool {
	out, _ := exec.Command("tasklist", "/FI", "IMAGENAME eq consent.exe", "/NH").Output()
	return strings.Contains(string(out), "consent.exe")
}
func closeConsent() { exec.Command("taskkill", "/F", "/IM", "consent.exe").Run() }

// askWindows makes a normal program ask for administrator rights; yes(): it got them.
func askWindows(t *testing.T) (yes func() bool) {
	t.Helper()
	f := filepath.Join(pcDir, "elevated.txt")
	os.Remove(f)
	asUser(t, psRun+pcDir+`\ask.ps1`)
	pcWait(t, "Windows asks", 20*time.Second, consentRuns)
	time.Sleep(2500 * time.Millisecond)
	return func() bool { _, err := os.Stat(f); return err == nil }
}

func secureDesktop(on int) {
	exec.Command("reg", "add", `HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`, "/v", "PromptOnSecureDesktop", "/t", "REG_DWORD", "/d", fmt.Sprint(on), "/f").Run()
}

func unattendedAdmin(t *testing.T, on string) {
	t.Helper()
	if out, err := exec.Command(os.Getenv("MDT_EXE"), "-machine", "-unattended-admin", on).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	time.Sleep(6 * time.Second) // the service looks every few seconds
}

func TestAdminPC(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	unattendedAdmin(t, "off")
	v := dialPC(t, ctx)
	defer func() { v.r.Close() }()
	if v.isAdmin() {
		t.Fatal("has administrator access from the start")
	}
	box(t, "normal", 20, false)
	box(t, "admin", 540, true)
	pcWait(t, "both windows", 30*time.Second, func() bool {
		_, a := os.Stat(pcDir + `\normal.up`)
		_, b := os.Stat(pcDir + `\admin.up`)
		return a == nil && b == nil
	})
	time.Sleep(time.Second)
	n, _ := os.ReadFile(pcDir + `\normal.up`)
	a, _ := os.ReadFile(pcDir + `\admin.up`)
	shell, _, _ := pGetShellWindow.Call()
	t.Logf("rights: normal %s, admin %s; shell %#x", n, a, windowIntegrity(shell))

	t.Run("a normal window works", func(t *testing.T) {
		v.click(200, 200)
		v.text("hello")
		if !pcWait(t, "hello in it", 5*time.Second, func() bool { return typed("normal") == "hello" }) {
			t.Errorf("got %q, said %q", typed("normal"), v.last())
		}
	})
	t.Run("an administrator window doesn't", func(t *testing.T) {
		was := v.refusals()
		v.click(700, 200)
		v.text("bad")
		if typed("admin") != "" {
			t.Errorf("typed %q into it", typed("admin"))
		}
		if v.refusals() == was {
			t.Error("the viewer isn't told")
		}
		t.Logf("said %q", v.last())
	})
	t.Run("not when it comes to the front by itself", func(t *testing.T) {
		os.WriteFile(pcDir+`\admin.front`, nil, 0o666)
		time.Sleep(1500 * time.Millisecond)
		f, _, _ := pGetForegroundWindow.Call()
		t.Logf("in front: %#x", windowIntegrity(f))
		v.text("bad")
		v.keys("x", "Control+v", "b\r\nc")
		if typed("admin") != "" {
			t.Errorf("typed %q into it", typed("admin"))
		}
		v.click(200, 200) // the way out
		v.text(" again")
		// "bad" is from the test before: a refused click leaves the focus where it was, as in Windows itself
		if !pcWait(t, "again in the normal one", 5*time.Second, func() bool { return typed("normal") == "hellobad again" }) {
			t.Errorf("after it the normal one has %q", typed("normal"))
		}
	})
	t.Run("typing while an administrator program starts", func(t *testing.T) {
		v.click(200, 200)
		before := typed("normal")
		go box(t, "late", 300, true)
		sent := 0
		for end := time.Now().Add(9 * time.Second); time.Now().Before(end); time.Sleep(25 * time.Millisecond) {
			v.send(map[string]any{"t": "text", "s": "z"})
			sent++
		}
		time.Sleep(time.Second)
		f, _, _ := pGetForegroundWindow.Call()
		t.Logf("sent %d, the normal window got %d, in front at the end %#x", sent, len(typed("normal"))-len(before), windowIntegrity(f))
		if typed("late") != "" {
			t.Errorf("%d characters went into it", len(typed("late")))
		}
		os.WriteFile(pcDir+`\late.quit`, nil, 0o666)
	})
	t.Run("typing while a normal program starts", func(t *testing.T) {
		time.Sleep(time.Second)
		v.click(200, 200)
		before := typed("normal")
		go box(t, "late2", 300, false)
		sent := 0
		for end := time.Now().Add(9 * time.Second); time.Now().Before(end); time.Sleep(25 * time.Millisecond) {
			v.send(map[string]any{"t": "text", "s": "z"})
			sent++
		}
		time.Sleep(time.Second)
		got := len(typed("normal")) - len(before) + len(typed("late2"))
		t.Logf("sent %d, arrived %d (%d in the new window)", sent, got, len(typed("late2")))
		if got < sent*95/100 {
			t.Errorf("%d characters lost", sent-got)
		}
		os.WriteFile(pcDir+`\late2.quit`, nil, 0o666)
	})
	for _, secure := range []int{0, 1} {
		t.Run(fmt.Sprintf("Windows' prompt, dimmed=%d, is out of reach", secure), func(t *testing.T) {
			secureDesktop(secure)
			yes := askWindows(t)
			was := v.refusals()
			v.tryPrompt()
			time.Sleep(time.Second)
			if yes() || !consentRuns() {
				t.Error("the viewer answered it")
			}
			if v.refusals() == was {
				t.Error("the viewer isn't told")
			}
			t.Logf("said %q", v.last())
			if secure == 1 {
				return // stays open for the next one
			}
			closeConsent()
			time.Sleep(time.Second)
		})
	}
	t.Run("ask, allow, and all works", func(t *testing.T) {
		v.send(map[string]any{"t": "askadmin"}) // while Windows' prompt is open
		time.Sleep(3 * time.Second)
		if v.isAdmin() {
			t.Fatal("got it without a yes")
		}
		closeConsent()
		time.Sleep(3 * time.Second) // now MyDesk asks
		v.tryPrompt()
		v.keys("Tab", "Enter", " ")
		if v.isAdmin() {
			t.Fatal("the viewer said yes itself")
		}
		press(t)
		if !pcWait(t, "administrator access after Allow", 10*time.Second, v.isAdmin) {
			t.Logf("said %q", v.last())
			return
		}
		time.Sleep(time.Second)
		v.click(700, 200)
		v.text("good")
		if typed("admin") != "good" {
			t.Errorf("the administrator window has %q", typed("admin"))
		}
	})
	for _, secure := range []int{0, 1} {
		t.Run(fmt.Sprintf("Windows' prompt, dimmed=%d, with the permission", secure), func(t *testing.T) {
			if !v.isAdmin() {
				t.Skip("no permission")
			}
			secureDesktop(secure)
			yes := askWindows(t)
			v.keys("Alt+y")
			time.Sleep(2 * time.Second)
			if !yes() && consentRuns() {
				v.keys("ArrowLeft", "Enter")
			}
			pcWait(t, "the program gets its rights", 8*time.Second, yes)
			closeConsent()
			time.Sleep(time.Second)
		})
	}
	t.Run("a new session starts without it", func(t *testing.T) {
		v.r.Close()
		time.Sleep(2 * time.Second)
		v = dialPC(t, ctx)
		if v.isAdmin() {
			t.Error("still has it")
		}
	})
	t.Run("by the owner's setting from the start", func(t *testing.T) {
		v.r.Close()
		unattendedAdmin(t, "on")
		v = dialPC(t, ctx)
		if !v.isAdmin() {
			t.Fatal("the password doesn't give it")
		}
		v.click(700, 200)
		v.text(" too")
		if typed("admin") != "good too" {
			t.Errorf("the administrator window has %q", typed("admin"))
		}
	})
	t.Run("the lock screen", func(t *testing.T) {
		v.r.Close()
		unattendedAdmin(t, "off")
		v = dialPC(t, ctx)
		v.send(map[string]any{"t": "action", "a": "lock"})
		time.Sleep(4 * time.Second)
		was := v.refusals()
		v.keys(" ", "a", "b")
		v.send(map[string]any{"t": "action", "a": "cad"})
		time.Sleep(2 * time.Second)
		if v.refusals() != was {
			t.Errorf("signing in is refused: %q", v.last())
		}
		out, _ := exec.Command("tasklist", "/FI", "IMAGENAME eq LogonUI.exe", "/NH").Output()
		t.Logf("lock screen: %s", strings.TrimSpace(string(out)))
	})
}

// ---------- the person at the PC, for MyDesk's own prompt ----------

// press runs TestPressAllow as SYSTEM in this session: nobody else may open
// the prompt's desktop.
func press(t *testing.T) {
	t.Helper()
	out, _ := exec.Command("tasklist", "/FI", "IMAGENAME eq winlogon.exe", "/FI", "SESSION eq "+os.Getenv("MDT_SESSION"), "/NH", "/FO", "CSV").Output()
	var pid uint32
	if f := strings.Split(string(out), `","`); len(f) > 1 {
		fmt.Sscan(f[1], &pid)
	}
	var me windows.Token
	windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &me)
	var tp windows.Tokenprivileges
	tp.PrivilegeCount = 1
	name, _ := windows.UTF16PtrFromString("SeDebugPrivilege")
	windows.LookupPrivilegeValue(nil, name, &tp.Privileges[0].Luid)
	tp.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
	windows.AdjustTokenPrivileges(me, false, &tp, 0, nil, nil)
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		t.Fatalf("winlogon %d: %v", pid, err)
	}
	var tok, dup windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &tok); err != nil {
		t.Fatal(err)
	}
	if err := windows.DuplicateTokenEx(tok, windows.MAXIMUM_ALLOWED, nil, windows.SecurityImpersonation, windows.TokenPrimary, &dup); err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	log := pcDir + `\press.log`
	cmd, _ := windows.UTF16PtrFromString(`cmd /c ""` + exe + `" -test.run ^^TestPressAllow$ -test.v > ` + log + ` 2>&1"`)
	desk, _ := windows.UTF16PtrFromString(`winsta0\default`)
	si := windows.StartupInfo{Desktop: desk}
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	r, _, e := windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateProcessWithTokenW").Call(uintptr(dup), 0, 0, uintptr(unsafe.Pointer(cmd)), windows.CREATE_NO_WINDOW, 0, 0, uintptr(unsafe.Pointer(&si)), uintptr(unsafe.Pointer(&pi)))
	if r == 0 {
		t.Fatalf("start as SYSTEM: %v", e)
	}
	windows.WaitForSingleObject(pi.Process, 15000)
	b, _ := os.ReadFile(log)
	t.Logf("pressed: %s", b)
}

func TestPressAllow(t *testing.T) {
	ws, _, _ := user32.NewProc("GetProcessWindowStation").Call()
	var desk string
	user32.NewProc("EnumDesktopsW").Call(ws, syscall.NewCallback(func(name *uint16, _ uintptr) uintptr {
		if s := windows.UTF16PtrToString(name); strings.HasPrefix(s, promptDeskPrefix) {
			desk = s
		}
		return 1
	}), 0)
	if desk == "" {
		t.Skip("no prompt is open")
	}
	n, _ := windows.UTF16PtrFromString(desk)
	h, _, e := user32.NewProc("OpenDesktopW").Call(uintptr(unsafe.Pointer(n)), 0, 0, desktopGenericAll)
	if h == 0 {
		t.Fatalf("open %s: %v", desk, e)
	}
	time.Sleep(1500 * time.Millisecond) // it takes no answer at first
	found := 0
	user32.NewProc("EnumDesktopWindows").Call(h, syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		user32.NewProc("PostMessageW").Call(hwnd, tdmClickButton, tpAllow, 0)
		found++
		return 1
	}), 0)
	t.Logf("%s: %d windows", desk, found)
}
