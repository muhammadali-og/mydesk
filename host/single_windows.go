package main

// Single instance: a named mutex decides who is first; a later launch sets a
// named event (the first instance shows its window) and exits.

import (
	"context"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// variables so tests can use private names
var (
	singleMutexName = `Local\MyDesk.App`
	singleEventName = `Local\MyDesk.App.Show`
)

// acquireSingleInstance returns true if this is the first instance. In a
// later instance it asks the first one to show its window and returns false.
// The returned function waits for such requests until ctx ends.
func acquireSingleInstance() (first bool, watch func(ctx context.Context, show func())) {
	muStr, evStr := singleMutexName, singleEventName
	if profileName != "" {
		muStr, evStr = muStr+"."+profileName, evStr+"."+profileName
	}
	evName, _ := syscall.UTF16PtrFromString(evStr)
	// the event first, so a racing second launch can always find it
	ev, err := windows.CreateEvent(nil, 0, 0, evName)
	if err != nil && err != windows.ERROR_ALREADY_EXISTS {
		return true, func(context.Context, func()) {} // cannot guard: run anyway
	}
	muName, _ := syscall.UTF16PtrFromString(muStr)
	mu, err := windows.CreateMutex(nil, false, muName)
	if err != nil && err != windows.ERROR_ALREADY_EXISTS {
		return true, func(context.Context, func()) {}
	}
	if err == windows.ERROR_ALREADY_EXISTS {
		_ = windows.SetEvent(ev)
		windows.CloseHandle(ev)
		windows.CloseHandle(mu)
		return false, nil
	}
	// handles stay open for the life of the process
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
