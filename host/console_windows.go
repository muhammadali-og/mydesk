package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// attachParentConsole lets the GUI-subsystem exe print to the console it was
// started from (mydesk.exe -set-password, -service install, -help ...). Output
// that is already redirected to a file or pipe is left alone.
func attachParentConsole() {
	const attachParentProcess = ^uint32(0)
	if err := windows.NewLazySystemDLL("kernel32.dll").NewProc("AttachConsole").Find(); err != nil {
		return
	}
	r, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("AttachConsole").Call(uintptr(attachParentProcess))
	if r == 0 {
		return // no parent console (started from Explorer, a service, ...)
	}
	for _, s := range []struct {
		id   uint32
		name string
		dst  **os.File
		flag int
	}{
		{windows.STD_OUTPUT_HANDLE, "CONOUT$", &os.Stdout, os.O_WRONLY},
		{windows.STD_ERROR_HANDLE, "CONOUT$", &os.Stderr, os.O_WRONLY},
		{windows.STD_INPUT_HANDLE, "CONIN$", &os.Stdin, os.O_RDONLY},
	} {
		if h, err := windows.GetStdHandle(s.id); err == nil && h != 0 && h != windows.InvalidHandle {
			continue
		}
		if f, err := os.OpenFile(s.name, s.flag, 0); err == nil {
			*s.dst = f
		}
	}
}
