//go:build windows

package main

import (
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Thin Win32 bindings via syscall (no CGO). Only what MyDesk needs.

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	pGetDC                         = user32.NewProc("GetDC")
	pReleaseDC                     = user32.NewProc("ReleaseDC")
	pEnumDisplayMonitors           = user32.NewProc("EnumDisplayMonitors")
	pGetMonitorInfoW               = user32.NewProc("GetMonitorInfoW")
	pGetObjectW                    = gdi32.NewProc("GetObjectW")
	pGetCursorInfo                 = user32.NewProc("GetCursorInfo")
	pGetIconInfo                   = user32.NewProc("GetIconInfo")
	pDrawIconEx                    = user32.NewProc("DrawIconEx")
	pSetCursorPos                  = user32.NewProc("SetCursorPos")
	pGetCursorPos                  = user32.NewProc("GetCursorPos")
	pSendInput                     = user32.NewProc("SendInput")
	pGetSystemMetrics              = user32.NewProc("GetSystemMetrics")
	pSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	pSetProcessDPIAware            = user32.NewProc("SetProcessDPIAware")
	pOpenClipboard                 = user32.NewProc("OpenClipboard")
	pGetClipboardSequenceNumber    = user32.NewProc("GetClipboardSequenceNumber")
	pCloseClipboard                = user32.NewProc("CloseClipboard")
	pEmptyClipboard                = user32.NewProc("EmptyClipboard")
	pGetClipboardData              = user32.NewProc("GetClipboardData")
	pSetClipboardData              = user32.NewProc("SetClipboardData")
	pIsClipboardFormatAvailable    = user32.NewProc("IsClipboardFormatAvailable")
	pLockWorkStation               = user32.NewProc("LockWorkStation")
	pMapVirtualKeyW                = user32.NewProc("MapVirtualKeyW")
	pVkKeyScanW                    = user32.NewProc("VkKeyScanW")
	pOpenInputDesktop              = user32.NewProc("OpenInputDesktop")
	pCloseDesktop                  = user32.NewProc("CloseDesktop")
	pGetUserObjectInformationW     = user32.NewProc("GetUserObjectInformationW")
	pCreateCompatibleDC            = gdi32.NewProc("CreateCompatibleDC")
	pCreateDIBSection              = gdi32.NewProc("CreateDIBSection")
	pSelectObject                  = gdi32.NewProc("SelectObject")
	pDeleteObject                  = gdi32.NewProc("DeleteObject")
	pDeleteDC                      = gdi32.NewProc("DeleteDC")
	pBitBlt                        = gdi32.NewProc("BitBlt")
	pStretchBlt                    = gdi32.NewProc("StretchBlt")
	pSetStretchBltMode             = gdi32.NewProc("SetStretchBltMode")
	pSetBrushOrgEx                 = gdi32.NewProc("SetBrushOrgEx")
	pGdiFlush                      = gdi32.NewProc("GdiFlush")
	pGlobalAlloc                   = kernel32.NewProc("GlobalAlloc")
	pGlobalFree                    = kernel32.NewProc("GlobalFree")
	pGlobalLock                    = kernel32.NewProc("GlobalLock")
	pGlobalUnlock                  = kernel32.NewProc("GlobalUnlock")
	pGlobalSize                    = kernel32.NewProc("GlobalSize")
	pGetLogicalDrives              = kernel32.NewProc("GetLogicalDrives")
)

const (
	srcCopy        = 0x00CC0020
	halftone       = 4
	biRGB          = 0
	dibRGBColors   = 0
	cursorShowing  = 0x00000001
	diNormal       = 0x0003
	monitorPrimary = 0x00000001

	inputMouse    = 0
	inputKeyboard = 1

	mouseMove        = 0x0001
	mouseVirtualDesk = 0x4000
	mouseAbsolute    = 0x8000
	mouseLeftDown    = 0x0002
	mouseLeftUp      = 0x0004
	mouseRightDown   = 0x0008
	mouseRightUp     = 0x0010
	mouseMiddleDown  = 0x0020
	mouseMiddleUp    = 0x0040
	mouseWheel       = 0x0800
	mouseHWheel      = 0x1000

	keyExtended = 0x0001
	keyUp       = 0x0002
	keyUnicode  = 0x0004

	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79

	cfUnicodeText = 13
	gmemMoveable  = 0x0002

	desktopReadObjects = 0x0001
	uoiName            = 2
)

type rectW struct{ Left, Top, Right, Bottom int32 }
type pointW struct{ X, Y int32 }

type monitorInfo struct {
	Size    uint32
	Monitor rectW
	Work    rectW
	Flags   uint32
}

type cursorInfo struct {
	Size    uint32
	Flags   uint32
	Cursor  uintptr
	ScreenP pointW
}

type iconInfo struct {
	IsIcon   int32
	HotspotX uint32
	HotspotY uint32
	Mask     uintptr
	Color    uintptr
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type mouseInputW struct {
	Dx, Dy    int32
	MouseData uint32
	Flags     uint32
	Time      uint32
	ExtraInfo uintptr
}

type keybdInputW struct {
	Vk, Scan  uint16
	Flags     uint32
	Time      uint32
	ExtraInfo uintptr
}

// INPUT is a tagged union; both variants are padded to the same size.
type mouseINPUT struct {
	Type uint32
	Mi   mouseInputW
}

type keybdINPUT struct {
	Type uint32
	Ki   keybdInputW
	_    [8]byte
}

var pMessageBoxTimeoutW = user32.NewProc("MessageBoxTimeoutW")

const (
	askYes = 6 // IDYES
	askNo  = 7 // IDNO
)

// messageBoxAsk shows a topmost Yes/No/Cancel box that closes itself after
// timeout. Returns IDYES, IDNO, IDCANCEL or 32000 (timed out).
func messageBoxAsk(title, text string, timeout time.Duration) int {
	promptDesks.Add(1) // a remote viewer must not answer it: input and capture pause
	defer promptDesks.Add(-1)
	t, _ := syscall.UTF16PtrFromString(text)
	c, _ := syscall.UTF16PtrFromString(title)
	// YESNOCANCEL|ICONQUESTION|DEFBUTTON3|TOPMOST|SETFOREGROUND|SYSTEMMODAL - a stray Enter must reject
	const flags = 0x3 | 0x20 | 0x200 | 0x40000 | 0x10000 | 0x1000
	r, _, _ := pMessageBoxTimeoutW.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)),
		flags, 0, uintptr(timeout.Milliseconds()))
	return int(r)
}

func init() {
	if unsafe.Sizeof(mouseINPUT{}) != unsafe.Sizeof(keybdINPUT{}) {
		panic("INPUT union size mismatch")
	}
}

// raisePriority puts the picture ahead of busy browsers, on the processor and
// (where Windows allows it) on the graphics chip: each frame needs little, but
// at once.
var raisePriority = sync.OnceFunc(func() {
	const gpuHigh = 4 // D3DKMT_SCHEDULINGPRIORITYCLASS_HIGH
	p := windows.CurrentProcess()
	_ = windows.SetPriorityClass(p, windows.ABOVE_NORMAL_PRIORITY_CLASS)
	if f := gdi32.NewProc("D3DKMTSetProcessSchedulingPriorityClass"); f.Find() == nil {
		f.Call(uintptr(p), gpuHigh)
	}
})

// setDPIAware makes GDI report physical pixels so captures and cursor
// positions line up on scaled (125%/150%) displays.
func setDPIAware() {
	if pSetProcessDpiAwarenessContext.Find() == nil {
		// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = -4
		r, _, _ := pSetProcessDpiAwarenessContext.Call(^uintptr(3))
		if r != 0 {
			return
		}
	}
	if pSetProcessDPIAware.Find() == nil {
		pSetProcessDPIAware.Call()
	}
}

// uptr converts an address returned by a Win32 call (owned by the OS, not the
// Go heap) to a pointer without tripping vet's unsafeptr check.
func uptr(u uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&u)) }
