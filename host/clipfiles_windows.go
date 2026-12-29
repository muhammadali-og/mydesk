//go:build windows

package main

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	cfDIB   = 8
	cfHDrop = 15
)

var (
	pRegisterClipboardFormat = user32.NewProc("RegisterClipboardFormatW")
	pDragQueryFile           = windows.NewLazySystemDLL("shell32.dll").NewProc("DragQueryFileW")
	cfPNG                    = func() uintptr { return clipFormat("PNG") }
	cfRemote                 = func() uintptr { return clipFormat("MyDesk remote copy") }
	cfConcealed              = func() uintptr { return clipFormat("ExcludeClipboardContentFromMonitorProcessing") }
	cfVirtualFiles           = func() uintptr { return clipFormat("FileGroupDescriptorW") }
)

func clipFormat(name string) uintptr {
	n, _ := windows.UTF16PtrFromString(name)
	r, _, _ := pRegisterClipboardFormat.Call(uintptr(unsafe.Pointer(n)))
	return r
}

// userTempDir is the temp folder of the user whose files the calling thread
// works with: in service mode the process is SYSTEM, the thread is not.
func userTempDir() string {
	if t, ok := threadUser(); ok {
		defer t.Close()
		if d, err := t.KnownFolderPath(windows.FOLDERID_LocalAppData, 0); err == nil {
			return filepath.Join(d, "Temp")
		}
	}
	return os.TempDir()
}

// userDownloadsDir is that user's Downloads folder.
func userDownloadsDir() (string, error) {
	if t, ok := threadUser(); ok {
		defer t.Close()
		return t.KnownFolderPath(windows.FOLDERID_Downloads, 0)
	}
	return windows.KnownFolderPath(windows.FOLDERID_Downloads, 0)
}

func threadUser() (t windows.Token, ok bool) {
	return t, windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY|windows.TOKEN_IMPERSONATE, true, &t) == nil
}

// clipSeq changes with every change of the clipboard.
func clipSeq() uint32 {
	n, _, _ := pGetClipboardSequenceNumber.Call()
	return uint32(n)
}

// clipConcealed: a password manager marked the content as not for programs
// that watch the clipboard.
func clipConcealed() bool { return clipHas(cfConcealed()) }

func clipHasFiles() bool { return clipHas(cfHDrop) }

// clipVirtualFiles: files that exist only inside a program (a ZIP, an e-mail, a phone).
func clipVirtualFiles() bool { return clipHas(cfVirtualFiles()) }

func clipHas(format uintptr) bool {
	r, _, _ := pIsClipboardFormatAvailable.Call(format)
	return r != 0
}

// clipRemote: MyDesk put the content there, for a viewer or from the PC this
// one is viewing. Announcing it would send it back and forth between two PCs
// that view each other.
func clipRemote() bool { return clipHas(cfRemote()) }

// markRemote is called with the clipboard open, after setting its content.
func markRemote() {
	if h, _, _ := pGlobalAlloc.Call(gmemMoveable, 1); h != 0 {
		if r, _, _ := pSetClipboardData.Call(cfRemote(), h); r == 0 {
			pGlobalFree.Call(h)
		}
	}
}

// setClipboardFiles puts files on the clipboard as if copied in Explorer,
// and pic, if given, as a picture too.
func setClipboardFiles(paths []string, pic []byte) error {
	drop := make([]byte, 20) // DROPFILES
	drop[0], drop[16] = 20, 1
	for _, p := range paths {
		u, err := windows.UTF16FromString(p) // with the terminating zero
		if err != nil {
			return err
		}
		for _, c := range u {
			drop = binary.LittleEndian.AppendUint16(drop, c)
		}
	}
	data := []struct {
		format uintptr
		b      []byte
	}{{cfHDrop, append(drop, 0, 0)}}
	if dib, err := pngToDIB(pic); err == nil {
		data = append(data, struct {
			format uintptr
			b      []byte
		}{cfDIB, dib}, struct {
			format uintptr
			b      []byte
		}{cfPNG(), pic})
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := openClipboard(); err != nil {
		return err
	}
	defer pCloseClipboard.Call()
	pEmptyClipboard.Call()
	for _, d := range data {
		h, _, _ := pGlobalAlloc.Call(gmemMoveable, uintptr(len(d.b)))
		if h == 0 {
			return errors.New("out of memory")
		}
		p, _, _ := pGlobalLock.Call(h)
		if p == 0 {
			pGlobalFree.Call(h)
			return errors.New("GlobalLock failed")
		}
		copy(unsafe.Slice((*byte)(uptr(p)), len(d.b)), d.b)
		pGlobalUnlock.Call(h)
		if r, _, _ := pSetClipboardData.Call(d.format, h); r == 0 {
			pGlobalFree.Call(h) // ownership not transferred on failure
			return errors.New("SetClipboardData failed")
		}
	}
	markRemote()
	return nil
}

// getClipboardFiles returns the copied files, or the copied picture as PNG.
func getClipboardFiles() (paths []string, pic []byte, err error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := openClipboard(); err != nil {
		return nil, nil, err
	}
	if h, _, _ := pGetClipboardData.Call(cfHDrop); h != 0 {
		n, _, _ := pDragQueryFile.Call(h, 0xffffffff, 0, 0)
		for i := range min(n, clipMaxFiles+1) {
			l, _, _ := pDragQueryFile.Call(h, i, 0, 0)
			buf := make([]uint16, l+1)
			pDragQueryFile.Call(h, i, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
			paths = append(paths, windows.UTF16ToString(buf))
		}
	}
	var dib []byte
	if len(paths) == 0 {
		if pic = clipboardBytes(cfPNG(), clipMaxImage); pic == nil {
			dib = clipboardBytes(cfDIB, dibHeader+1<<10+clipMaxPixels*4)
		}
	}
	closeReadClipboard() // before the slow conversion
	if dib != nil {
		pic, _ = dibToPNG(dib)
	}
	return paths, pic, nil
}

// clipboardBytes copies one format off the open clipboard; nil if absent or
// larger than limit.
func clipboardBytes(format uintptr, limit int) []byte {
	h, _, _ := pGetClipboardData.Call(format)
	if h == 0 {
		return nil
	}
	size, _, _ := pGlobalSize.Call(h)
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		return nil
	}
	defer pGlobalUnlock.Call(h)
	if size == 0 || int(size) > limit {
		return nil
	}
	return append([]byte(nil), unsafe.Slice((*byte)(uptr(p)), int(size))...)
}
