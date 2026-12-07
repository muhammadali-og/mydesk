//go:build windows

package main

// The private desktop the trust prompt is shown on, like UAC's secure
// desktop. In service mode the helper injects remote input as SYSTEM on the
// input desktop, so a prompt window there could be clicked by the viewer it
// is about; and UIPI does not stop a program of the user from covering it
// with a click-through window. A desktop of its own, that only this
// process's account may open, takes it out of reach of both. The input
// follower (desktop_windows.go) never attaches to it, and remote input and
// capture pause while it is shown (promptDesks).

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	pCreateDesktopW = user32.NewProc("CreateDesktopW")
	pSwitchDesktop  = user32.NewProc("SwitchDesktop")
)

const (
	desktopSwitchDesktop = 0x0100
	desktopGenericAll    = 0x10000000 // GENERIC_ALL
)

var errNotUserDesktop = errors.New("the input desktop is not the user's desktop")

// onPromptDesktop shows f's windows on a new private desktop and switches
// the screen to it, then always switches back to the desktop that had the
// input before (also on a panic, and from a watchdog after timeout+5 s) and
// destroys it. Only done while the user's own desktop ("Default") has the
// input; on the sign-in or lock screen it returns errNotUserDesktop. Call on
// a locked OS thread that owns no windows. On an error f did not run.
func onPromptDesktop(timeout time.Duration, f func()) error {
	in, _, _ := pOpenInputDesktop.Call(0, 0, desktopReadObjects|desktopSwitchDesktop)
	if in == 0 {
		return errNotUserDesktop
	}
	defer pCloseDesktop.Call(in)
	if desktopName(in) != "Default" {
		return errNotUserDesktop
	}

	// Only this process's account (SYSTEM for the helper, the user in user
	// mode) may open the desktop.
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + tu.User.Sid.String() + ")")
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	name, _ := windows.UTF16PtrFromString(promptDeskPrefix + hex.EncodeToString(rnd[:]))
	h, _, e := pCreateDesktopW.Call(uintptr(unsafe.Pointer(name)), 0, 0, 0, desktopGenericAll, uintptr(unsafe.Pointer(&sa)))
	if h == 0 {
		return fmt.Errorf("CreateDesktop: %v", e)
	}
	defer pCloseDesktop.Call(h)

	old, _, _ := pGetThreadDesktop.Call(uintptr(windows.GetCurrentThreadId()))
	if r, _, e := pSetThreadDesktop.Call(h); r == 0 {
		return fmt.Errorf("SetThreadDesktop: %v", e)
	}
	defer pSetThreadDesktop.Call(old) // the dialog's windows are gone by then

	promptDesks.Add(1)
	defer promptDesks.Add(-1) // after the switch back below
	if r, _, e := pSwitchDesktop.Call(h); r == 0 {
		return fmt.Errorf("SwitchDesktop: %v", e)
	}
	var back sync.Once
	switchBack := func() { back.Do(func() { pSwitchDesktop.Call(in) }) }
	defer switchBack()
	done := make(chan struct{})
	defer close(done) // runs first: the watchdog stands down
	go func() {
		t := time.NewTimer(timeout + 5*time.Second)
		defer t.Stop()
		select {
		case <-done:
		case <-t.C:
			switchBack() // the dialog hangs: give the user the screen back
		}
	}()
	f()
	return nil
}
