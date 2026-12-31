//go:build windows

package main

// Administrator access of a remote session. In service mode the helper that
// injects the viewer's input is SYSTEM, so nothing in Windows keeps that input
// out of Windows' own prompts and of programs run as administrator. Without
// perms.Admin MyDesk does it itself, right before each press. Without service
// mode Windows refuses such input silently; the same look then only tells the
// viewer why nothing happens.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	pGetForegroundWindow   = user32.NewProc("GetForegroundWindow")
	pGetGUIThreadInfo      = user32.NewProc("GetGUIThreadInfo")
	pGetShellWindow        = user32.NewProc("GetShellWindow")
	pWindowFromPoint       = user32.NewProc("WindowFromPoint")
	pGetAncestor           = user32.NewProc("GetAncestor")
	pGetWindowThreadProcID = user32.NewProc("GetWindowThreadProcessId")
	pWTSQuerySessionInfo   = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")
)

// pressAt is where input is about to go.
type pressAt int

const (
	atMove  pressAt = iota // the pointer only moves
	atMouse                // a mouse button
	atWheel
	atKeys
)

// pressScene is what adminBlocked decides by.
type pressScene struct {
	winlogon  bool // Windows' secure desktop: sign-in, lock screen, Ctrl+Alt+Del screen or its administrator prompt
	signIn    bool // ... nobody is signed in, or the PC is locked
	consent   bool // ... Windows' administrator prompt is in front or under the pointer
	front     bool // the window with the keyboard has more rights than the user
	unknown   bool // a program is coming to the front but has no window there yet: keys already wait for it
	pointer   bool // the window that gets the click has
	touchKeys bool // the pointer is on Windows' touch keyboard, which types into the window in front
}

func (s pressScene) blocked(at pressAt) bool {
	if s.winlogon {
		return !s.signIn || s.consent
	}
	switch at {
	case atMouse: // not s.front: a click on a normal window is the way out from behind the other one
		return s.pointer || s.front && s.touchKeys
	case atWheel: // it goes to either, by a setting of the user
		return s.front || s.pointer
	case atKeys:
		return s.front || s.unknown
	}
	return false
}

// adminBlocked reports whether input needs administrator access right now.
// Call on the thread that injects it. A variable so tests can replace it.
//
// shortcut: a program the viewer started can change windows between this look
// and the press (surely with a low-level input hook, else by luck). To close
// that, inject from a process with the user's rights, so Windows decides itself.
var adminBlocked = func(at pressAt) bool { return lookAtPress(at).blocked(at) }

type guiThreadInfo struct {
	Size, Flags                                        uint32
	Active, Focus, Capture, MenuOwner, MoveSize, Caret uintptr
	CaretRect                                          rectW
}

func lookAtPress(at pressAt) (s pressScene) {
	desk, _, _ := pGetThreadDesktop.Call(uintptr(windows.GetCurrentThreadId()))
	name := desktopName(desk)
	s.winlogon = name == "Winlogon" || name == "" // unknown: refuse
	if at == atMove && !s.winlogon {
		return s
	}
	front, _, _ := pGetForegroundWindow.Call()
	under := uintptr(0)
	if at != atKeys {
		x, y := cursorPos()
		under, _, _ = pWindowFromPoint.Call(uintptr(uint32(x)) | uintptr(uint32(y))<<32) // a POINT by value
	}
	if s.winlogon {
		s.signIn = signInScreen()
		s.consent = windowOf(front, "consent.exe") || windowOf(under, "consent.exe")
		return s
	}
	gi, keys := focusInfo()
	if at == atKeys && isElevated() { // else Windows itself refuses, once the window is there
		for i := 0; front == 0 && keys && i < 10; i++ {
			time.Sleep(10 * time.Millisecond)
			front, _, _ = pGetForegroundWindow.Call()
			gi, keys = focusInfo()
		}
		s.unknown = front == 0 && keys
	}
	shell, _, _ := pGetShellWindow.Call()
	user := max(uint32(mediumIntegrity), windowIntegrity(shell)) // higher where the user's own programs are: UAC is off
	s.front = aboveUser(front, user) || aboveUser(gi.Focus, user)
	if at != atKeys {
		root, _, _ := pGetAncestor.Call(under, 2) // GA_ROOT
		s.pointer = aboveUser(under, user) || aboveUser(root, user) || aboveUser(gi.Capture, user)
		s.touchKeys = s.front && under != 0 && windowOf(under, "textinputhost.exe")
	}
	return s
}

// focusInfo is about the program that gets the keys; false: there is none.
func focusInfo() (gi guiThreadInfo, ok bool) {
	gi.Size = uint32(unsafe.Sizeof(gi))
	r, _, _ := pGetGUIThreadInfo.Call(0, uintptr(unsafe.Pointer(&gi)))
	return gi, r != 0
}

const mediumIntegrity = 0x2000 // SECURITY_MANDATORY_MEDIUM_RID: a normal program

func windowPID(hwnd uintptr) (pid uint32) {
	pGetWindowThreadProcID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	return pid
}

// aboveUser: the window belongs to a program with more rights than the
// signed-in user's own. One that can't be read counts as such.
func aboveUser(hwnd uintptr, user uint32) bool {
	if hwnd == 0 {
		return false
	}
	pid := windowPID(hwnd)
	if pid == 0 {
		return false // the window just closed
	}
	level, uiAccess, err := processRights(pid)
	return err != nil || level > user || uiAccess
}

func windowIntegrity(hwnd uintptr) uint32 {
	if hwnd == 0 {
		return 0
	}
	level, _, _ := processRights(windowPID(hwnd))
	return level
}

// processRights: the integrity level of a process, and whether Windows lets
// it type into programs above that level (the on-screen keyboard).
func processRights(pid uint32) (level uint32, uiAccess bool, err error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, false, err
	}
	defer windows.CloseHandle(h)
	var tok windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		return 0, false, err
	}
	defer tok.Close()
	var buf [8]uint64 // aligned for the TOKEN_MANDATORY_LABEL
	n := uint32(0)
	if err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&buf[0])), uint32(unsafe.Sizeof(buf)), &n); err != nil {
		return 0, false, err
	}
	sid := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0])).Label.Sid
	level = sid.SubAuthority(uint32(sid.SubAuthorityCount()) - 1)
	runtime.KeepAlive(&buf)
	var ui uint32
	if err := windows.GetTokenInformation(tok, windows.TokenUIAccess, (*byte)(unsafe.Pointer(&ui)), 4, &n); err != nil {
		return 0, false, err
	}
	return level, ui != 0, nil
}

// windowOf: the window belongs to that program (or to one that can't be read).
func windowOf(hwnd uintptr, exe string) bool {
	if hwnd == 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, windowPID(hwnd))
	if err != nil {
		return true
	}
	defer windows.CloseHandle(h)
	var buf [windows.MAX_PATH]uint16
	n := uint32(len(buf))
	return windows.QueryFullProcessImageName(h, 0, &buf[0], &n) != nil || strings.EqualFold(filepath.Base(windows.UTF16ToString(buf[:n])), exe)
}

// signInScreen: nobody is signed in on this PC's screen, or it is locked, so
// the secure desktop is no administrator prompt. A variable for tests.
var signInScreen = func() bool {
	const infoEx, current = 25, 0xFFFFFFFF // WTSSessionInfoEx, WTS_CURRENT_SESSION
	var p *byte
	var n uint32
	if r, _, _ := pWTSQuerySessionInfo.Call(0, current, infoEx, uintptr(unsafe.Pointer(&p)), uintptr(unsafe.Pointer(&n))); r == 0 {
		return false
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(p)))
	return lockedOrEmpty(unsafe.Slice(p, n))
}

// lockedOrEmpty reads a WTSINFOEXW. What it doesn't know counts as signed in.
func lockedOrEmpty(b []byte) bool {
	const flagsAt, userAt = 16, 86
	if len(b) < userAt+2 || b[0] != 1 { // Level 1
		return false
	}
	locked := b[flagsAt]|b[flagsAt+1]|b[flagsAt+2]|b[flagsAt+3] == 0 // WTS_SESSIONSTATE_LOCK; 1 = unlocked, -1 = unknown
	return locked || b[userAt]|b[userAt+1] == 0
}

// ---------- asking the person at the PC ----------

const (
	adminAskTime = 30 * time.Second // the prompt stays this long
	adminAskWait = 2 * time.Minute  // ... and waits this long for a lock screen or Windows prompt to go
)

var errNobodyThere = errors.New("Nobody could be asked: the lock screen or a Windows prompt is open on the PC.")

// adminPrompt asks the PC user on the private prompt desktop, out of reach of
// the viewer (securedesk_windows.go). It can't be shown over a Windows prompt,
// which is just when people ask, so it waits for that to be answered. Call on
// a goroutine of its own.
func adminPrompt(ctx context.Context, who string, service bool) (allowed bool, err error) {
	runtime.LockOSThread() // never unlocked, as nativePrompt
	d := adminDialog(who, service)
	d.gone = func() bool { return ctx.Err() != nil }
	for giveUp := time.Now().Add(adminAskWait); ; {
		var perr error
		err := onPromptDesktop(adminAskTime, func() {
			var button int
			button, _, _, perr = d.show(adminAskTime)
			allowed = button == tpAllow
		})
		if err == nil {
			return allowed, perr
		}
		if !errors.Is(err, errNotUserDesktop) {
			return false, err
		}
		if ctx.Err() != nil || time.Now().After(giveUp) {
			return false, errNobodyThere
		}
		sleepCtx(ctx, 500*time.Millisecond)
	}
}

// limitedAdmin: the signed-in user is an administrator whose programs run
// with normal rights, so approving Windows' prompt runs it as the same user.
func limitedAdmin() bool {
	var kind, n uint32
	err := windows.GetTokenInformation(windows.GetCurrentProcessToken(), windows.TokenElevationType, (*byte)(unsafe.Pointer(&kind)), 4, &n)
	return err == nil && kind == 3 // TokenElevationTypeLimited
}

// ---------- the session's side ----------

const adminSayGap = 3 * time.Second

// adminSay tells the viewer something about administrator access, next to a
// button to ask for it (an older viewer shows it as an error).
func (ss *session) adminSay(msg string) {
	ss.sendJSON(map[string]any{"t": "error", "admin": true, "msg": msg})
}

// adminRefused tells the viewer why its click or key did nothing.
func (ss *session) adminRefused() {
	now := time.Now().UnixMilli()
	if last := ss.adminSaid.Load(); ss.adminWait.Load() || now-last < adminSayGap.Milliseconds() || !ss.adminSaid.CompareAndSwap(last, now) {
		return
	}
	switch {
	case ss.srv.adminPC:
		ss.adminSay("That needs administrator access. The person at that PC can allow it.")
	case ss.srv.elevator() != nil:
		ss.adminSay("The program in front there runs as administrator, so MyDesk can't control it. The person at that PC can allow it.")
	default:
		ss.adminSay("The program in front there runs as administrator, so MyDesk can't control it. Someone at that PC has to do this part.")
	}
}

// adminNo is how often the PC user refused a viewer administrator access.
// Each No makes its next prompt wait longer, also when it connects again:
// they must not cover the PC user's screen.
type adminNo struct {
	n     int
	until time.Time // no new prompt before then
}

func (ss *session) adminKey() string {
	if d := ss.info.device; d != nil {
		return d.pub
	}
	return ss.info.IP
}

func (s *server) adminNoWait(key string) time.Duration {
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	return time.Until(s.adminNo[key].until)
}

func (s *server) adminDenied(key string) {
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	now := time.Now()
	for k, no := range s.adminNo {
		if now.Sub(no.until) > time.Hour {
			delete(s.adminNo, k)
		}
	}
	if s.adminNo == nil {
		s.adminNo = map[string]adminNo{}
	}
	n := s.adminNo[key].n + 1
	s.adminNo[key] = adminNo{n, now.Add(time.Duration(n) * time.Minute)}
}

// elevator restarts MyDesk in service mode after Windows asked for approval;
// nil where that isn't offered. Nobody could get back in with requests off:
// the password and the trusted devices don't come along.
func (s *server) elevator() func(leaving func()) error {
	if f := s.elevate.Load(); f != nil && !s.auth.config().NoInteractive {
		return *f
	}
	return nil
}

// askAdmin asks the person at the PC to give this session administrator
// access: at the viewer's wish, or from the session card. Only the answer to
// MyDesk's own prompt grants it, as a viewer can click everything else. An
// error says why nobody is asked.
func (ss *session) askAdmin() error {
	s := ss.srv
	elevate := s.elevator()
	p := ss.permissions()
	switch {
	case p.Admin:
		return nil
	case !p.Input:
		return errors.New("Administrator access goes together with control of the mouse and keyboard.")
	case !s.adminPC && elevate == nil:
		return errors.New("For administrator access, the PC needs Administrator chosen in MyDesk's Settings.")
	}
	if wait := s.adminNoWait(ss.adminKey()); wait > 0 {
		return fmt.Errorf("It was not allowed. You can ask again in %d s.", int(wait.Seconds())+1)
	}
	if !s.adminAsking.CompareAndSwap(false, true) {
		return errors.New("The person at the PC is already being asked.")
	}
	if !s.asks.admit(ss.info.IP) {
		s.adminAsking.Store(false)
		return errors.New("Too many requests. Try again in a minute.")
	}
	s.logf("%s (%s) asks for administrator access", ss.info.Name, ss.info.IP)
	ss.adminWait.Store(true)
	go func() {
		defer s.adminAsking.Store(false)
		defer ss.adminWait.Store(false)
		allowed, err := s.adminPrompt(ss.ctx, ss.info.Name, !s.adminPC)
		s.asks.release()
		switch {
		case err != nil:
			s.logf("administrator access: %v", err)
			if err != errNobodyThere {
				err = errors.New("MyDesk could not ask the person at the PC.")
			}
			ss.adminSay(err.Error())
		case !allowed:
			s.adminDenied(ss.adminKey())
			ss.adminSay("Administrator access was not allowed at the PC.")
		case s.adminPC:
			if ss.grantAdmin() {
				s.logf("%s (%s) has administrator access now", ss.info.Name, ss.info.IP)
			}
		case ss.ctx.Err() == nil && ss.permissions().Input:
			ss.elevatePC(elevate)
		}
	}()
	return nil
}

// elevatePC switches this PC to service mode for ss, which ends every session.
// The viewer comes back by itself and is asked for in the service's prompt.
func (ss *session) elevatePC(elevate func(leaving func()) error) {
	s := ss.srv
	err := elevate(func() { ss.sendJSON(map[string]string{"t": "elevating"}) })
	switch {
	case err == nil:
	case errors.Is(err, errUACDeclined):
		ss.adminSay("Windows' own prompt was not approved at the PC, so nothing has changed.")
	default:
		s.logf("service mode for %s: %v", ss.info.Name, err)
		ss.adminSay("MyDesk could not switch to Administrator on the PC, so administrator access isn't possible.")
	}
}

// grantAdmin is the only way up for a running session: call it after the PC
// user allowed it in MyDesk's own prompt.
func (ss *session) grantAdmin() bool {
	ss.mu.Lock()
	ok := !ss.frozen && ss.ctx.Err() == nil && ss.srv.adminPC && ss.srv.hostLimits(ss.perm).Input
	if ok {
		ss.perm.Admin = true
	}
	ss.mu.Unlock()
	if ok {
		ss.sendJSON(map[string]any{"t": "perm", "perm": ss.permissions()})
	}
	return ok
}
