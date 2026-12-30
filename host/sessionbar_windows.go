package main

// The bar that stays on top of everything while someone is connected: what they
// can do, who it is, since when, and Disconnect. It belongs to the process whose end also ends the
// sessions (the desktop app, or the front in service mode), so it is there
// whenever a remote session is.

import (
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	pSbCreateFont     = gdi32.NewProc("CreateFontW")
	pSbUpdateLayered  = user32TR.NewProc("UpdateLayeredWindow")
	pSbTrackMouse     = user32TR.NewProc("TrackMouseEvent")
	pSbSysParams      = user32TR.NewProc("SystemParametersInfoW")
	pSbDpiForWindow   = user32TR.NewProc("GetDpiForWindow") // Windows 10 1607+
	pSbSetTimer       = user32TR.NewProc("SetTimer")
	pSbLoadCursor     = user32TR.NewProc("LoadCursorW")
	pSbScreenToClient = user32TR.NewProc("ScreenToClient")
)

const (
	wmBarUpdate = 0x8000 + 20 // WM_APP+20
	wmBarClose  = 0x8000 + 21

	// sizes at 96 dpi; the window is barEdge larger on each side, for the shadow
	barW, barH       = 472, 64
	barEdge          = 12
	barBtnW, barBtnH = 104, 40
	barOpenW         = 64
	barPad           = 12

	// 0xRRGGBB, the dark set of clientweb/style.css
	barBg, barLine, barInk, barSoft = 0x1B221F, 0x33403A, 0xEEF2EF, 0xA9B6AF
	barLive, barRed, barBtn         = 0xFFC21A, 0xA8261C, 0x2F3A35
	barRedHot, barBtnHot            = 0xC4382C, 0x3E4B45
)

const (
	hotNone = iota
	hotOpen
	hotEnd
)

type sessionBar struct {
	open func()              // "Open": show the MyDesk window
	end  func(sids []string) // "Disconnect"
	hwnd uintptr
	done chan struct{}

	mu   sync.Mutex
	list []frontSession

	// bar thread only
	placed bool
	hot    int    // the button under the pointer
	shown  string // the texts in the picture
	dc     uintptr
	bmp    uintptr
	pix    []byte // premultiplied BGRA, what dc draws on
	w, h   int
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

// barTexts: the bar's two lines. A name that a stranger chose never begins a sentence.
func barTexts(list []frontSession, now time.Time) (what, who string) {
	if len(list) == 0 {
		return "", ""
	}
	control, admin := false, false
	names := make([]string, len(list))
	since := int64(0)
	for i, s := range list {
		control, admin = control || s.Control, admin || s.Admin
		names[i] = "\u201c" + s.Name + "\u201d"
		if s.Since > 0 && (since == 0 || s.Since < since) {
			since = s.Since
		}
	}
	what = "Someone can "
	if len(list) > 1 {
		what = fmt.Sprintf("%d devices can ", len(list))
	}
	if control || admin {
		what += "control this PC"
	} else {
		what += "see this PC"
	}
	who = strings.Join(names, ", ")
	if min := int(now.Unix()-since) / 60; since > 0 && min >= 60 {
		who = fmt.Sprintf("%d h %d min, %s", min/60, min%60, who)
	} else if since > 0 && min > 0 {
		who = fmt.Sprintf("%d min, %s", min, who)
	}
	if admin {
		who = "as administrator, " + who
	}
	return what, who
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
	top := b.px(barEdge) + (b.px(barH)-b.px(barBtnH))/2
	r := b.px(barEdge) + b.px(barW) - b.px(barPad)
	end = rectW{int32(r - b.px(barBtnW)), int32(top), int32(r), int32(top + b.px(barBtnH))}
	r = int(end.Left) - b.px(8)
	open = rectW{int32(r - b.px(barOpenW)), int32(top), int32(r), int32(top + b.px(barBtnH))}
	return end, open
}

func inRect(r rectW, x, y int32) bool {
	return x >= r.Left && x < r.Right && y >= r.Top && y < r.Bottom
}

// corner is where the window goes: the bottom right corner of the main screen's work area.
func (b *sessionBar) corner() pointW {
	var wa rectW
	pSbSysParams.Call(0x30, 0, uintptr(unsafe.Pointer(&wa)), 0) // SPI_GETWORKAREA
	m := b.px(4)
	return pointW{wa.Right - int32(b.w+m), wa.Bottom - int32(b.h+m)}
}

// push shows the picture as it is: at a place (nil: where the window is) and as solid as alpha says.
func (b *sessionBar) push(at *pointW, alpha byte) {
	size, from := pointW{int32(b.w), int32(b.h)}, pointW{}
	blend := uint32(alpha)<<16 | 1<<24                                                                                                                                         // AC_SRC_OVER, AC_SRC_ALPHA
	pSbUpdateLayered.Call(b.hwnd, 0, uintptr(unsafe.Pointer(at)), uintptr(unsafe.Pointer(&size)), b.dc, uintptr(unsafe.Pointer(&from)), 0, uintptr(unsafe.Pointer(&blend)), 2) // ULW_ALPHA
}

func (b *sessionBar) update() {
	b.mu.Lock()
	n := len(b.list)
	b.mu.Unlock()
	if n == 0 {
		pPvShowWindow.Call(b.hwnd, 0)    // SW_HIDE
		b.placed, b.hot = false, hotNone // the next session finds it in its corner again
		return
	}
	if !b.paint() {
		return
	}
	if b.placed {
		b.push(nil, 255)
		return
	}
	b.placed = true
	at := b.corner()
	moves := int32(1)
	pSbSysParams.Call(0x1042, 0, uintptr(unsafe.Pointer(&moves)), 0) // SPI_GETCLIENTAREAANIMATION: Windows' own switch for less movement
	if moves == 0 {
		b.push(&at, 255)
	} else {
		b.push(&at, 0)
	}
	pSetWindowPos.Call(b.hwnd, ^uintptr(0), 0, 0, 0, 0, pvRaise)
	pPvShowWindow.Call(b.hwnd, 4) // SW_SHOWNOACTIVATE
	for t, start := 0.0, time.Now(); moves != 0 && t < 1; time.Sleep(12 * time.Millisecond) {
		t = min(1, float64(time.Since(start))/float64(260*time.Millisecond))
		left := math.Pow(1-t, 3) // fast, then it settles
		b.push(&pointW{at.X, at.Y + int32(left*float64(b.px(28)))}, byte(255*(1-left)))
	}
}

// canvas is the picture in memory, new when its size changes.
func (b *sessionBar) canvas() bool {
	w, h := b.px(barW)+2*b.px(barEdge), b.px(barH)+2*b.px(barEdge)
	if b.dc != 0 && w == b.w && h == b.h {
		clear(b.pix)
		return true
	}
	dc, _, _ := pCreateCompatibleDC.Call(0)
	bi := bitmapInfoHeader{Width: int32(w), Height: -int32(h), Planes: 1, BitCount: 32, Compression: biRGB}
	bi.Size = uint32(unsafe.Sizeof(bi))
	var bits uintptr
	bmp, _, _ := pCreateDIBSection.Call(dc, uintptr(unsafe.Pointer(&bi)), dibRGBColors, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 || bits == 0 {
		pDeleteDC.Call(dc)
		return false
	}
	pSelectObject.Call(dc, bmp)
	if b.dc != 0 {
		pDeleteDC.Call(b.dc)
		pDeleteObject.Call(b.bmp)
	}
	b.dc, b.bmp, b.w, b.h, b.pix = dc, bmp, w, h, unsafe.Slice((*byte)(uptr(bits)), w*h*4)
	return true
}

// round fills a rectangle with round corners, smooth at the edge. soft: how far the edge fades out, for a shadow.
func (b *sessionBar) round(r rectW, radius, soft float64, rgb uint32, alpha float64) {
	cx, cy := float64(r.Left+r.Right)/2, float64(r.Top+r.Bottom)/2
	hw, hh := float64(r.Right-r.Left)/2-radius, float64(r.Bottom-r.Top)/2-radius
	pad := int32(soft)
	for y := max(0, r.Top-pad); y < min(int32(b.h), r.Bottom+pad); y++ {
		for x := max(0, r.Left-pad); x < min(int32(b.w), r.Right+pad); x++ {
			dx, dy := math.Abs(float64(x)+.5-cx)-hw, math.Abs(float64(y)+.5-cy)-hh
			out := math.Hypot(max(dx, 0), max(dy, 0)) + min(max(dx, dy), 0) - radius // the distance to the edge, inside it is negative
			a := max(0, min(1, .5-out))
			if soft > 0 {
				a = max(0, min(1, 1-(out+soft/3)/(soft*4/3)))
				a *= a
			}
			if a *= alpha; a == 0 {
				continue
			}
			p := b.pix[(int(y)*b.w+int(x))*4:]
			for i, v := range [4]uint32{rgb & 255, rgb >> 8 & 255, rgb >> 16 & 255, 255} {
				p[i] = byte(float64(v)*a + float64(p[i])*(1-a) + .5)
			}
		}
	}
}

func (b *sessionBar) text(s string, r rectW, size, weight int, rgb uint32, flags uintptr) {
	face := utf16z("Segoe UI")
	f, _, _ := pSbCreateFont.Call(uintptr(-b.px(size)), 0, 0, 0, uintptr(weight), 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(&face[0]))) // ClearType
	old, _, _ := pSelectObject.Call(b.dc, f)
	pPvSetBkMode.Call(b.dc, 1)
	pPvSetTextColor.Call(b.dc, uintptr(rgb>>16&255|rgb&0xFF00|rgb&255<<16))
	t, cut := utf16z(s), r
	pPvDrawText.Call(b.dc, uintptr(unsafe.Pointer(&t[0])), ^uintptr(0), uintptr(unsafe.Pointer(&cut)), flags|0x4|0x20|0x800|0x8000) // VCENTER|SINGLELINE|NOPREFIX|END_ELLIPSIS
	pSelectObject.Call(b.dc, old)
	pDeleteObject.Call(f)
	pGdiFlush.Call()
	for y := r.Top; y < r.Bottom; y++ { // GDI leaves holes in the alpha where it writes; every text stands on something solid
		for x := r.Left; x < r.Right; x++ {
			b.pix[(int(y)*b.w+int(x))*4+3] = 255
		}
	}
}

// paint draws the bar into memory.
func (b *sessionBar) paint() bool {
	b.mu.Lock()
	what, who := barTexts(b.list, time.Now())
	b.mu.Unlock()
	if !b.canvas() {
		return false
	}
	b.shown = what + who
	in := func(r rectW, v int) rectW {
		d := int32(v)
		return rectW{r.Left + d, r.Top + d, r.Right - d, r.Bottom - d}
	}
	r := func(v int) float64 { return float64(b.px(v)) }
	e := int32(b.px(barEdge))
	bar := rectW{e, e, int32(b.w) - e, int32(b.h) - e}
	b.round(rectW{bar.Left, bar.Top + int32(b.px(2)), bar.Right, bar.Bottom + int32(b.px(2))}, r(16), r(10), 0, .45)
	b.round(bar, r(16), 0, barLine, 1)
	b.round(in(bar, max(1, b.px(1))), r(15), 0, barBg, 1)

	d := int32(b.px(14))
	sun := rectW{e + int32(b.px(18)), (int32(b.h) - d) / 2, e + int32(b.px(18)) + d, (int32(b.h)-d)/2 + d}
	b.round(sun, float64(d)/2, 0, barLive, 1)

	end, open := b.buttons()
	left, right := sun.Right+int32(b.px(14)), open.Left-int32(b.px(10))
	b.text(what, rectW{left, e + int32(b.px(11)), right, e + int32(b.px(32))}, 14, 600, barInk, 0)
	b.text(who, rectW{left, e + int32(b.px(32)), right, e + int32(b.px(52))}, 13, 400, barSoft, 0)
	fill := func(hot bool, on, off uint32) uint32 {
		if hot {
			return on
		}
		return off
	}
	b.round(open, r(10), 0, fill(b.hot == hotOpen, barBtnHot, barBtn), 1)
	b.text("Open", in(open, b.px(4)), 14, 600, barInk, 1) // DT_CENTER
	b.round(end, r(10), 0, fill(b.hot == hotEnd, barRedHot, barRed), 1)
	b.text("Disconnect", in(end, b.px(4)), 14, 600, 0xFFFFFF, 1)
	return true
}

// point at a button: it lights up.
func (b *sessionBar) point(hot int) {
	if hot == b.hot || !b.placed {
		return
	}
	b.hot = hot
	if b.paint() {
		b.push(nil, 255)
	}
}

func (b *sessionBar) button(x, y int32) int {
	if end, open := b.buttons(); inRect(end, x, y) {
		return hotEnd
	} else if inRect(open, x, y) {
		return hotOpen
	}
	return hotNone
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
	case 0x0010: // WM_CLOSE: closing the bar is disconnecting
		b.disconnect()
		return 0
	case 0x0021: // WM_MOUSEACTIVATE
		return 3 // MA_NOACTIVATE
	case 0x0084: // WM_NCHITTEST: drag it anywhere but on the buttons
		pt := struct{ X, Y int32 }{x, y}
		pSbScreenToClient.Call(hwnd, uintptr(unsafe.Pointer(&pt)))
		if b.button(pt.X, pt.Y) != hotNone {
			return 1 // HTCLIENT
		}
		return 2 // HTCAPTION
	case wmLButtonUp:
		switch b.button(x, y) {
		case hotEnd:
			b.disconnect()
		case hotOpen:
			go b.open()
		}
		return 0
	case 0x0200: // WM_MOUSEMOVE
		b.point(b.button(x, y))
		ev := struct {
			Size, Flags uint32
			Wnd         uintptr
			Hover       uint32
		}{Flags: 2, Wnd: hwnd} // TME_LEAVE
		ev.Size = uint32(unsafe.Sizeof(ev))
		pSbTrackMouse.Call(uintptr(unsafe.Pointer(&ev)))
		return 0
	case 0x02A3: // WM_MOUSELEAVE
		b.point(hotNone)
		return 0
	case 0x007E, 0x02E0: // WM_DISPLAYCHANGE, WM_DPICHANGED
		if b.placed && b.paint() {
			at := b.corner()
			b.push(&at, 255)
		}
		return 0
	case 0x0113: // WM_TIMER: stay above windows that became topmost later, and count the minutes
		if b.placed {
			pSetWindowPos.Call(hwnd, ^uintptr(0), 0, 0, 0, 0, pvRaise)
			b.mu.Lock()
			what, who := barTexts(b.list, time.Now())
			b.mu.Unlock()
			if what+who != b.shown && what != "" && b.paint() {
				b.push(nil, 255)
			}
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
	hwnd, _, _ := pTrCreateWindowEx.Call(0x8|0x80|0x80000|0x08000000, // TOPMOST|TOOLWINDOW|LAYERED|NOACTIVATE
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
