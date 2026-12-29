//go:build windows

package main

import (
	"errors"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	monMu       sync.Mutex
	monScratch  []Monitor
	monCallback = syscall.NewCallback(func(hMon, hdc, lprc, data uintptr) uintptr {
		var mi monitorInfo
		mi.Size = uint32(unsafe.Sizeof(mi))
		if r, _, _ := pGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi))); r != 0 {
			monScratch = append(monScratch, Monitor{
				X:       int(mi.Monitor.Left),
				Y:       int(mi.Monitor.Top),
				W:       int(mi.Monitor.Right - mi.Monitor.Left),
				H:       int(mi.Monitor.Bottom - mi.Monitor.Top),
				Primary: mi.Flags&monitorPrimary != 0,
			})
		}
		return 1
	})
)

// listMonitors returns all monitors, primary first.
func listMonitors() []Monitor {
	monMu.Lock()
	defer monMu.Unlock()
	monScratch = monScratch[:0]
	pEnumDisplayMonitors.Call(0, 0, monCallback, 0)
	out := make([]Monitor, 0, len(monScratch))
	for _, m := range monScratch {
		if m.Primary {
			out = append([]Monitor{m}, out...)
		} else {
			out = append(out, m)
		}
	}
	for i := range out {
		out[i].I = i
	}
	return out
}

// secureDesktopActive reports whether the input desktop is not the normal
// user desktop (UAC prompt, lock screen, Ctrl+Alt+Del screen). A user-level
// process cannot capture or control that desktop.
func secureDesktopActive() bool {
	h, _, _ := pOpenInputDesktop.Call(0, 0, desktopReadObjects)
	if h == 0 {
		return true
	}
	defer pCloseDesktop.Call(h)
	var buf [64]uint16
	var needed uint32
	r, _, _ := pGetUserObjectInformationW.Call(h, uoiName, uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)*2), uintptr(unsafe.Pointer(&needed)))
	if r == 0 {
		return false
	}
	return syscall.UTF16ToString(buf[:]) != "Default"
}

// capturer grabs one monitor into a top-down 32bpp BGRA DIB, optionally
// scaled, with the mouse cursor composited in unless noCursor is set. It reads the screen through
// desktop duplication when it can (capture_dxgi_windows.go), else GDI.
type capturer struct {
	mon        Monitor
	outW, outH int
	memDC      uintptr
	bmp        uintptr
	oldObj     uintptr
	pix        []byte
	dd         *dupl     // nil: GDI
	ddWorked   bool      // duplication worked here before: worth retrying after it is lost
	ddRetry    time.Time // when to try it again
	ddLost     time.Time // when it was lost and opened again at once
	current    bool      // pix holds dd's last image and the cursor
	noCursor   bool
	gpu        *gpuDev // the encoder takes pictures that stay on this graphics chip; nil: it can't
	onGPU      bool    // the last picture did: it is dd.pic, not pix
}

const ddRetryGap = 2 * time.Second

// method names how the screen is read, for the log.
func (c *capturer) method() string {
	if c.dd != nil {
		return "desktop duplication"
	}
	return "GDI"
}

func newCapturer(mon Monitor, scale float64) (*capturer, error) {
	w, h := scaledSize(mon.W, mon.H, scale)
	screen, _, _ := pGetDC.Call(0)
	if screen == 0 {
		return nil, errors.New("GetDC failed")
	}
	defer pReleaseDC.Call(0, screen)

	memDC, _, _ := pCreateCompatibleDC.Call(screen)
	if memDC == 0 {
		return nil, errors.New("CreateCompatibleDC failed")
	}
	bi := bitmapInfoHeader{
		Width: int32(w), Height: -int32(h), // negative = top-down rows
		Planes: 1, BitCount: 32, Compression: biRGB,
	}
	bi.Size = uint32(unsafe.Sizeof(bi))
	var bits uintptr
	bmp, _, _ := pCreateDIBSection.Call(memDC, uintptr(unsafe.Pointer(&bi)), dibRGBColors,
		uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 || bits == 0 {
		pDeleteDC.Call(memDC)
		return nil, errors.New("CreateDIBSection failed")
	}
	old, _, _ := pSelectObject.Call(memDC, bmp)
	if w != mon.W || h != mon.H {
		pSetStretchBltMode.Call(memDC, halftone)
		pSetBrushOrgEx.Call(memDC, 0, 0, 0)
	}
	c := &capturer{
		mon: mon, outW: w, outH: h, memDC: memDC, bmp: bmp, oldObj: old,
		pix: unsafe.Slice((*byte)(uptr(bits)), w*h*4),
	}
	c.dd, _ = newDupl(mon) // GDI when it fails
	c.ddWorked = c.dd != nil
	return c, nil
}

// hideCursor leaves the pointer out of the picture (cursor_windows.go).
func (c *capturer) hideCursor(on bool) {
	if on != c.noCursor {
		c.noCursor, c.current = on, false
	}
}

// grab captures the screen. The returned slice is owned by the capturer and
// is overwritten by the next grab.
func (c *capturer) grab() ([]byte, error) {
	pix, _, err := c.next(0)
	return pix, err
}

// next is grab, but waits up to wait for the screen to change and reports
// whether it did: a frame is taken the moment it is on the screen, and a still
// screen costs nothing. GDI can't tell: it returns at once with changed set.
// pix is nil when the picture is on the graphics chip (onGPU); rects says what
// changed there.
func (c *capturer) next(wait time.Duration) (pix []byte, changed bool, err error) {
	if c.dd == nil && c.ddWorked && time.Now().After(c.ddRetry) {
		c.dd, _ = newDupl(c.mon)
		c.ddRetry = time.Now().Add(ddRetryGap)
	}
	if c.dd != nil {
		dst := c.pix
		if c.gpu == c.dd.g && c.noCursor {
			dst = nil
		}
		if gpu := dst == nil; gpu != c.onGPU {
			c.onGPU, c.current = gpu, false
		}
		changed, err := c.dd.frame(dst, c.outW, c.outH, wait, c.current, c.noCursor)
		switch err {
		case nil:
			if changed {
				c.current = true
				if dst != nil {
					c.drawCursor()
					pGdiFlush.Call()
				}
			}
			return dst, changed, nil
		case errNoDesktopFrame: // GDI this once
		default: // access lost (mode change, desktop switch...): GDI until it works again
			c.dd.close()
			c.dd = nil
			if now := time.Now(); now.Sub(c.ddLost) > ddRetryGap { // the first time in a while: most often it works again at once
				c.dd, _ = newDupl(c.mon)
				c.ddLost = now
			}
			c.ddRetry = time.Now().Add(ddRetryGap)
		}
	}
	c.current, c.onGPU = false, false
	screen, _, _ := pGetDC.Call(0)
	if screen == 0 {
		return nil, false, errors.New("GetDC failed")
	}
	var ok uintptr
	if c.outW == c.mon.W && c.outH == c.mon.H {
		ok, _, _ = pBitBlt.Call(c.memDC, 0, 0, uintptr(c.outW), uintptr(c.outH),
			screen, uintptr(c.mon.X), uintptr(c.mon.Y), srcCopy)
	} else {
		ok, _, _ = pStretchBlt.Call(c.memDC, 0, 0, uintptr(c.outW), uintptr(c.outH),
			screen, uintptr(c.mon.X), uintptr(c.mon.Y), uintptr(c.mon.W), uintptr(c.mon.H), srcCopy)
	}
	pReleaseDC.Call(0, screen)
	if ok == 0 {
		return nil, false, errors.New("screen copy failed (secure desktop or display change)")
	}
	c.drawCursor()
	pGdiFlush.Call()
	return c.pix, true, nil
}

// rects lists what the last picture changed, for one on the graphics chip.
func (c *capturer) rects() []rect {
	if c.dd.changed == nil {
		return []rect{{0, 0, c.outW, c.outH}}
	}
	out := make([]rect, len(c.dd.changed))
	for i, r := range c.dd.changed {
		out[i] = outRect(r, c.mon.W, c.mon.H, c.outW, c.outH)
	}
	return out
}

// pixels returns the last picture as BGRA, wherever it is (without the pointer
// when noCursor is set). It is overwritten like grab's.
func (c *capturer) pixels() ([]byte, error) {
	if !c.onGPU {
		return c.pix, nil
	}
	if err := c.dd.put(false, c.dd.pic); err != nil {
		return nil, err
	}
	return c.pix, c.dd.read(c.pix, c.outW, c.outH)
}

// pointerDrawn: Windows itself has put the pointer into the picture, as it
// does while a window is dragged. Only with a button down: at other times the
// same sign can mean that no pointer is shown at all.
func (c *capturer) pointerDrawn() bool {
	if c.dd == nil || !c.dd.ptrDrawn {
		return false
	}
	for _, button := range []uintptr{1, 2} { // VK_LBUTTON, VK_RBUTTON
		if r, _, _ := pKhAsyncKeyState.Call(button); r&0x8000 != 0 {
			return true
		}
	}
	return false
}

func (c *capturer) drawCursor() {
	if c.noCursor {
		return
	}
	var ci cursorInfo
	ci.Size = uint32(unsafe.Sizeof(ci))
	if r, _, _ := pGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci))); r == 0 || ci.Flags&cursorShowing == 0 {
		return
	}
	var ii iconInfo
	hx, hy := int32(0), int32(0)
	if r, _, _ := pGetIconInfo.Call(ci.Cursor, uintptr(unsafe.Pointer(&ii))); r != 0 {
		hx, hy = int32(ii.HotspotX), int32(ii.HotspotY)
		if ii.Mask != 0 {
			pDeleteObject.Call(ii.Mask)
		}
		if ii.Color != 0 {
			pDeleteObject.Call(ii.Color)
		}
	}
	sx := float64(c.outW) / float64(c.mon.W)
	sy := float64(c.outH) / float64(c.mon.H)
	x := int32(float64(ci.ScreenP.X-int32(c.mon.X))*sx) - hx
	y := int32(float64(ci.ScreenP.Y-int32(c.mon.Y))*sy) - hy
	if x < -64 || y < -64 || int(x) > c.outW || int(y) > c.outH {
		return // cursor is on another monitor
	}
	pDrawIconEx.Call(c.memDC, uintptr(x), uintptr(y), ci.Cursor, 0, 0, 0, 0, diNormal)
}

func (c *capturer) close() {
	if c.dd != nil {
		c.dd.close()
		c.dd = nil
	}
	if c.memDC != 0 {
		pSelectObject.Call(c.memDC, c.oldObj)
		pDeleteObject.Call(c.bmp)
		pDeleteDC.Call(c.memDC)
		c.memDC = 0
		c.pix = nil
	}
}
