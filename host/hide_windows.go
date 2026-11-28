//go:build windows

package main

import (
	"os/exec"
	"runtime"
	"syscall"
)

// keepAwake stops Windows from sleeping while MyDesk runs (the display may
// still turn off). The execution state is per-thread, so a locked goroutine
// holds it for the life of the process.
func keepAwake() {
	go func() {
		runtime.LockOSThread()
		const esContinuous, esSystemRequired = 0x80000000, 0x00000001
		kernel32.NewProc("SetThreadExecutionState").Call(esContinuous | esSystemRequired)
		select {}
	}()
}

// hideWindow keeps helper processes (cloudflared) from opening a console.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}
