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
	"golang.org/x/sys/windows/registry"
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
// so the service's window gets the same address. With a keepID it only happens
// if the service will have that ID.
func serviceModeOn(owner uintptr, keepID string, release func()) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	dir, err := configDir()
	if err != nil {
		return err
	}
	args := []string{"-service", "install", "-import-from", dir}
	if keepID != "" {
		args = append(args, "-keep-id", keepID)
	}
	if err := runElevated(owner, self, args...); err != nil {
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
		messageBox("MyDesk", "MyDesk runs as Administrator now, but the desktop app's password and trusted devices could not be removed: "+err.Error())
	}
	release()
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
		waitFor(15*time.Second, func() bool { return !appInstanceRunning() }) // the service's window closes itself
		if own := userExe(); own != "" {
			return exec.Command(own).Start()
		}
		return startApp() // now as the desktop app, which hosts this PC
	}()
	if err != nil {
		messageBox("MyDesk", "MyDesk could not go back to Normal.\n\n"+err.Error())
	}
	return err
}

// userExe is the program a setup without administrator rights installed for
// this user; this one is the service's copy then. "": there is none.
func userExe() string {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Uninstall\{5B7C1E52-9A63-4F0D-8C2A-7D3E4A1B6F90}_is1`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	dir, _, err := k.GetStringValue("InstallLocation")
	if exe := filepath.Join(dir, "mydesk.exe"); err == nil && filepath.IsAbs(exe) && fileExists(exe) {
		return exe
	}
	return ""
}

// startApp starts the desktop app, or shows its window if it runs already.
func startApp() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return exec.Command(exe).Start()
}

// signingOut reports whether Windows is ending this desktop session.
func signingOut() bool {
	r, _, _ := pGetSystemMetrics.Call(0x2000) // SM_SHUTTINGDOWN
	return r != 0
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
