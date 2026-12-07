//go:build windows

package main

// Cross-process lock around every load -> modify -> save of a config file:
// the service, the desktop helper's reads, `mydesk -machine ...` and the
// user-mode app all go through config.lock in the config folder, so a revoke
// written by one can't be lost to another's concurrent write.

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

const (
	configLockName    = "config.lock"
	configLockTimeout = 10 * time.Second
)

var errConfigLocked = errors.New("the MyDesk settings are locked by another MyDesk process; try again")

// lockConfigDir takes the exclusive config lock of dir and returns its
// release. The lock file is opened without following links (a reparse
// point there is refused) and created inside dir, which inherits dir's ACL
// (SYSTEM + Administrators for the machine config).
func lockConfigDir(dir string) (unlock func(), err error) {
	path, err := windows.UTF16PtrFromString(filepath.Join(dir, configLockName))
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "lock", Path: filepath.Join(dir, configLockName), Err: err}
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		windows.CloseHandle(h)
		return nil, errors.New("config.lock is not a plain file")
	}
	ol := new(windows.Overlapped)
	deadline := time.Now().Add(configLockTimeout)
	for {
		err = windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
		if err == nil {
			break
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) || time.Now().After(deadline) {
			windows.CloseHandle(h)
			if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
				return nil, errConfigLocked
			}
			return nil, err
		}
		time.Sleep(15 * time.Millisecond)
	}
	return func() {
		windows.UnlockFileEx(h, 0, 1, 0, ol)
		windows.CloseHandle(h)
	}, nil
}
