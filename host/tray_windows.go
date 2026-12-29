package main

// System tray icon with plain Win32 (Shell_NotifyIconW), no library. It runs
// on its own locked OS thread with its own message loop, independent of the
// window toolkit's loop.

import (
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32TR  = windows.NewLazySystemDLL("user32.dll")
	shell32TR = windows.NewLazySystemDLL("shell32.dll")

	pTrRegisterClassEx   = user32TR.NewProc("RegisterClassExW")
	pTrCreateWindowEx    = user32TR.NewProc("CreateWindowExW")
	pTrDefWindowProc     = user32TR.NewProc("DefWindowProcW")
	pTrGetMessage        = user32TR.NewProc("GetMessageW")
	pTrTranslateMessage  = user32TR.NewProc("TranslateMessage")
	pTrDispatchMessage   = user32TR.NewProc("DispatchMessageW")
	pTrPostMessage       = user32TR.NewProc("PostMessageW")
	pTrPostQuitMessage   = user32TR.NewProc("PostQuitMessage")
	pTrDestroyWindow     = user32TR.NewProc("DestroyWindow")
	pTrCreatePopupMenu   = user32TR.NewProc("CreatePopupMenu")
	pTrAppendMenu        = user32TR.NewProc("AppendMenuW")
	pTrTrackPopupMenu    = user32TR.NewProc("TrackPopupMenu")
	pTrDestroyMenu       = user32TR.NewProc("DestroyMenu")
	pTrGetCursorPos      = user32TR.NewProc("GetCursorPos")
	pTrSetForegroundWin  = user32TR.NewProc("SetForegroundWindow")
	pTrRegisterWindowMsg = user32TR.NewProc("RegisterWindowMessageW")
	pTrLoadIcon          = user32TR.NewProc("LoadIconW")
	pTrDestroyIcon       = user32TR.NewProc("DestroyIcon")
	pTrShellNotifyIcon   = shell32TR.NewProc("Shell_NotifyIconW")
	pTrExtractIconEx     = shell32TR.NewProc("ExtractIconExW")
	pTrSetTimer          = user32TR.NewProc("SetTimer")
	pTrKillTimer         = user32TR.NewProc("KillTimer")
	pTrGetModuleHandle   = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetModuleHandleW")
)

const (
	wmDestroy     = 0x0002
	wmSize        = 0x0005
	wmNull        = 0x0000
	wmLButtonUp   = 0x0202
	wmRButtonUp   = 0x0205
	wmContextMenu = 0x007B
	wmClose       = 0x0010
	wmTimer       = 0x0113
	wmTrayIcon    = 0x8000 + 1 // WM_APP+1, callback of the notify icon
	wmTrayBalloon = 0x8000 + 2
	wmTrayClose   = 0x8000 + 3
	wmTrayTip     = 0x8000 + 4

	// notify icon callbacks for the balloon (on Windows 10/11 a toast)
	ninBalloonHide, ninBalloonTimeout, ninBalloonUserClick = 0x403, 0x404, 0x405

	nimAdd, nimModify, nimDelete = 0, 1, 2
	nifMessage, nifIcon, nifTip  = 0x1, 0x2, 0x4
	nifInfo                      = 0x10
	niifInfo                     = 0x1

	mfString, mfSeparator, mfChecked = 0x0, 0x800, 0x8
	tpmRightButton, tpmReturnCmd     = 0x2, 0x100
	tpmBottomAlign                   = 0x20

	idiApplication = 32512

	wsExToolWindow, wsPopup = 0x80, 0x80000000
	trayRetryTimer          = 1

	trayOpen, trayCopyID, trayAutostart, trayExit = 1, 2, 3, 4
)

type notifyIconData struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UTimeout         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         windows.GUID
	HBalloonIcon     uintptr
}

type wndClassEx struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

type trayMsg struct {
	HWnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      struct{ X, Y int32 }
}

type trayConfig struct {
	Tooltip string
	ID      string // shown/copied, e.g. "1 234 567 890"
	Open    func()
	Exit    func() // ends MyDesk, the service too; nil: a notification-only icon without a menu
	// "Start with Windows" toggle; Get reports the current state
	AutostartGet func() bool
	AutostartSet func(on bool) error
	// BalloonClosed reports that the notification went away: clicked (Open
	// was called too), timed out or dismissed. Optional.
	BalloonClosed func(clicked bool)
}

type tray struct {
	cfg  trayConfig
	hwnd uintptr
	icon uintptr
	done chan struct{}

	mu       sync.Mutex
	balTitle string
	balText  string
}

var trayInst *tray // the window procedure callback is process-wide

// startTray creates the icon and returns once it exists (nil if it failed).
func startTray(cfg trayConfig) *tray {
	t := &tray{cfg: cfg, done: make(chan struct{})}
	ready := make(chan bool, 1)
	go t.loop(ready)
	if !<-ready {
		return nil
	}
	return t
}

// Notify shows a balloon/toast notification from the tray icon.
func (t *tray) Notify(title, text string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.balTitle, t.balText = title, text
	t.mu.Unlock()
	pTrPostMessage.Call(t.hwnd, wmTrayBalloon, 0, 0)
}

// SetInfo changes the tooltip and the ID shown/copied by the menu (either may be "" to keep it).
func (t *tray) SetInfo(tip, id string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if tip != "" {
		t.cfg.Tooltip = tip
	}
	if id != "" {
		t.cfg.ID = id
	}
	t.mu.Unlock()
	pTrPostMessage.Call(t.hwnd, wmTrayTip, 0, 0)
}

func (t *tray) setTip() {
	t.mu.Lock()
	tip := t.cfg.Tooltip
	t.mu.Unlock()
	d := t.data()
	d.UFlags = nifTip
	copy(d.SzTip[:127], utf16Trunc(tip, 127))
	pTrShellNotifyIcon.Call(nimModify, uintptr(unsafe.Pointer(&d)))
}

// Close removes the icon and ends the tray thread.
func (t *tray) Close() {
	if t == nil {
		return
	}
	pTrPostMessage.Call(t.hwnd, wmTrayClose, 0, 0)
	<-t.done
}

func (t *tray) loop(ready chan<- bool) {
	runtime.LockOSThread() // the window and its message loop live on this thread
	defer close(t.done)
	trayInst = t

	hInst, _, _ := pTrGetModuleHandle.Call(0)
	className, _ := syscall.UTF16PtrFromString("MyDeskTrayWindow")
	wc := wndClassEx{
		Size: uint32(unsafe.Sizeof(wndClassEx{})), WndProc: syscall.NewCallback(trayWndProc),
		Instance: hInst, ClassName: className,
	}
	pTrRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc)))
	// a top-level window that is never shown: a message-only one doesn't hear that Explorer started again (TaskbarCreated)
	hwnd, _, _ := pTrCreateWindowEx.Call(wsExToolWindow, uintptr(unsafe.Pointer(className)), 0, wsPopup, 0, 0, 0, 0,
		0, 0, hInst, 0)
	if hwnd == 0 {
		ready <- false
		return
	}
	t.hwnd = hwnd
	t.icon = loadTrayIcon()
	if !t.add() { // right after signing in the taskbar may not be there yet
		pTrSetTimer.Call(hwnd, trayRetryTimer, 1000, 0)
	}
	ready <- true

	var m trayMsg
	for {
		r, _, _ := pTrGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		pTrTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pTrDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
	if t.icon != 0 {
		pTrDestroyIcon.Call(t.icon)
	}
}

func (t *tray) data() notifyIconData {
	d := notifyIconData{HWnd: t.hwnd, UID: 1}
	d.CbSize = uint32(unsafe.Sizeof(d))
	return d
}

func (t *tray) add() bool {
	d := t.data()
	d.UFlags = nifMessage | nifIcon | nifTip
	d.UCallbackMessage = wmTrayIcon
	d.HIcon = t.icon
	t.mu.Lock()
	copy(d.SzTip[:127], utf16Trunc(t.cfg.Tooltip, 127))
	t.mu.Unlock()
	r, _, _ := pTrShellNotifyIcon.Call(nimAdd, uintptr(unsafe.Pointer(&d)))
	return r != 0
}

func (t *tray) balloon() {
	t.mu.Lock()
	title, text := t.balTitle, t.balText
	t.mu.Unlock()
	d := t.data()
	d.UFlags = nifInfo
	d.DwInfoFlags = niifInfo
	copy(d.SzInfoTitle[:63], utf16Trunc(title, 63))
	copy(d.SzInfo[:255], utf16Trunc(text, 255))
	pTrShellNotifyIcon.Call(nimModify, uintptr(unsafe.Pointer(&d)))
}

// trayTooltip is the icon's hover text: the ID and how many devices are connected.
func trayTooltip(idText string, sessions int) string {
	s := "MyDesk"
	if idText != "" {
		s += " - " + idText
	}
	switch sessions {
	case 0:
	case 1:
		s += "\n1 device connected"
	default:
		s += "\n" + strconv.Itoa(sessions) + " devices connected"
	}
	return s
}

func utf16Trunc(s string, max int) []uint16 {
	u := windows.StringToUTF16(s)
	u = u[:len(u)-1] // drop the NUL
	if len(u) > max {
		u = u[:max]
	}
	return u
}

// loadTrayIcon takes the icon embedded in this exe (see winres/), or the
// generic application icon when running a build without resources.
func loadTrayIcon() uintptr {
	if exe, err := windows.UTF16PtrFromString(exePath()); err == nil {
		var small uintptr
		n, _, _ := pTrExtractIconEx.Call(uintptr(unsafe.Pointer(exe)), 0, 0, uintptr(unsafe.Pointer(&small)), 1)
		if n > 0 && small != 0 {
			return small
		}
	}
	h, _, _ := pTrLoadIcon.Call(0, idiApplication)
	return h
}

func exePath() string {
	buf := make([]uint16, 520)
	n, _ := windows.GetModuleFileName(0, &buf[0], uint32(len(buf)))
	return windows.UTF16ToString(buf[:n])
}

func (t *tray) showMenu() {
	menu, _, _ := pTrCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer pTrDestroyMenu.Call(menu)
	add := func(flags, id uintptr, text string) {
		p, _ := syscall.UTF16PtrFromString(text)
		pTrAppendMenu.Call(menu, flags, id, uintptr(unsafe.Pointer(p)))
	}
	t.mu.Lock()
	id := t.cfg.ID
	t.mu.Unlock()
	add(mfString, trayOpen, "Open MyDesk")
	if id != "" {
		add(mfString, trayCopyID, "Copy my ID ("+id+")")
	}
	asFlags := uintptr(mfString)
	if t.cfg.AutostartGet != nil && t.cfg.AutostartGet() {
		asFlags |= mfChecked
	}
	add(asFlags, trayAutostart, "Start with Windows")
	add(mfSeparator, 0, "")
	add(mfString, trayExit, "Exit MyDesk")

	var pt struct{ X, Y int32 }
	pTrGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pTrSetForegroundWin.Call(t.hwnd) // required so the menu closes on an outside click
	cmd, _, _ := pTrTrackPopupMenu.Call(menu, tpmRightButton|tpmReturnCmd|tpmBottomAlign,
		uintptr(pt.X), uintptr(pt.Y), 0, t.hwnd, 0)
	pTrPostMessage.Call(t.hwnd, wmNull, 0, 0)
	t.command(int(cmd))
}

func (t *tray) command(id int) {
	switch id {
	case trayOpen:
		if t.cfg.Open != nil {
			t.cfg.Open()
		}
	case trayCopyID:
		t.mu.Lock()
		id := t.cfg.ID
		t.mu.Unlock()
		_ = setClipboardText(id)
	case trayAutostart:
		if t.cfg.AutostartSet != nil && t.cfg.AutostartGet != nil {
			if err := t.cfg.AutostartSet(!t.cfg.AutostartGet()); err != nil {
				t.mu.Lock()
				t.balTitle, t.balText = "MyDesk", "Could not change the startup setting: "+err.Error()
				t.mu.Unlock()
				t.balloon()
			}
		}
	case trayExit:
		if t.cfg.Exit != nil {
			go t.cfg.Exit() // off the tray thread, which must keep pumping messages
		}
	}
}

var taskbarCreatedMsg uint32

func trayWndProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	t := trayInst
	if taskbarCreatedMsg == 0 {
		p, _ := syscall.UTF16PtrFromString("TaskbarCreated")
		r, _, _ := pTrRegisterWindowMsg.Call(uintptr(unsafe.Pointer(p)))
		taskbarCreatedMsg = uint32(r)
	}
	switch uint32(msg) {
	case wmTimer:
		if t != nil && t.add() {
			pTrKillTimer.Call(hwnd, wparam)
		}
		return 0
	case wmClose: // from a program that ends apps politely: it would take only the icon away
		return 0
	case wmTrayIcon:
		switch uint32(lparam) {
		case wmLButtonUp: // a double click sends this twice; showing the one window again is harmless
			if t != nil && t.cfg.Open != nil {
				t.cfg.Open()
			}
		case wmRButtonUp, wmContextMenu:
			if t != nil && t.cfg.Exit != nil { // no menu on a notification-only icon
				t.showMenu()
			}
		case ninBalloonUserClick:
			if t != nil && t.cfg.Open != nil {
				t.cfg.Open()
			}
			if t != nil && t.cfg.BalloonClosed != nil {
				t.cfg.BalloonClosed(true)
			}
		case ninBalloonTimeout, ninBalloonHide:
			if t != nil && t.cfg.BalloonClosed != nil {
				t.cfg.BalloonClosed(false)
			}
		}
		return 0
	case wmTrayBalloon:
		if t != nil {
			t.balloon()
		}
		return 0
	case wmTrayTip:
		if t != nil {
			t.setTip()
		}
		return 0
	case wmTrayClose:
		if t != nil {
			d := t.data()
			pTrShellNotifyIcon.Call(nimDelete, uintptr(unsafe.Pointer(&d)))
		}
		pTrDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		pTrPostQuitMessage.Call(0)
		return 0
	}
	if taskbarCreatedMsg != 0 && uint32(msg) == taskbarCreatedMsg && t != nil {
		if t.add() { // Explorer restarted: put the icon back
			pTrKillTimer.Call(hwnd, trayRetryTimer)
		}
		return 0
	}
	r, _, _ := pTrDefWindowProc.Call(hwnd, msg, wparam, lparam)
	return r
}
