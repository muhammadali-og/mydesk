//go:build windows

package main

// Following the input desktop (service mode).
//
// The desktop helper runs as SYSTEM inside the console session, which lets a
// thread attach to whichever desktop currently receives input: "Default",
// "Winlogon" (lock and sign-in screen, Ctrl+Alt+Del screen, UAC prompt) or
// "Screen-saver". GDI capture and SendInput only reach the desktop the
// calling thread is attached to, so capture loops and the input worker
// re-attach whenever the input desktop changes. A normal user process is
// denied access to Winlogon, which is why the user-mode run only pauses.

import (
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// followInputDesktop is set once by the service helper before any session
// starts; the user-mode run leaves it false and behaves as before.
var followInputDesktop bool

// all DESKTOP_* rights except DELETE etc., plus GENERIC_WRITE
const desktopFollowAccess = 0x01FF | 0x40000000

var (
	pSetThreadDesktop = user32.NewProc("SetThreadDesktop")
	pGetThreadDesktop = user32.NewProc("GetThreadDesktop")
)

func desktopName(h uintptr) string {
	var buf [64]uint16
	var needed uint32
	r, _, _ := pGetUserObjectInformationW.Call(h, uoiName, uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)*2), uintptr(unsafe.Pointer(&needed)))
	if r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:])
}

// deskFollower attaches one OS thread to the input desktop. All methods must
// be called from that thread (runtime.LockOSThread).
type deskFollower struct {
	orig uintptr // the thread's desktop at the start (not owned)
	cur  uintptr // owned handle of the desktop we switched to
	name string
}

func newDeskFollower() *deskFollower {
	h, _, _ := pGetThreadDesktop.Call(uintptr(windows.GetCurrentThreadId()))
	return &deskFollower{orig: h, name: desktopName(h)}
}

// sync attaches the thread to the current input desktop and reports whether
// that changed anything.
func (d *deskFollower) sync() (name string, changed bool) {
	h, _, _ := pOpenInputDesktop.Call(0, 0, desktopFollowAccess)
	if h == 0 { // during a desktop switch, or no rights (user mode)
		return d.name, false
	}
	n := desktopName(h)
	if (n != "" && n == d.name) || isPromptDesktop(n) {
		// never attach to the trust prompt's private desktop (securedesk_windows.go)
		pCloseDesktop.Call(h)
		return n, false
	}
	if r, _, _ := pSetThreadDesktop.Call(h); r == 0 {
		pCloseDesktop.Call(h)
		return d.name, false
	}
	if d.cur != 0 {
		pCloseDesktop.Call(d.cur)
	}
	d.cur, d.name = h, n
	return n, true
}

// release moves the thread back to its original desktop. If that fails the
// caller must not unlock the thread: it would return to the Go scheduler
// still attached to the Winlogon desktop.
func (d *deskFollower) release() bool {
	if d.cur == 0 {
		return true
	}
	if r, _, _ := pSetThreadDesktop.Call(d.orig); r == 0 {
		return false
	}
	pCloseDesktop.Call(d.cur)
	d.cur = 0
	return true
}

var (
	inputOnce sync.Once
	inputJobs chan func(blocked bool)
)

// onInputDesktop runs f (input injection) on a dedicated thread attached to
// the current input desktop. In user mode f simply runs on the caller.
// Input is dropped while the input desktop is a trust prompt's.
func onInputDesktop(f func()) {
	if !followInputDesktop {
		if !promptDesktopActive() {
			f()
		}
		return
	}
	inputOnce.Do(func() {
		inputJobs = make(chan func(bool))
		go func() {
			runtime.LockOSThread() // for the life of the process
			d := newDeskFollower()
			for job := range inputJobs {
				name, _ := d.sync()
				job(isPromptDesktop(name) || promptDesktopActive())
			}
		}()
	})
	done := make(chan struct{})
	inputJobs <- func(blocked bool) {
		defer close(done)
		if !blocked {
			f()
		}
	}
	<-done
}
