package main

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"runtime"
	"sync"
	"time"
)

// Extra-sharp text. H.264 as every graphics chip makes it stores colours at half
// the resolution, so small coloured text and the coloured edges of ClearType
// blur, however many bits it gets. Tiles that suffer from it are sent once more
// when they have come to rest, without any loss (PNG), and the viewer lays them
// over the video; they are taken away the moment they change.

const (
	fineRestMax = 10 * time.Second       // a clock, a counter: they would flip between the two all the time
	fineRest    = 700 * time.Millisecond // longer than half a blink of a text cursor, whose tile stays video
	fineBatch   = 48                     // tiles at a time: the capture loop waits for them
	fineMaxTile = 7 << 10                // a larger one is a photo, where nobody sees the difference
	fineEdge    = 20                     // a pixel's colour is this far from what is stored for its 2x2 block
	fineBlocks  = 6                      // so many such blocks make a tile worth it
	flagFine    = 2                      // in the frame header: PNG tiles for the layer over the video
)

type fineLayer struct {
	w, h, cols, rows int
	moved            []time.Time     // when the tile changed last; zero = looked at since
	shown            []bool          // it lies over the viewer's video
	since            []time.Time     // ... since then
	rest             []time.Duration // how long it has to stay unchanged first
	seq              uint32
}

func newFineLayer(w, h int, now time.Time) *fineLayer {
	f := &fineLayer{w: w, h: h, cols: (w + tileSize - 1) / tileSize, rows: (h + tileSize - 1) / tileSize}
	n := f.cols * f.rows
	f.moved, f.shown, f.since, f.rest = make([]time.Time, n), make([]bool, n), make([]time.Time, n), make([]time.Duration, n)
	for i := range f.moved {
		f.moved[i], f.rest[i] = now, fineRest
	}
	return f
}

// changed notes where the screen changed and returns what the viewer has to take away.
func (f *fineLayer) changed(now time.Time, rects []rect) []rect {
	gone, any := make([]bool, len(f.shown)), false
	for _, r := range rects {
		for ty := max(r.Y, 0) / tileSize; ty < f.rows && ty*tileSize < r.Y+r.H; ty++ {
			for tx := max(r.X, 0) / tileSize; tx < f.cols && tx*tileSize < r.X+r.W; tx++ {
				i := ty*f.cols + tx
				f.moved[i] = now
				if f.shown[i] {
					f.shown[i], gone[i], any = false, true, true
					if now.Sub(f.since[i]) < 4*f.rest[i] { // it didn't stay for long
						f.rest[i] = min(2*f.rest[i], fineRestMax)
					} else {
						f.rest[i] = fineRest
					}
				}
			}
		}
	}
	if !any {
		return nil
	}
	return mergeTiles(gone, f.cols, f.rows, f.w, f.h)
}

// due lists up to n tiles that have come to rest.
func (f *fineLayer) due(now time.Time, n int) (tiles []int) {
	for i, t := range f.moved {
		if !t.IsZero() && now.Sub(t) >= f.rest[i] {
			if tiles = append(tiles, i); len(tiles) == n {
				break
			}
		}
	}
	return tiles
}

// frame packs those of the tiles that the video spoils; nil if there are none.
func (f *fineLayer) frame(now time.Time, pix []byte, tiles []int) []byte {
	pngs := make([][]byte, len(tiles))
	at := func(i int) rect {
		x, y := i%f.cols*tileSize, i/f.cols*tileSize
		return rect{x, y, min(tileSize, f.w-x), min(tileSize, f.h-y)}
	}
	var wg sync.WaitGroup
	workers := runtime.GOMAXPROCS(0)
	for k := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := k; n < len(tiles); n += workers {
				if r := at(tiles[n]); spoiled(pix, f.w, r) {
					pngs[n] = encodePNG(pix, f.w, r)
				}
			}
		}()
	}
	wg.Wait()
	var rects []rect
	var data [][]byte
	for n, i := range tiles {
		f.moved[i] = time.Time{}
		if p := pngs[n]; p != nil && len(p) <= fineMaxTile {
			f.shown[i], f.since[i] = true, now
			rects, data = append(rects, at(i)), append(data, p)
		}
	}
	if len(rects) == 0 {
		return nil
	}
	f.seq++
	b := packFrame(f.seq, false, f.w, f.h, rects, data)
	b[1] |= flagFine
	return b
}

// spoiled: does storing one colour per 2x2 pixels change this part of the BGRA picture visibly?
func spoiled(pix []byte, w int, r rect) bool {
	n := 0
	for y := r.Y; y+1 < r.Y+r.H; y += 2 {
		a, b := pix[(y*w+r.X)*4:], pix[((y+1)*w+r.X)*4:]
		for x := 0; x+1 < r.W; x += 2 {
			// blue and red without the brightness, twice their value
			cb := func(p []byte) int { return 2*int(p[0]) - int(p[1]) - int(p[2]) }
			cr := func(p []byte) int { return 2*int(p[2]) - int(p[1]) - int(p[0]) }
			p := [4][]byte{a[x*4 : x*4+4], a[x*4+4 : x*4+8], b[x*4 : x*4+4], b[x*4+4 : x*4+8]}
			lowB, highB, lowR, highR := cb(p[0]), cb(p[0]), cr(p[0]), cr(p[0])
			for _, q := range p[1:] {
				lowB, highB = min(lowB, cb(q)), max(highB, cb(q))
				lowR, highR = min(lowR, cr(q)), max(highR, cr(q))
			}
			if max(highB-lowB, highR-lowR) > 4*fineEdge {
				if n++; n >= fineBlocks {
					return true
				}
			}
		}
	}
	return false
}

// sendFine tells the viewer which tiles changed and sends more that came to
// rest, when the link has room. False means the connection is gone.
func (ss *session) sendFine(f *fineLayer, v *videoState, capt *capturer, rects []rect) bool {
	now := time.Now()
	if gone := f.changed(now, rects); gone != nil {
		list := make([][4]int, len(gone))
		for i, r := range gone {
			list[i] = [4]int{r.X, r.Y, r.W, r.H}
		}
		ss.sendJSON(map[string]any{"t": "fine", "clear": list})
	}
	sharpening := v.settle > 0 || (v.qp.rough > 0 && now.Sub(v.qp.moved) >= qpRest) // the video first
	if v.enc == nil || v.key || sharpening || ss.inFlight.Load() > 0 || !v.queue.ready(now, v.est) {
		return true
	}
	est := v.est
	if est <= 0 {
		est = videoStartBitrate
	}
	due := f.due(now, clampInt(est/8/10/2048, 4, fineBatch)) // a tenth of a second, at 2 KB a tile
	if len(due) == 0 {
		return true
	}
	pix, err := capt.pixels()
	if err != nil {
		return true
	}
	b := f.frame(now, pix, due)
	if b == nil {
		return true
	}
	v.queue.add(len(b))
	ss.inFlight.Add(1)
	ctx, cancel := context.WithTimeout(ss.ctx, 15*time.Second)
	defer cancel()
	return ss.tr.SendFrame(ctx, b) == nil
}

var fastPNG = png.Encoder{CompressionLevel: png.BestSpeed, BufferPool: &pngBuffers{}} // each would allocate over 1 MB for a tile

type pngBuffers struct{ sync.Pool }

func (p *pngBuffers) Get() *png.EncoderBuffer  { b, _ := p.Pool.Get().(*png.EncoderBuffer); return b }
func (p *pngBuffers) Put(b *png.EncoderBuffer) { p.Pool.Put(b) }

func encodePNG(pix []byte, w int, r rect) []byte {
	img := image.NewRGBA(image.Rect(0, 0, r.W, r.H))
	for y := 0; y < r.H; y++ {
		src := pix[((r.Y+y)*w+r.X)*4:]
		dst := img.Pix[y*img.Stride : y*img.Stride+r.W*4]
		for i := 0; i < len(dst); i += 4 {
			dst[i], dst[i+1], dst[i+2], dst[i+3] = src[i+2], src[i+1], src[i], 255
		}
	}
	var buf bytes.Buffer
	if fastPNG.Encode(&buf, img) != nil {
		return nil
	}
	return buf.Bytes()
}
