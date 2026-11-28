//go:build windows

package main

// Named pipe between the service and the desktop helper. Both ends use
// overlapped handles wrapped in *os.File, so reads and writes run
// concurrently through the Go runtime poller and Close cancels pending I/O.
//
// Trust: the pipe name is random per helper start, the DACL admits only
// SYSTEM, FILE_FLAG_FIRST_PIPE_INSTANCE stops anyone from owning the name
// first, and each side checks the other's process ID.

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const helperPipeSDDL = "D:P(A;;GA;;;SY)" // SYSTEM only

func randomPipeName() string {
	b := make([]byte, 16)
	rand.Read(b)
	return `\\.\pipe\mydesk-` + hex.EncodeToString(b)
}

func createPipe(name, sddl string) (windows.Handle, error) {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return windows.InvalidHandle, err
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateNamedPipe(p,
		windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		1, 1<<20, 1<<20, 0, sa)
}

// acceptPipe waits for the client process wantPID to connect. proc (optional)
// is that process; if it exits first the wait ends early. h is closed on
// failure and owned by the returned file on success.
func acceptPipe(h windows.Handle, name string, wantPID uint32, proc windows.Handle, timeout time.Duration) (*os.File, error) {
	fail := func(err error) (*os.File, error) {
		windows.CloseHandle(h)
		return nil, err
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return fail(err)
	}
	defer windows.CloseHandle(ev)
	ov := &windows.Overlapped{HEvent: ev}
	err = windows.ConnectNamedPipe(h, ov)
	switch {
	case err == nil, errors.Is(err, windows.ERROR_PIPE_CONNECTED):
	case errors.Is(err, windows.ERROR_IO_PENDING):
		waits := []windows.Handle{ev}
		if proc != 0 {
			waits = append(waits, proc)
		}
		r, werr := windows.WaitForMultipleObjects(waits, false, uint32(timeout.Milliseconds()))
		if werr != nil || r != windows.WAIT_OBJECT_0 {
			windows.CancelIoEx(h, ov)
			var n uint32
			windows.GetOverlappedResult(h, ov, &n, true) // ov must outlive the I/O
			runtime.KeepAlive(ov)
			if werr == nil && r == windows.WAIT_OBJECT_0+1 {
				return fail(errors.New("helper exited before connecting"))
			}
			return fail(errors.New("timed out waiting for the helper"))
		}
		var n uint32
		if err := windows.GetOverlappedResult(h, ov, &n, false); err != nil {
			return fail(err)
		}
	default:
		return fail(err)
	}
	runtime.KeepAlive(ov)
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(h, &pid); err != nil {
		return fail(err)
	}
	if pid != wantPID {
		return fail(fmt.Errorf("unexpected pipe client (pid %d, want %d)", pid, wantPID))
	}
	return os.NewFile(uintptr(h), name), nil
}

// dialPipe connects to the service's pipe and checks the server process.
func dialPipe(name string, wantServerPID uint32) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	var h windows.Handle
	for i := 0; ; i++ {
		h, err = windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if err == nil {
			break
		}
		if i >= 20 || !(errors.Is(err, windows.ERROR_PIPE_BUSY) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND)) {
			return nil, err
		}
		time.Sleep(100 * time.Millisecond)
	}
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(h, &pid); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	if pid != wantServerPID {
		windows.CloseHandle(h)
		return nil, fmt.Errorf("unexpected pipe server (pid %d, want %d)", pid, wantServerPID)
	}
	return os.NewFile(uintptr(h), name), nil
}

// enablePrivileges turns on privileges the token already holds (SYSTEM has
// them, but some are disabled by default).
func enablePrivileges(names ...string) error {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return err
	}
	defer tok.Close()
	var errs []error
	for _, n := range names {
		var luid windows.LUID
		np, _ := windows.UTF16PtrFromString(n)
		if err := windows.LookupPrivilegeValue(nil, np, &luid); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n, err))
			continue
		}
		tp := windows.Tokenprivileges{PrivilegeCount: 1}
		tp.Privileges[0] = windows.LUIDAndAttributes{Luid: luid, Attributes: windows.SE_PRIVILEGE_ENABLED}
		if err := windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n, err))
		}
	}
	return errors.Join(errs...)
}
