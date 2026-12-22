//go:build windows

package main

// Pointer strokes a viewer draws on this PC's screen (docs/PROTOCOL_V2.md
// B4a "pointer"): a click-through topmost window over all monitors whose
// background is a transparent colour key.

import (
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	drawKeep       = 4 * time.Second
	drawMaxPoints  = 4000 // per session
	drawMaxStrokes = 200
)

var drawColors = [4]uintptr{0x4D48E5, 0x00B8F5, 0x6CA430, 0xDD633E} // red, yellow, green, blue as 0x00BBGGRR

type drawStroke struct {
	owner any
	color int
	pts   [][2]int32 // screen pixels
	last  time.Time
}

var drawing struct {
	mu      sync.Mutex
	strokes []*drawStroke
	running bool
	erase   bool // something went away: repaint from scratch
}

// drawPoints adds to the owner's current stroke, or starts one.
func drawPoints(owner any, color int, start bool, pts [][2]int32) {
	d := &drawing
	d.mu.Lock()
	defer d.mu.Unlock()
	var cur *drawStroke
	strokes, points := 0, len(pts)
	for _, s := range d.strokes {
		if s.owner == owner {
			cur = s
			strokes++
			points += len(s.pts)
		}
	}
	if points > drawMaxPoints || (start && strokes >= drawMaxStrokes) {
		return
	}
	if cur == nil || start {
		cur = &drawStroke{owner: owner, color: color}
		d.strokes = append(d.strokes, cur)
	}
	cur.pts = append(cur.pts, pts...)
	cur.last = time.Now()
	if !d.running {
		d.running = true
		go drawLoop()
	}
}

// drawExpire removes what is older than drawKeep, or everything of owner.
func drawExpire(owner any) (left int) {
	d := &drawing
	d.mu.Lock()
	defer d.mu.Unlock()
	keep := d.strokes[:0]
	for _, s := range d.strokes {
		if s.owner != owner && time.Since(s.last) < drawKeep {
			keep = append(keep, s)
		}
	}
	d.erase = d.erase || len(keep) != len(d.strokes)
	clear(d.strokes[len(keep):])
	d.strokes = keep
	return len(keep)
}

var (
	drawClass     = windows.StringToUTF16Ptr("MyDeskPointer")
	drawClassOnce sync.Once
	pDrInvalidate = user32TR.NewProc("InvalidateRect")
	pDrCreatePen  = gdi32.NewProc("CreatePen")
	pDrSelect     = gdi32.NewProc("SelectObject")
	pDrDelete     = gdi32.NewProc("DeleteObject")
	pDrPolyline   = gdi32.NewProc("Polyline")
	pDrMetrics    = user32TR.NewProc("GetSystemMetrics")
)

var drawWndProc = syscall.NewCallback(func(h, msg, wp, lp uintptr) uintptr {
	if msg != 0x000F { // WM_PAINT
		r, _, _ := pTrDefWindowProc.Call(h, msg, wp, lp)
		return r
	}
	var ps pvPaint
	dc, _, _ := pPvBeginPaint.Call(h, uintptr(unsafe.Pointer(&ps)))
	left, top, _, hgt := virtualScreen()
	drawing.mu.Lock()
	for _, s := range drawing.strokes {
		pts := make([][2]int32, 0, len(s.pts)+1)
		for _, p := range s.pts {
			pts = append(pts, [2]int32{p[0] - left, p[1] - top})
		}
		pts = append(pts, [2]int32{pts[len(pts)-1][0] + 1, pts[len(pts)-1][1]}) // Polyline leaves out its last point; also makes a dot visible
		pen, _, _ := pDrCreatePen.Call(0, uintptr(max(4, hgt/200)), drawColors[s.color])
		old, _, _ := pDrSelect.Call(dc, pen)
		pDrPolyline.Call(dc, uintptr(unsafe.Pointer(&pts[0])), uintptr(len(pts)))
		pDrSelect.Call(dc, old)
		pDrDelete.Call(pen)
	}
	drawing.mu.Unlock()
	pPvEndPaint.Call(h, uintptr(unsafe.Pointer(&ps)))
	return 0
})

func virtualScreen() (x, y, w, h int32) {
	m := func(i uintptr) int32 { r, _, _ := pDrMetrics.Call(i); return int32(r) }
	return m(76), m(77), m(78), m(79) // SM_X/Y/CX/CYVIRTUALSCREEN
}

func newDrawWindow() uintptr {
	inst, _, _ := pTrGetModuleHandle.Call(0)
	drawClassOnce.Do(func() {
		black, _, _ := pPvGetStockObject.Call(4) // BLACK_BRUSH, the colour key
		wc := wndClassEx{WndProc: drawWndProc, Instance: inst, Background: black, ClassName: drawClass}
		wc.Size = uint32(unsafe.Sizeof(wc))
		pTrRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc)))
	})
	x, y, w, h := virtualScreen()
	win, _, _ := pTrCreateWindowEx.Call(pvExStyle, uintptr(unsafe.Pointer(drawClass)), 0, pvStyle,
		uintptr(x), uintptr(y), uintptr(w), uintptr(h), 0, 0, inst, 0)
	if win != 0 {
		pPvSetLayeredAttrs.Call(win, 0, 0, 1) // LWA_COLORKEY, black
		pPvShowWindow.Call(win, 4)            // SW_SHOWNOACTIVATE
	}
	return win
}

// drawLoop owns the window; it ends when no stroke is left.
func drawLoop() {
	runtime.LockOSThread()
	var d *deskFollower
	if followInputDesktop {
		d = newDeskFollower()
		d.sync()
	}
	win := newDrawWindow()
	var m trayMsg
	for {
		left := drawExpire(nil)
		drawing.mu.Lock()
		if left == 0 || win == 0 {
			drawing.strokes, drawing.running, drawing.erase = nil, false, false
			drawing.mu.Unlock()
			break
		}
		erase := uintptr(0)
		if drawing.erase {
			erase = 1
		}
		drawing.erase = false
		drawing.mu.Unlock()
		if d != nil {
			if n := inputDesktopName(); n != "" && n != d.name && !isPromptDesktop(n) { // a thread with windows can't change desktop
				pTrDestroyWindow.Call(win)
				d.sync()
				win = newDrawWindow()
			}
		}
		pDrInvalidate.Call(win, 0, erase)
		pPvMsgWait.Call(0, 0, 33, 0, 0)
		for {
			if r, _, _ := pPvPeekMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0, 1); r == 0 { // PM_REMOVE
				break
			}
			pTrDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
		}
	}
	if win != 0 {
		pTrDestroyWindow.Call(win)
	}
	if d == nil || d.release() { // else stay locked: the thread is attached to another desktop
		runtime.UnlockOSThread()
	}
}
