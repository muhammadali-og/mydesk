package main

// The bar that stays on top of everything while someone is connected: who it
// is, and Disconnect. It belongs to the process whose end also ends the
// sessions (the desktop app, or the front in service mode), so it is there
// whenever a remote session is.

import (
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

var (
	pSbCreateFont     = gdi32.NewProc("CreateFontW")
	pSbCreateBrush    = gdi32.NewProc("CreateSolidBrush")
	pSbCreatePen      = gdi32.NewProc("CreatePen")
	pSbRoundRect      = gdi32.NewProc("RoundRect")
	pSbEllipse        = gdi32.NewProc("Ellipse")
	pSbCreateRoundRgn = gdi32.NewProc("CreateRoundRectRgn")
	pSbSetWindowRgn   = user32TR.NewProc("SetWindowRgn")
	pSbInvalidate     = user32TR.NewProc("InvalidateRect")
	pSbSysParams      = user32TR.NewProc("SystemParametersInfoW")
	pSbDpiForWindow   = user32TR.NewProc("GetDpiForWindow") // Windows 10 1607+
	pSbSetTimer       = user32TR.NewProc("SetTimer")
	pSbLoadCursor     = user32TR.NewProc("LoadCursorW")
	pSbScreenToClient = user32TR.NewProc("ScreenToClient")
)

const (
	wmBarUpdate = 0x8000 + 20 // WM_APP+20
	wmBarClose  = 0x8000 + 21

	// sizes at 96 dpi
	barW, barH       = 404, 60
	barBtnW, barBtnH = 104, 34
	barOpenW         = 58
	barPad           = 13

	// 0x00BBGGRR
	barBg, barLine, barInk, barSoft = 0x2A1A12, 0x4D372B, 0xFFFFFF, 0xC9B8AA
	barLive, barRed, barBtn         = 0x77C94F, 0x3B3BD0, 0x46301F
)

type sessionBar struct {
	open func()              // "Open": show the MyDesk window
	end  func(sids []string) // "Disconnect"
	hwnd uintptr
	done chan struct{}

	mu     sync.Mutex
	list   []frontSession
	placed bool // bar thread only
}

var barInst *sessionBar // the window procedure is process-wide

// startSessionBar creates the (hidden) bar; nil if Windows refuses.
func startSessionBar(open func(), end func(sids []string)) *sessionBar {
	b := &sessionBar{open: open, end: end, done: make(chan struct{})}
	ready := make(chan bool, 1)
	go b.loop(ready)
	if !<-ready {
		return nil
	}
	return b
}

// Set shows the bar for these sessions, or hides it when there are none.
func (b *sessionBar) Set(list []frontSession) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.list = append([]frontSession(nil), list...)
	b.mu.Unlock()
	pTrPostMessage.Call(b.hwnd, wmBarUpdate, 0, 0)
}

func (b *sessionBar) Close() {
	if b != nil {
		pTrPostMessage.Call(b.hwnd, wmBarClose, 0, 0)
		<-b.done
	}
}

// barTexts: the bar's two lines.
func barTexts(list []frontSession) (who, what string) {
	if len(list) == 0 {
		return "", ""
	}
	control, admin := false, false
	for _, s := range list {
		control, admin = control || s.Control, admin || s.Admin
	}
	what = "can see this PC"
	if control {
		what = "can see and control this PC"
	}
	if admin {
		what += " as administrator"
	}
	if len(list) == 1 {
		return list[0].Name, what
	}
	return fmt.Sprintf("%s and %d more", list[0].Name, len(list)-1), what
}

func (b *sessionBar) scale() int {
	if pSbDpiForWindow.Find() == nil {
		if d, _, _ := pSbDpiForWindow.Call(b.hwnd); d >= 96 {
			return int(d)
		}
	}
	return 96
}

func (b *sessionBar) px(v int) int { return v * b.scale() / 96 }

// buttons are the client rectangles of Disconnect and Open.
func (b *sessionBar) buttons() (end, open rectW) {
	top := (b.px(barH) - b.px(barBtnH)) / 2
	r := b.px(barW) - b.px(barPad)
	end = rectW{int32(r - b.px(barBtnW)), int32(top), int32(r), int32(top + b.px(barBtnH))}
	r = int(end.Left) - b.px(8)
	open = rectW{int32(r - b.px(barOpenW)), int32(top), int32(r), int32(top + b.px(barBtnH))}
	return end, open
}

func inRect(r rectW, x, y int32) bool {
	return x >= r.Left && x < r.Right && y >= r.Top && y < r.Bottom
}

// place puts the bar in the bottom right corner of the main screen's work area.
func (b *sessionBar) place() {
	var wa rectW
	pSbSysParams.Call(0x30, 0, uintptr(unsafe.Pointer(&wa)), 0) // SPI_GETWORKAREA
	w, h := b.px(barW), b.px(barH)
	m := b.px(16)
	pSetWindowPos.Call(b.hwnd, ^uintptr(0), uintptr(int(wa.Right)-w-m), uintptr(int(wa.Bottom)-h-m), uintptr(w), uintptr(h), 0x10) // topmost, no activate
	rgn, _, _ := pSbCreateRoundRgn.Call(0, 0, uintptr(w+1), uintptr(h+1), uintptr(b.px(16)), uintptr(b.px(16)))
	pSbSetWindowRgn.Call(b.hwnd, rgn, 1) // Windows owns the region now
	b.placed = true
}

func (b *sessionBar) update() {
	b.mu.Lock()
	n := len(b.list)
	b.mu.Unlock()
	if n == 0 {
		pPvShowWindow.Call(b.hwnd, 0) // SW_HIDE
		b.placed = false              // the next session finds it in its corner again
		return
	}
	if !b.placed {
		b.place()
	}
	pPvShowWindow.Call(b.hwnd, 4) // SW_SHOWNOACTIVATE
	pSbInvalidate.Call(b.hwnd, 0, 1)
}

func (b *sessionBar) paint() {
	var ps pvPaint
	dc, _, _ := pPvBeginPaint.Call(b.hwnd, uintptr(unsafe.Pointer(&ps)))
	defer pPvEndPaint.Call(b.hwnd, uintptr(unsafe.Pointer(&ps)))
	b.mu.Lock()
	who, what := barTexts(b.list)
	b.mu.Unlock()

	obj := func(h uintptr) func() { // selects h and returns what undoes it
		old, _, _ := pSelectObject.Call(dc, h)
		return func() { pSelectObject.Call(dc, old); pDeleteObject.Call(h) }
	}
	box := func(r rectW, fill, line uintptr, round int) {
		br, _, _ := pSbCreateBrush.Call(fill)
		pen, _, _ := pSbCreatePen.Call(0, 1, line)
		d1, d2 := obj(br), obj(pen)
		pSbRoundRect.Call(dc, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right), uintptr(r.Bottom), uintptr(b.px(round)), uintptr(b.px(round)))
		d2()
		d1()
	}
	text := func(s string, r rectW, size, weight int, color, flags uintptr) {
		face := utf16z("Segoe UI")
		f, _, _ := pSbCreateFont.Call(uintptr(-b.px(size)), 0, 0, 0, uintptr(weight), 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(&face[0]))) // ClearType
		undo := obj(f)
		pPvSetTextColor.Call(dc, color)
		t := utf16z(s)
		pPvDrawText.Call(dc, uintptr(unsafe.Pointer(&t[0])), ^uintptr(0), uintptr(unsafe.Pointer(&r)), flags|0x4|0x20|0x800|0x8000) // VCENTER|SINGLELINE|NOPREFIX|END_ELLIPSIS
		undo()
	}
	pPvSetBkMode.Call(dc, 1)
	w, h := int32(b.px(barW)), int32(b.px(barH))
	box(rectW{0, 0, w, h}, barBg, barLine, 16)

	d := int32(b.px(9))
	br, _, _ := pSbCreateBrush.Call(barLive)
	pen, _, _ := pSbCreatePen.Call(5, 0, 0) // PS_NULL
	d1, d2 := obj(br), obj(pen)
	pSbEllipse.Call(dc, uintptr(b.px(barPad)), uintptr((h-d)/2), uintptr(int32(b.px(barPad))+d+1), uintptr((h+d)/2+1))
	d2()
	d1()

	end, open := b.buttons()
	left := int32(b.px(barPad + 9 + 10))
	text(who, rectW{left, int32(b.px(10)), open.Left - int32(b.px(8)), int32(b.px(31))}, 14, 600, barInk, 0)
	text(what, rectW{left, int32(b.px(30)), open.Left - int32(b.px(8)), int32(b.px(49))}, 12, 400, barSoft, 0)
	box(open, barBtn, barLine, 9)
	text("Open", open, 13, 400, barInk, 1) // DT_CENTER
	box(end, barRed, barRed, 9)
	text("Disconnect", end, 13, 600, barInk, 1)
}

func (b *sessionBar) disconnect() {
	b.mu.Lock()
	sids := make([]string, len(b.list))
	for i, s := range b.list {
		sids[i] = s.Sid
	}
	b.mu.Unlock()
	if len(sids) > 0 {
		go b.end(sids)
	}
}

var barWndProc = syscall.NewCallback(func(hwnd, msg, wp, lp uintptr) uintptr {
	b := barInst
	if b == nil || b.hwnd == 0 {
		r, _, _ := pTrDefWindowProc.Call(hwnd, msg, wp, lp)
		return r
	}
	x, y := int32(int16(lp)), int32(int16(lp>>16))
	switch uint32(msg) {
	case wmBarUpdate:
		b.update()
		return 0
	case wmBarClose:
		pTrDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		pTrPostQuitMessage.Call(0)
		return 0
	case 0x000F: // WM_PAINT
		b.paint()
		return 0
	case 0x0014: // WM_ERASEBKGND: paint covers everything
		return 1
	case 0x0010: // WM_CLOSE: closing the bar is disconnecting
		b.disconnect()
		return 0
	case 0x0021: // WM_MOUSEACTIVATE
		return 3 // MA_NOACTIVATE
	case 0x0084: // WM_NCHITTEST: drag it anywhere but on the buttons
		pt := struct{ X, Y int32 }{x, y}
		pSbScreenToClient.Call(hwnd, uintptr(unsafe.Pointer(&pt)))
		if end, open := b.buttons(); inRect(end, pt.X, pt.Y) || inRect(open, pt.X, pt.Y) {
			return 1 // HTCLIENT
		}
		return 2 // HTCAPTION
	case wmLButtonUp:
		end, open := b.buttons()
		if inRect(end, x, y) {
			b.disconnect()
		} else if inRect(open, x, y) {
			go b.open()
		}
		return 0
	case 0x007E, 0x02E0: // WM_DISPLAYCHANGE, WM_DPICHANGED
		if b.placed {
			b.place()
			pSbInvalidate.Call(hwnd, 0, 1)
		}
		return 0
	case 0x0113: // WM_TIMER: stay above windows that became topmost later
		if b.placed {
			pSetWindowPos.Call(hwnd, ^uintptr(0), 0, 0, 0, 0, pvRaise)
		}
		return 0
	}
	r, _, _ := pTrDefWindowProc.Call(hwnd, msg, wp, lp)
	return r
})

func (b *sessionBar) loop(ready chan<- bool) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(b.done)
	inst, _, _ := pTrGetModuleHandle.Call(0)
	class := utf16z("MyDeskSessionBar")
	arrow, _, _ := pSbLoadCursor.Call(0, 32512) // IDC_ARROW
	wc := wndClassEx{WndProc: barWndProc, Instance: inst, Cursor: arrow, ClassName: &class[0]}
	wc.Size = uint32(unsafe.Sizeof(wc))
	pTrRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc)))
	title := utf16z("MyDesk: connected")
	hwnd, _, _ := pTrCreateWindowEx.Call(0x8|0x80|0x08000000, // TOPMOST|TOOLWINDOW|NOACTIVATE
		uintptr(unsafe.Pointer(&class[0])), uintptr(unsafe.Pointer(&title[0])), 0x80000000, 0, 0, barW, barH, 0, 0, inst, 0) // WS_POPUP
	if hwnd == 0 {
		ready <- false
		return
	}
	b.hwnd = hwnd
	barInst = b
	pSbSetTimer.Call(hwnd, 1, 2000, 0)
	ready <- true
	var m trayMsg
	for {
		if r, _, _ := pTrGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0); int32(r) <= 0 {
			return
		}
		pTrTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pTrDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
}
