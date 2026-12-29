package main

// Single instance: a named mutex decides who is first; a later launch sets a
// named event (the first instance shows its window) and exits.

import (
	"context"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// variables so tests can use private names
var (
	singleMutexName = `Local\MyDesk.App`
	singleEventName = `Local\MyDesk.App.Show`
)

// singleAccess lets a normal copy find and call one that runs as administrator:
// two would share one web engine's data folder, which ends in a crash.
func singleAccess() *windows.SecurityAttributes {
	sd, err := windows.SecurityDescriptorFromString("D:(A;;GA;;;IU)(A;;GA;;;SY)(A;;GA;;;BA)S:(ML;;NW;;;ME)")
	if err != nil {
		return nil
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	return sa
}

// singleRelease lets another process become the first instance. Only for the
// very end of this one.
var singleRelease = func() {}

// appInstanceRunning reports whether a desktop app or front is running for this user.
func appInstanceRunning() bool {
	name, _ := syscall.UTF16PtrFromString(singleMutexName)
	h, err := windows.OpenMutex(windows.SYNCHRONIZE, false, name)
	if err != nil {
		return false
	}
	windows.CloseHandle(h)
	return true
}

// acquireSingleInstance returns true if this is the first instance. A later
// instance gets false; with show it first asks the running one for its window.
// The returned function waits for such requests until ctx ends.
func acquireSingleInstance(show bool) (first bool, watch func(ctx context.Context, show func())) {
	muStr, evStr := singleMutexName, singleEventName
	if profileName != "" {
		muStr, evStr = muStr+"."+profileName, evStr+"."+profileName
	}
	sa := singleAccess()
	evName, _ := syscall.UTF16PtrFromString(evStr)
	// the event first, so a racing second launch can always find it
	ev, err := windows.CreateEvent(sa, 0, 0, evName)
	if err == windows.ERROR_ACCESS_DENIED { // one started as administrator is running
		return false, nil
	}
	if err != nil && err != windows.ERROR_ALREADY_EXISTS {
		return true, func(context.Context, func()) {} // cannot guard: run anyway
	}
	muName, _ := syscall.UTF16PtrFromString(muStr)
	mu, err := windows.CreateMutex(sa, false, muName)
	if err != nil && err != windows.ERROR_ALREADY_EXISTS {
		return true, func(context.Context, func()) {}
	}
	if err == windows.ERROR_ALREADY_EXISTS {
		if show {
			_ = windows.SetEvent(ev)
		}
		windows.CloseHandle(ev)
		windows.CloseHandle(mu)
		return false, nil
	}
	singleRelease = func() { windows.CloseHandle(mu); windows.CloseHandle(ev) }
	// handles stay open for the life of the process, or until singleRelease
	return true, func(ctx context.Context, show func()) {
		for ctx.Err() == nil {
			r, _ := windows.WaitForSingleObject(ev, 500)
			if r == windows.WAIT_OBJECT_0 {
				show()
				time.Sleep(200 * time.Millisecond)
			}
		}
	}
}
