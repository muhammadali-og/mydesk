//go:build windows

package main

// Remote shortcuts. Windows acts on Win+V, Win+D, Alt+Tab, Ctrl+Esc and the
// like before any window sees them, so in a session they hit this PC instead
// of the remote one. While the viewer says its session has the keyboard
// (POST /ui/api/keycapture) and a MyDesk window is in front, a low-level
// keyboard hook swallows those keys and re-sends them as F21-F24, which
// Windows ignores; the viewer turns them back into Esc, Tab and Win.
// Any other window in front, and every key works locally as usual.

import (
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

var (
	pKhForeground    = user32TR.NewProc("GetForegroundWindow")
	pKhWindowText    = user32TR.NewProc("InternalGetWindowText") // never sends a message, so it can't stall the hook
	pKhAsyncKeyState = user32TR.NewProc("GetAsyncKeyState")
)

const (
	vkTab, vkCtrl, vkEsc, vkLWin, vkRWin = 0x09, 0x11, 0x1B, 0x5B, 0x5C
	vkF4                                 = 0x73
	vkF21, vkF22, vkF23, vkF24           = 0x84, 0x85, 0x86, 0x87
	keyUpFlag                            = 0x2 // KEYEVENTF_KEYUP
)

var (
	keyCapture  atomic.Bool
	keyHookOnce sync.Once
	keySendQ    = make(chan [2]uint16, 64) // {vk, flags}, sent in order
	keyHeld     [256]uint16                // stand-in for each swallowed key still down; hook thread only
)

// setKeyCapture is the viewer telling whether its session has the keyboard.
func setKeyCapture(on bool) {
	if on {
		keyHookOnce.Do(startKeyHook)
	}
	keyCapture.Store(on)
}

// keyStandIn: the key sent instead of a shortcut key, or 0 to let it through.
func keyStandIn(vk uint32, alt, ctrl bool) uint16 {
	switch {
	case vk == vkLWin || vk == vkRWin:
		return vkF24
	case vk == vkTab && alt:
		return vkF23
	case vk == vkEsc && (alt || ctrl):
		return vkF22
	case vk == vkF4 && alt:
		return vkF21 // would close this MyDesk window
	}
	return 0
}

func keyCaptureNow() bool {
	if !keyCapture.Load() {
		return false
	}
	h, _, _ := pKhForeground.Call()
	var buf [32]uint16
	n, _, _ := pKhWindowText.Call(h, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return strings.HasPrefix(syscall.UTF16ToString(buf[:n]), "MyDesk")
}

func queueKey(vk uint16, flags uint16) {
	select {
	case keySendQ <- [2]uint16{vk, flags}:
	default: // never block the hook; a full queue means input is stuck anyway
	}
}

var keyHookProc = syscall.NewCallback(func(code, wp, lp uintptr) uintptr {
	if int32(code) >= 0 {
		k := (*[3]uint32)(uptr(lp)) // KBDLLHOOKSTRUCT: vkCode, scanCode, flags
		vk, flags := k[0], k[2]
		if flags&0x10 == 0 && vk < 256 { // LLKHF_INJECTED: the remote session's own input passes
			if flags&0x80 != 0 { // LLKHF_UP
				if s := keyHeld[vk]; s != 0 {
					keyHeld[vk] = 0
					queueKey(s, keyUpFlag)
					return 1
				}
			} else if s := keyHeld[vk]; s != 0 { // auto-repeat
				queueKey(s, 0)
				return 1
			} else if keyCaptureNow() {
				ctrl, _, _ := pKhAsyncKeyState.Call(vkCtrl)
				if s := keyStandIn(vk, flags&0x20 != 0, ctrl&0x8000 != 0); s != 0 { // LLKHF_ALTDOWN
					keyHeld[vk] = s
					queueKey(s, 0)
					return 1
				}
			}
		}
	}
	r, _, _ := pPvCallNextHook.Call(0, code, wp, lp)
	return r
})

func startKeyHook() {
	go func() {
		for k := range keySendQ {
			sendKey(k[0], 0, uint32(k[1]))
		}
	}()
	go func() {
		// The hook thread is never unlocked: it owns the hook until the process exits.
		runtime.LockOSThread()
		inst, _, _ := pTrGetModuleHandle.Call(0)
		if h, _, _ := pPvSetHook.Call(13, keyHookProc, inst, 0); h == 0 { // WH_KEYBOARD_LL
			return
		}
		var m trayMsg
		for {
			if r, _, _ := pTrGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0); int32(r) <= 0 {
				return
			}
			pTrTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			pTrDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
		}
	}()
}
