package main

// Privacy mode (roadmap #4): the PC's own monitors show black and its own
// keyboard and mouse do nothing, while the remote session still sees and
// controls the desktop. A black, click-through, topmost window covers each
// monitor and is left out of screen capture (WDA_EXCLUDEFROMCAPTURE,
// Windows 10 2004+). Low-level hooks drop input that was not injected.
// Ctrl+Alt+Del still reaches Windows and its secure screen (the Winlogon
// desktop) is never covered, so the PC user is never locked out.

import (
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	pPvSetDisplayAffinity = user32TR.NewProc("SetWindowDisplayAffinity")
	pPvSetLayeredAttrs    = user32TR.NewProc("SetLayeredWindowAttributes")
	pPvShowWindow         = user32TR.NewProc("ShowWindow")
	pPvSetHook            = user32TR.NewProc("SetWindowsHookExW")
	pPvUnhook             = user32TR.NewProc("UnhookWindowsHookEx")
	pPvCallNextHook       = user32TR.NewProc("CallNextHookEx")
	pPvMsgWait            = user32TR.NewProc("MsgWaitForMultipleObjectsEx")
	pPvPeekMessage        = user32TR.NewProc("PeekMessageW")
	pPvPostThreadMessage  = user32TR.NewProc("PostThreadMessageW")
	pPvBeginPaint         = user32TR.NewProc("BeginPaint")
	pPvEndPaint           = user32TR.NewProc("EndPaint")
	pPvGetClientRect      = user32TR.NewProc("GetClientRect")
	pPvDrawText           = user32TR.NewProc("DrawTextW")
	pPvSetTextColor       = gdi32.NewProc("SetTextColor")
	pPvSetBkMode          = gdi32.NewProc("SetBkMode")
	pPvGetStockObject     = gdi32.NewProc("GetStockObject")
)

const (
	pvExStyle = 0x00000008 | 0x00000080 | 0x08000000 | 0x00080000 | 0x00000020 // TOPMOST|TOOLWINDOW|NOACTIVATE|LAYERED|TRANSPARENT (click-through)
	pvStyle   = 0x80000000                                                     // WS_POPUP
	pvRaise   = 0x0001 | 0x0002 | 0x0010                                       // SWP_NOSIZE|NOMOVE|NOACTIVATE
	pvMsg     = "Privacy mode: this PC is being used remotely."
)

var errPrivacyUnsupported = errors.New("privacy mode needs Windows 10 version 2004 or later")

// privacySupported: WDA_EXCLUDEFROMCAPTURE exists from build 19041 (2004).
// Older builds accept it as WDA_MONITOR, which capture sees as black.
func privacySupported() bool {
	return windows.RtlGetVersion().BuildNumber >= 19041
}

var pvDisplayChanged atomic.Bool // monitors were added, removed or resized

// --- who wants it: on while any session does ---

var privacy struct {
	mu    sync.Mutex
	users map[any]bool
	stop  *atomic.Bool
	tid   uint32
}

// setPrivacy turns privacy mode on or off for one owner (a session).
func setPrivacy(owner any, on bool) error {
	privacy.mu.Lock()
	defer privacy.mu.Unlock()
	if on {
		if privacy.users[owner] {
			return nil
		}
		if len(privacy.users) == 0 {
			stop, ready := &atomic.Bool{}, make(chan uint32)
			errc := make(chan error, 1)
			go privacyLoop(stop, ready, errc)
			select {
			case tid := <-ready:
				privacy.stop, privacy.tid = stop, tid
			case err := <-errc:
				return err
			}
			privacy.users = map[any]bool{}
		}
		privacy.users[owner] = true
		return nil
	}
	if !privacy.users[owner] {
		return nil
	}
	delete(privacy.users, owner)
	if len(privacy.users) == 0 {
		privacy.stop.Store(true)
		pPvPostThreadMessage.Call(uintptr(privacy.tid), wmNull, 0, 0) // wake the loop
	}
	return nil
}

func privacyActive() bool {
	privacy.mu.Lock()
	defer privacy.mu.Unlock()
	return len(privacy.users) > 0
}

// --- the covering windows and hooks, on one locked thread ---

type pvCover struct{ wins, hooks []uintptr }

var (
	pvClassOnce sync.Once
	pvClassErr  error
	pvClass     = windows.StringToUTF16Ptr("MyDeskPrivacy")
	pvText      = windows.StringToUTF16Ptr(pvMsg)
)

type pvPaint struct {
	HDC                uintptr
	Erase              int32
	Paint              rectW
	Restore, IncUpdate int32
	Reserved           [32]byte
}

var pvWndProc = syscall.NewCallback(func(h, msg, wp, lp uintptr) uintptr {
	switch msg {
	case 0x000F: // WM_PAINT: a quiet line of text on black
		var ps pvPaint
		dc, _, _ := pPvBeginPaint.Call(h, uintptr(unsafe.Pointer(&ps)))
		var rc rectW
		pPvGetClientRect.Call(h, uintptr(unsafe.Pointer(&rc)))
		pPvSetTextColor.Call(dc, 0x707070)
		pPvSetBkMode.Call(dc, 1)                                                                                       // TRANSPARENT
		pPvDrawText.Call(dc, uintptr(unsafe.Pointer(pvText)), ^uintptr(0), uintptr(unsafe.Pointer(&rc)), 0x1|0x4|0x20) // CENTER|VCENTER|SINGLELINE
		pPvEndPaint.Call(h, uintptr(unsafe.Pointer(&ps)))
		return 0
	case 0x0021: // WM_MOUSEACTIVATE
		return 3 // MA_NOACTIVATE
	case 0x007E: // WM_DISPLAYCHANGE
		pvDisplayChanged.Store(true)
	}
	r, _, _ := pTrDefWindowProc.Call(h, msg, wp, lp)
	return r
})

// The hooks let injected input (the remote session's) through and drop the rest.
var (
	pvKeyHook = syscall.NewCallback(func(code, wp, lp uintptr) uintptr {
		if int32(code) >= 0 && (*[3]uint32)(uptr(lp))[2]&0x10 == 0 { // KBDLLHOOKSTRUCT.flags & LLKHF_INJECTED
			return 1
		}
		r, _, _ := pPvCallNextHook.Call(0, code, wp, lp)
		return r
	})
	pvMouseHook = syscall.NewCallback(func(code, wp, lp uintptr) uintptr {
		if int32(code) >= 0 && (*[4]uint32)(uptr(lp))[3]&0x3 == 0 { // MSLLHOOKSTRUCT.flags & (LLMHF_INJECTED|LOWER_IL_INJECTED)
			return 1
		}
		r, _, _ := pPvCallNextHook.Call(0, code, wp, lp)
		return r
	})
)

func newPvCover() (*pvCover, error) {
	inst, _, _ := pTrGetModuleHandle.Call(0)
	pvClassOnce.Do(func() {
		black, _, _ := pPvGetStockObject.Call(4) // BLACK_BRUSH
		wc := wndClassEx{WndProc: pvWndProc, Instance: inst, Background: black, ClassName: pvClass}
		wc.Size = uint32(unsafe.Sizeof(wc))
		if r, _, err := pTrRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
			pvClassErr = err
		}
	})
	if pvClassErr != nil {
		return nil, pvClassErr
	}
	if !privacySupported() {
		return nil, errPrivacyUnsupported
	}
	c := &pvCover{}
	for _, m := range listMonitors() {
		h, _, err := pTrCreateWindowEx.Call(pvExStyle, uintptr(unsafe.Pointer(pvClass)), uintptr(unsafe.Pointer(pvText)), pvStyle,
			uintptr(m.X), uintptr(m.Y), uintptr(m.W), uintptr(m.H), 0, 0, inst, 0)
		if h == 0 {
			c.close()
			return nil, err
		}
		c.wins = append(c.wins, h)
		pPvSetLayeredAttrs.Call(h, 0, 255, 2) // LWA_ALPHA, opaque
		// Never show a cover that capture would see: the remote screen would go black too.
		if r, _, _ := pPvSetDisplayAffinity.Call(h, 0x11); r == 0 { // WDA_EXCLUDEFROMCAPTURE
			c.close()
			return nil, errPrivacyUnsupported
		}
		pPvShowWindow.Call(h, 4) // SW_SHOWNOACTIVATE
	}
	for _, hk := range []struct{ id, fn uintptr }{{13, pvKeyHook}, {14, pvMouseHook}} { // WH_KEYBOARD_LL, WH_MOUSE_LL
		h, _, err := pPvSetHook.Call(hk.id, hk.fn, inst, 0)
		if h == 0 {
			c.close()
			return nil, err
		}
		c.hooks = append(c.hooks, h)
	}
	return c, nil
}

// raise keeps the covers above windows that became topmost later.
func (c *pvCover) raise() {
	if c == nil {
		return
	}
	for _, h := range c.wins {
		pSetWindowPos.Call(h, ^uintptr(0), 0, 0, 0, 0, pvRaise) // HWND_TOPMOST
	}
}

func (c *pvCover) close() {
	if c == nil {
		return
	}
	for _, h := range c.hooks {
		pPvUnhook.Call(h)
	}
	for _, h := range c.wins {
		pTrDestroyWindow.Call(h)
	}
	c.wins, c.hooks = nil, nil
}

// privacyLoop owns the covers and pumps the messages the hooks need (a hook
// thread that doesn't pump would delay every remote input). In service mode
// it follows the input desktop, so locking and unlocking can't uncover it.
func privacyLoop(stop *atomic.Bool, ready chan<- uint32, errc chan<- error) {
	runtime.LockOSThread()
	var d *deskFollower
	if followInputDesktop {
		d = newDeskFollower()
		d.sync()
	}
	done := func() {
		if d == nil || d.release() { // else stay locked: the thread is attached to another desktop
			runtime.UnlockOSThread()
		}
	}
	c, err := newPvCover()
	if err != nil {
		done()
		errc <- err
		return
	}
	ready <- windows.GetCurrentThreadId()
	var m trayMsg
	wait := uintptr(500)
	if d != nil {
		wait = 100 // a new input desktop stays uncovered until the next pass
	}
	raised := time.Now()
	for !stop.Load() {
		pPvMsgWait.Call(0, 0, wait, 0x04FF, 0x4) // QS_ALLINPUT, MWMO_INPUTAVAILABLE
		for {
			if r, _, _ := pPvPeekMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0, 1); r == 0 { // PM_REMOVE
				break
			}
			pTrTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			pTrDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
		}
		rebuild := pvDisplayChanged.Swap(false)
		if d != nil {
			if n := inputDesktopName(); n != "" && n != d.name && !isPromptDesktop(n) {
				c.close() // a thread with windows or hooks can't change desktop
				c = nil
				d.sync()
			}
		}
		// The secure desktop (Ctrl+Alt+Del, sign-in) is the PC user's way out: never cover it.
		secure := d != nil && strings.EqualFold(d.name, "Winlogon")
		if (rebuild || c == nil) && !secure {
			c.close()
			c, _ = newPvCover() // on failure c is nil and the next pass tries again
		}
		if time.Since(raised) >= 500*time.Millisecond { // not on every local mouse move
			c.raise()
			raised = time.Now()
		}
	}
	c.close()
	done()
}

func inputDesktopName() string {
	h, _, _ := pOpenInputDesktop.Call(0, 0, desktopReadObjects)
	if h == 0 {
		return ""
	}
	defer pCloseDesktop.Call(h)
	return desktopName(h)
}
