package main

// The mouse pointer travels apart from the picture for viewers that ask for
// it ("cursor" in docs/PROTOCOL_P2P.md): the viewer wears the remote
// pointer's shape on its own mouse, which moves without any delay. Drawn into
// the picture it would trail behind that mouse as a second pointer.

import (
	"bytes"
	"encoding/base64"
	"hash/fnv"
	"image"
	"image/png"
	"time"
	"unsafe"
)

const (
	cursorMax    = 128 // browsers take no larger pointer
	cursorPosGap = 30 * time.Millisecond

	cursorViewerMs = 300 // the viewer is moving the pointer
)

// cursorFeed is the capture loop's memory of what the viewer was told.
type cursorFeed struct {
	handle uintptr // 0 = hidden
	known  bool    // handle is what the viewer shows
	drawn  bool    // the picture already has the pointer in it: the viewer shows none
	shapes map[uint32]bool
	x, y   int32
	posAt  time.Time
	placed bool
}

// send tells the viewer about a new shape, and where the pointer is when it
// was not the viewer who moved it there.
func (f *cursorFeed) send(ss *session, mon Monitor, drawn bool) {
	var ci cursorInfo
	ci.Size = uint32(unsafe.Sizeof(ci))
	if r, _, _ := pGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci))); r == 0 {
		return
	}
	h := ci.Cursor
	if ci.Flags&cursorShowing == 0 {
		h = 0
	}
	x, y := ci.ScreenP.X, ci.ScreenP.Y
	onMon := int(x) >= mon.X && int(y) >= mon.Y && int(x) < mon.X+mon.W && int(y) < mon.Y+mon.H
	drawn = drawn && h != 0 && onMon // on another monitor it is in no picture either
	if !f.known || h != f.handle || drawn != f.drawn {
		f.handle, f.known, f.drawn = h, true, drawn
		m := map[string]any{"t": "cur", "id": 0}
		if drawn {
			m["drawn"] = true
		}
		if h != 0 {
			if img, hx, hy := cursorImage(h); img != nil {
				sum := fnv.New32a()
				sum.Write(img.Pix)
				sum.Write([]byte{byte(hx), byte(hy)})
				id := sum.Sum32() | 1 // never 0
				m["id"] = id
				if !f.shapes[id] {
					var b bytes.Buffer
					if png.Encode(&b, img) == nil {
						m["png"], m["hx"], m["hy"] = base64.StdEncoding.EncodeToString(b.Bytes()), hx, hy
						f.shapes[id] = true
					}
				}
			}
		}
		ss.sendJSON(m)
	}
	if f.placed && x == f.x && y == f.y || time.Since(f.posAt) < cursorPosGap {
		return
	}
	to := ss.movedTo.Load()
	mine := ss.movedAt.Load() > 0 && abs32(x-int32(to>>32)) <= 1 && abs32(y-int32(to)) <= 1
	if !mine && time.Now().UnixMilli()-ss.movedAt.Load() < cursorViewerMs {
		return // most likely the viewer's move is still on its way: look again later
	}
	f.x, f.y, f.placed, f.posAt = x, y, true, time.Now()
	if !mine {
		ss.sendJSON(map[string]any{"t": "curpos", "x": clampF(float64(int(x)-mon.X)/float64(max(mon.W-1, 1)), -1, 2), "y": clampF(float64(int(y)-mon.Y)/float64(max(mon.H-1, 1)), -1, 2)})
	}
}

func abs32(v int32) int32 { return max(v, -v) }

// cursorImage draws a pointer on black and on white: the difference gives its
// transparency, whatever kind it is (colour, with alpha, or black and white).
func cursorImage(h uintptr) (img *image.NRGBA, hotX, hotY int) {
	var ii iconInfo
	if r, _, _ := pGetIconInfo.Call(h, uintptr(unsafe.Pointer(&ii))); r == 0 {
		return nil, 0, 0
	}
	var bm struct {
		Type, W, H, Stride int32
		Planes, Bits       uint16
		_                  uint32
		Data               uintptr
	}
	src := ii.Color
	if src == 0 {
		src = ii.Mask
	}
	pGetObjectW.Call(src, unsafe.Sizeof(bm), uintptr(unsafe.Pointer(&bm)))
	for _, o := range []uintptr{ii.Mask, ii.Color} {
		if o != 0 {
			pDeleteObject.Call(o)
		}
	}
	w, ht := int(bm.W), int(bm.H)
	if ii.Color == 0 {
		ht /= 2 // both masks, one above the other
	}
	if w <= 0 || ht <= 0 {
		return nil, 0, 0
	}
	hotX, hotY = int(ii.HotspotX), int(ii.HotspotY)
	if big := max(w, ht); big > cursorMax { // Windows' large pointers; browsers refuse more
		w, ht, hotX, hotY = max(w*cursorMax/big, 1), max(ht*cursorMax/big, 1), hotX*cursorMax/big, hotY*cursorMax/big
	}

	dc, _, _ := pCreateCompatibleDC.Call(0)
	if dc == 0 {
		return nil, 0, 0
	}
	defer pDeleteDC.Call(dc)
	bi := bitmapInfoHeader{Width: int32(w), Height: -int32(ht), Planes: 1, BitCount: 32, Compression: biRGB}
	bi.Size = uint32(unsafe.Sizeof(bi))
	var bits uintptr
	bmp, _, _ := pCreateDIBSection.Call(dc, uintptr(unsafe.Pointer(&bi)), dibRGBColors, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 || bits == 0 {
		return nil, 0, 0
	}
	defer pDeleteObject.Call(bmp)
	old, _, _ := pSelectObject.Call(dc, bmp)
	defer pSelectObject.Call(dc, old)
	pix := unsafe.Slice((*byte)(uptr(bits)), w*ht*4)
	draw := func(bg byte) []byte {
		for i := range pix {
			pix[i] = bg
		}
		pDrawIconEx.Call(dc, 0, 0, h, uintptr(w), uintptr(ht), 0, 0, diNormal)
		pGdiFlush.Call()
		return bytes.Clone(pix)
	}
	return cursorFromPair(draw(0), draw(255), w, ht), hotX, hotY
}

// cursorFromPair: b and w are the BGRA picture on black and on white.
func cursorFromPair(b, wh []byte, w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	var inverts []int
	for i := 0; i < w*h*4; i += 4 {
		d := int(wh[i+1]) - int(b[i+1])
		if d < 0 { // inverts what is under it (the text pointer): no such thing in a browser
			inverts = append(inverts, i)
			img.Pix[i+3] = 255
			continue
		}
		a := 255 - d
		img.Pix[i+3] = byte(a)
		if a > 0 {
			for c := range 3 {
				img.Pix[i+c] = byte(min(int(b[i+2-c])*255/a, 255))
			}
		}
	}
	for _, i := range inverts { // black with a white edge shows on any background
		x, y := i/4%w, i/4/w
		for dy := -1; dy <= 1; dy++ {
			for dx := -1; dx <= 1; dx++ {
				nx, ny := x+dx, y+dy
				if nx < 0 || ny < 0 || nx >= w || ny >= h {
					continue
				}
				if o := (ny*w + nx) * 4; img.Pix[o+3] == 0 {
					copy(img.Pix[o:], []byte{255, 255, 255, 255})
				}
			}
		}
	}
	return img
}
