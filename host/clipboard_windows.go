//go:build windows

package main

import (
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const maxClipboardChars = 1 << 20

// clipReadSeq is clipSeq at the end of the last read. By Microsoft's words
// reading can raise it, when a program fills in what it copied only then
// (Windows 10 22H2 doesn't, TestClipboardFiles).
var clipReadSeq atomic.Uint32

// closeReadClipboard: nobody else can change the clipboard before it closes.
func closeReadClipboard() {
	clipReadSeq.Store(clipSeq())
	pCloseClipboard.Call()
}

func openClipboard() error {
	for i := 0; i < 50; i++ {
		if r, _, _ := pOpenClipboard.Call(0); r != 0 {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return errors.New("clipboard is busy")
}

func getClipboardText() (string, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := openClipboard(); err != nil {
		return "", err
	}
	defer closeReadClipboard()
	if r, _, _ := pIsClipboardFormatAvailable.Call(cfUnicodeText); r == 0 {
		return "", nil
	}
	h, _, _ := pGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return "", errors.New("GetClipboardData failed")
	}
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		return "", errors.New("GlobalLock failed")
	}
	defer pGlobalUnlock.Call(h)
	size, _, _ := pGlobalSize.Call(h)
	n := int(size / 2)
	if n > maxClipboardChars {
		n = maxClipboardChars
	}
	return syscall.UTF16ToString(unsafe.Slice((*uint16)(uptr(p)), n)), nil
}

func setClipboardText(s string) error {
	s = strings.ReplaceAll(s, "\x00", "")
	if len(s) > maxClipboardChars {
		return errors.New("text too large")
	}
	u, err := syscall.UTF16FromString(s)
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	h, _, _ := pGlobalAlloc.Call(gmemMoveable, uintptr(len(u)*2))
	if h == 0 {
		return errors.New("GlobalAlloc failed")
	}
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		pGlobalFree.Call(h)
		return errors.New("GlobalLock failed")
	}
	copy(unsafe.Slice((*uint16)(uptr(p)), len(u)), u)
	pGlobalUnlock.Call(h)

	if err := openClipboard(); err != nil {
		pGlobalFree.Call(h)
		return err
	}
	defer pCloseClipboard.Call()
	pEmptyClipboard.Call()
	if r, _, _ := pSetClipboardData.Call(cfUnicodeText, h); r == 0 {
		pGlobalFree.Call(h) // ownership not transferred on failure
		return errors.New("SetClipboardData failed")
	}
	markRemote()
	return nil
}

// listDrives returns roots like `C:\` for every present drive letter.
func listDrives() []string {
	mask, _, _ := pGetLogicalDrives.Call()
	var out []string
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) != 0 {
			out = append(out, string(rune('A'+i))+`:\`)
		}
	}
	return out
}
