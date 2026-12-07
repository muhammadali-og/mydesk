//go:build windows

package main

// Turning service mode on and off from the app (ROADMAP #2), and the
// notification process the service helper starts as the signed-in user.
//
// Both directions run `mydesk.exe -service install|uninstall` through a UAC
// prompt, so nothing changes without an administrator's approval: the
// control window's API can only ask Windows to show that prompt.

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	pShellExecuteExW = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")
	errUACDeclined   = errors.New("Windows did not get administrator approval (the prompt was cancelled)")
)

// shellExecuteInfo is SHELLEXECUTEINFOW.
type shellExecuteInfo struct {
	cbSize       uint32
	fMask        uint32
	hwnd         uintptr
	verb         *uint16
	file         *uint16
	parameters   *uint16
	directory    *uint16
	show         int32
	instApp      uintptr
	idList       uintptr
	class        *uint16
	keyClass     uintptr
	hotKey       uint32
	iconOrMonitr uintptr
	process      windows.Handle
}

const (
	seeMaskNoCloseProcess = 0x00000040
	seeMaskNoAsync        = 0x00000100
	seeMaskFlagNoUI       = 0x00000400
	swHide                = 0
)

// runElevated runs exe with args after a UAC prompt and waits for it. The
// program's exit code must be 0. owner is the window the prompt belongs to
// (0: none; Windows may then show the prompt minimised in the taskbar).
func runElevated(owner uintptr, exe string, args ...string) error {
	verb, _ := windows.UTF16PtrFromString("runas")
	file, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	params, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(args))
	if err != nil {
		return err
	}
	dir, _ := windows.UTF16PtrFromString(filepath.Dir(exe))
	info := shellExecuteInfo{
		fMask: seeMaskNoCloseProcess | seeMaskNoAsync | seeMaskFlagNoUI, hwnd: owner,
		verb: verb, file: file, parameters: params, directory: dir, show: swHide,
	}
	info.cbSize = uint32(unsafe.Sizeof(info))
	if r, _, e := pShellExecuteExW.Call(uintptr(unsafe.Pointer(&info))); r == 0 {
		if errors.Is(e, windows.ERROR_CANCELLED) {
			return errUACDeclined
		}
		return fmt.Errorf("start %s: %w", filepath.Base(exe), e)
	}
	if info.process == 0 {
		return errors.New("no process was started")
	}
	defer windows.CloseHandle(info.process)
	if _, err := windows.WaitForSingleObject(info.process, windows.INFINITE); err != nil {
		return err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(info.process, &code); err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("%s %s failed (exit code %d)", filepath.Base(exe), strings.Join(args, " "), code)
	}
	return nil
}

// serviceSwitch tracks a "turn service mode on" request of the desktop app,
// and when the service's control window last asked to turn it off.
type serviceSwitch struct {
	mu    sync.Mutex
	busy  bool
	err   string
	offAt time.Time
}

// claimOff allows one "turn off" prompt per two minutes: each request starts
// a UAC prompt, and approving one makes the others fail.
func (s *serviceSwitch) claimOff() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.offAt.IsZero() && time.Since(s.offAt) < 2*time.Minute {
		return false
	}
	s.offAt = time.Now()
	return true
}

func (s *serviceSwitch) state() (busy bool, errText string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy, s.err
}

// start runs f once at a time; false if a switch is already in progress.
func (s *serviceSwitch) start(f func() error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy {
		return false
	}
	s.busy, s.err = true, ""
	go func() {
		err := f()
		s.mu.Lock()
		s.busy = false
		if err != nil {
			s.err = err.Error()
		}
		s.mu.Unlock()
	}()
	return true
}

// serviceModeOn installs and starts the service from the desktop app (after
// UAC). It returns an error only while the service is not running; after
// that the caller must quit the desktop app, which would otherwise host the
// same ID next to the service. release frees the app's control window port
// so the service's window gets the same address.
func serviceModeOn(owner uintptr, release func()) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	dir, err := configDir()
	if err != nil {
		return err
	}
	started := time.Now()
	if err := runElevated(owner, self, "-service", "install", "-import-from", dir); err != nil {
		if serviceRunning() {
			return nil // e.g. a warning exit after the service started
		}
		return err
	}
	if !waitFor(30*time.Second, serviceRunning) {
		return errors.New("the MyDesk service was installed but did not start")
	}
	// The password and trusted devices were not carried over (the service
	// keeps its own, set by an administrator). Remove them here too, so that
	// turning service mode off later does not bring back a password or a
	// device an administrator has since replaced or removed.
	if _, err := updateConfigFile(dir, func(c *Config) (bool, error) {
		if !c.hasPassword() && len(c.Trusted) == 0 {
			return false, nil
		}
		c.PassHash, c.Salt, c.Iter, c.Trusted = nil, nil, 0, nil
		return true, nil
	}); err != nil {
		messageBox("MyDesk", "Service mode is on, but the desktop app's password and trusted devices could not be removed: "+err.Error())
	}
	release()
	// The helper publishes a fresh control window address; an older file
	// may point to a previous run.
	p, perr := uiURLPath()
	fresh := perr == nil && waitFor(30*time.Second, func() bool {
		st, err := os.Stat(p)
		return err == nil && st.ModTime().After(started)
	})
	if !fresh {
		messageBox("MyDesk", "Service mode is on. Its window is not ready yet: open MyDesk from the Start menu in a moment.")
		return nil
	}
	if err := openServiceUI(); err != nil {
		messageBox("MyDesk", "Service mode is on, but its window did not open: "+err.Error())
	}
	return nil
}

// serviceModeOff (`mydesk.exe -service-switch off`) runs as the signed-in
// user, started by the service's control window. After UAC it removes the
// service and starts the desktop app, which hosts this PC again. It has no
// console, so it reports errors in a message box.
func serviceModeOff() error {
	err := func() error {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if err := runElevated(0, exe, "-service", "uninstall"); err != nil {
			return err
		}
		if !waitFor(30*time.Second, func() bool { return !serviceRunning() }) {
			return errors.New("the MyDesk service is still running")
		}
		return exec.Command(exe).Start() // the desktop app (plain mydesk.exe)
	}()
	if err != nil {
		messageBox("MyDesk", "Service mode could not be turned off.\n\n"+err.Error())
	}
	return err
}

func uiURLPath() (string, error) {
	base, err := os.UserCacheDir() // %LOCALAPPDATA%
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "MyDesk", uiURLFile), nil
}

func waitFor(d time.Duration, ok func() bool) bool {
	deadline := time.Now().Add(d)
	for {
		if ok() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
}

var pMessageBoxW = windows.NewLazySystemDLL("user32.dll").NewProc("MessageBoxW")

func messageBox(title, text string) {
	t, _ := syscall.UTF16PtrFromString(title)
	m, _ := syscall.UTF16PtrFromString(text)
	pMessageBoxW.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), 0x40|0x10000) // MB_ICONINFORMATION|MB_SETFOREGROUND
}

// runNotify (`mydesk.exe -notify "title\ntext"`) shows one notification
// from a temporary tray icon. The service helper runs as SYSTEM and starts
// this as the signed-in user. Clicking it opens the control window.
func runNotify(msg string) error {
	title, text, _ := strings.Cut(msg, "\n")
	closed := make(chan bool, 1)
	signal := func(clicked bool) {
		select {
		case closed <- clicked:
		default:
		}
	}
	t := startTray(trayConfig{
		Tooltip:       "MyDesk",
		Open:          func() { signal(true) },
		BalloonClosed: signal,
	})
	if t == nil {
		return errors.New("could not create the notification icon")
	}
	t.Notify(title, text)
	clicked := false
	select {
	case clicked = <-closed:
	case <-time.After(30 * time.Second):
	}
	t.Close()
	if clicked {
		return openServiceUI()
	}
	return nil
}
