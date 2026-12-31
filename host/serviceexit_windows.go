package main

// "Exit MyDesk" in service mode. The service runs as SYSTEM and Windows
// starts it again after a crash or a restart, so closing the window or ending
// the task never makes this PC unreachable. This does: the service changes its
// start type from automatic to manual and stops. "Manual and not running" is
// the only record of it. Opening MyDesk, or signing in with Start with Windows
// on, starts the service, which goes back to automatic.
//
// Rights: Windows lets a signed-in user send a service its own control codes
// (svcExit); installService adds the right to start this one.

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// 128-255 are a service's own codes
const (
	svcExit   = svc.Cmd(200)
	svcManual = svc.Cmd(201) // Start with Windows was switched off: go on, but don't start at the next boot
	svcAuto   = svc.Cmd(202) // it is on again
)

// serviceStartWanted says which code brings the service's start type in line
// with the user's Start with Windows switch; 0: nothing to do.
// shortcut: several Windows accounts share one service, the one that used
// MyDesk last decides; a switch per PC would need an administrator.
func serviceStartWanted(on, known bool, start uint32) svc.Cmd {
	switch {
	case !known:
	case on && start == windows.SERVICE_DEMAND_START:
		return svcAuto
	case !on && start == windows.SERVICE_AUTO_START:
		return svcManual
	}
	return 0
}

// syncServiceStart applies the switch to the running service, which can't read
// a user's settings before that user signs in.
func syncServiceStart() {
	if serviceState() != windows.SERVICE_RUNNING {
		return
	}
	_ = withService(windows.SERVICE_QUERY_CONFIG|windows.SERVICE_USER_DEFINED_CONTROL, func(h windows.Handle) error {
		start, err := serviceStartType(h)
		if err != nil {
			return err
		}
		on, known := autostartState()
		if !on && !autostartOff() { // the entry is gone, but nobody switched it off: this PC must stay reachable
			return nil
		}
		if c := serviceStartWanted(on, known, start); c != 0 {
			var st windows.SERVICE_STATUS
			return windows.ControlService(h, uint32(c), &st)
		}
		return nil
	})
}

// withService opens the service with just the rights f needs.
func withService(access uint32, f func(h windows.Handle) error) error {
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return err
	}
	defer windows.CloseServiceHandle(m)
	n, _ := windows.UTF16PtrFromString(svcName)
	h, err := windows.OpenService(m, n, access)
	if err != nil {
		return err
	}
	defer windows.CloseServiceHandle(h)
	return f(h)
}

func serviceState() (state uint32) {
	_ = withService(windows.SERVICE_QUERY_STATUS, func(h windows.Handle) error {
		var st windows.SERVICE_STATUS
		if err := windows.QueryServiceStatus(h, &st); err != nil {
			return err
		}
		state = st.CurrentState
		return nil
	})
	return state // 0: not installed
}

// serviceRunning reports whether the MyDesk service is running (any user may
// ask).
func serviceRunning() bool {
	st := serviceState()
	return st == windows.SERVICE_RUNNING || st == windows.SERVICE_START_PENDING
}

func serviceStartType(h windows.Handle) (uint32, error) {
	buf := make([]uint64, 1024) // 8 KB, the most Windows returns; aligned for the struct
	c := (*windows.QUERY_SERVICE_CONFIG)(unsafe.Pointer(&buf[0]))
	var n uint32
	err := windows.QueryServiceConfig(h, c, uint32(len(buf)*8), &n)
	return c.StartType, err
}

// serviceOff reports whether someone chose "Exit MyDesk" and nobody has
// opened MyDesk since.
func serviceOff() bool {
	off := false
	_ = withService(windows.SERVICE_QUERY_CONFIG, func(h windows.Handle) error {
		t, err := serviceStartType(h)
		off = err == nil && t == windows.SERVICE_DEMAND_START
		return err
	})
	return off && !serviceRunning()
}

// setServiceStart changes the start type from one to another; any other
// (disabled by an administrator) stays.
func setServiceStart(from, to uint32) error {
	return withService(windows.SERVICE_QUERY_CONFIG|windows.SERVICE_CHANGE_CONFIG, func(h windows.Handle) error {
		if t, err := serviceStartType(h); err != nil || t != from {
			return err
		}
		return windows.ChangeServiceConfig(h, windows.SERVICE_NO_CHANGE, to, windows.SERVICE_NO_CHANGE, nil, nil, nil, nil, nil, nil, nil)
	})
}

// allowUsersToStart lets whoever is signed in start the service.
func allowUsersToStart(h windows.Handle) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_SERVICE, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	old, _, err := sd.DACL()
	if err != nil {
		return err
	}
	sid, err := windows.CreateWellKnownSid(windows.WinInteractiveSid)
	if err != nil {
		return err
	}
	var pin runtime.Pinner // TrusteeValueFromSID hides the pointer from the garbage collector
	pin.Pin(sid)
	defer pin.Unpin()
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.SERVICE_START, AccessMode: windows.GRANT_ACCESS,
		Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeValue: windows.TrusteeValueFromSID(sid)},
	}}, old)
	if err != nil {
		return err
	}
	return windows.SetSecurityInfo(h, windows.SE_SERVICE, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}

// turnServiceOff makes the service stop itself for good.
func turnServiceOff() error {
	err := withService(windows.SERVICE_USER_DEFINED_CONTROL, func(h windows.Handle) error {
		var st windows.SERVICE_STATUS
		return windows.ControlService(h, uint32(svcExit), &st)
	})
	if err != nil {
		return fmt.Errorf("MyDesk could not be stopped: %w", err)
	}
	if !waitFor(15*time.Second, serviceOff) {
		return errors.New("MyDesk could not be stopped: its service is still running.")
	}
	return nil
}

// watchEndTask keeps an eye on a process. Call the result once, when it seems
// gone: true if a person ended it, in the Task Manager or on the taskbar.
func watchEndTask(pid uint32) func() bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return func() bool { return false }
	}
	return func() bool {
		defer windows.CloseHandle(h)
		var code uint32
		if r, _ := windows.WaitForSingleObject(h, 3000); r != windows.WAIT_OBJECT_0 || windows.GetExitCodeProcess(h, &code) != nil {
			return false
		}
		return endTaskCode(code)
	}
}

// endTaskCode tells End task (0 from Windows' EndTask, 1 from the Task Manager)
// from a failure, which must not count: this PC would stay unreachable.
func endTaskCode(code uint32) bool {
	const signOut = 0x40010004 // DBG_TERMINATE_PROCESS
	switch code {
	case 2, exitFailed, signOut: // 2: Go's panic
		return false
	}
	return code < 0xC0000000 // Windows' own codes for crashes, and Wails' -1
}

// turnServiceOn starts the service again. Without the right to (it was
// installed by an older version, or hardened) an administrator is asked, if ask.
func turnServiceOn(ask bool) error {
	start := func() error {
		var err error
		waitFor(15*time.Second, func() bool { // it may still be stopping
			err = withService(windows.SERVICE_START, func(h windows.Handle) error { return windows.StartService(h, 0, nil) })
			if errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) && serviceRunning() {
				err = nil
			}
			return !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) && !errors.Is(err, windows.ERROR_SERVICE_CANNOT_ACCEPT_CTRL)
		})
		return err
	}
	err := start()
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) && ask && !isElevated() {
		dir, derr := installDir()
		if derr != nil {
			return derr
		}
		err = runElevated(0, filepath.Join(dir, "mydesk.exe"), "-service", "start")
	}
	if err != nil {
		return err
	}
	if !waitFor(30*time.Second, serviceRunning) {
		return errors.New("the MyDesk service did not start")
	}
	return nil
}
