package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"runtime"
	"sync"
)

// The MyDesk "codec": the screen is split into tiles; only tiles whose
// pixels changed since the last frame are sent, merged into rectangles and
// JPEG-compressed in parallel. A keyframe (full screen) is sent when the
// client asks or when most of the screen changed.

const (
	tileSize          = 64
	keyframeThreshold = 0.45
	maxMergedHeight   = 256
	keyBandHeight     = 128
	frameTypeImage    = 1
	frameHeaderSize   = 12
	rectHeaderSize    = 12
)

type rect struct{ X, Y, W, H int }

type encoder struct {
	w, h int
	prev []byte // last sent BGRA frame
}

func newEncoder(w, h int) *encoder { return &encoder{w: w, h: h} }

// diff compares cur (BGRA, top-down, w*h*4) with the previous frame and
// returns the regions to send. It then records cur as the new previous frame.
func (e *encoder) diff(cur []byte, force bool) ([]rect, bool) {
	if len(cur) != e.w*e.h*4 {
		return nil, false
	}
	if e.prev == nil || force {
		e.prev = append(e.prev[:0], cur...)
		return bands(e.w, e.h), true
	}
	cols := (e.w + tileSize - 1) / tileSize
	rows := (e.h + tileSize - 1) / tileSize
	changed := make([]bool, cols*rows)
	n := 0
	stride := e.w * 4
	for ty := 0; ty < rows; ty++ {
		y0, y1 := ty*tileSize, min((ty+1)*tileSize, e.h)
		for tx := 0; tx < cols; tx++ {
			x0, x1 := tx*tileSize*4, min((tx+1)*tileSize, e.w)*4
			for y := y0; y < y1; y++ {
				off := y * stride
				if !bytes.Equal(cur[off+x0:off+x1], e.prev[off+x0:off+x1]) {
					changed[ty*cols+tx] = true
					n++
					break
				}
			}
		}
	}
	if n == 0 {
		return nil, false
	}
	copy(e.prev, cur)
	if float64(n) > keyframeThreshold*float64(cols*rows) {
		return bands(e.w, e.h), true
	}
	return mergeTiles(changed, cols, rows, e.w, e.h), false
}

// bands splits a full frame into horizontal strips so it can be encoded in
// parallel.
func bands(w, h int) []rect {
	var out []rect
	for y := 0; y < h; y += keyBandHeight {
		out = append(out, rect{0, y, w, min(keyBandHeight, h-y)})
	}
	return out
}

// mergeTiles joins horizontal runs of changed tiles, then stacks runs with
// identical x/width from consecutive tile rows.
func mergeTiles(changed []bool, cols, rows, w, h int) []rect {
	var out []rect
	open := map[[2]int]int{} // (x, w) -> index in out of a rect ending on the previous row
	for ty := 0; ty < rows; ty++ {
		next := map[[2]int]int{}
		y := ty * tileSize
		th := min(tileSize, h-y)
		for tx := 0; tx < cols; {
			if !changed[ty*cols+tx] {
				tx++
				continue
			}
			start := tx
			for tx < cols && changed[ty*cols+tx] {
				tx++
			}
			x := start * tileSize
			rw := min(tx*tileSize, w) - x
			key := [2]int{x, rw}
			if i, ok := open[key]; ok && out[i].H+th <= maxMergedHeight {
				out[i].H += th
				next[key] = i
			} else {
				out = append(out, rect{x, y, rw, th})
				next[key] = len(out) - 1
			}
		}
		open = next
	}
	return out
}

// encodeRects JPEG-encodes each rect of the BGRA frame in parallel.
func encodeRects(cur []byte, w int, rects []rect, quality int) ([][]byte, error) {
	out := make([][]byte, len(rects))
	errs := make([]error, len(rects))
	sem := make(chan struct{}, runtime.GOMAXPROCS(0))
	var wg sync.WaitGroup
	for i, r := range rects {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			out[i], errs[i] = encodeRect(cur, w, r, quality)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func encodeRect(cur []byte, w int, r rect, quality int) ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, r.W, r.H))
	for y := 0; y < r.H; y++ {
		src := cur[((r.Y+y)*w+r.X)*4 : ((r.Y+y)*w+r.X+r.W)*4]
		dst := img.Pix[y*img.Stride : y*img.Stride+r.W*4]
		for i := 0; i < len(src); i += 4 {
			dst[i], dst[i+1], dst[i+2], dst[i+3] = src[i+2], src[i+1], src[i], 255
		}
	}
	var buf bytes.Buffer
	buf.Grow(r.W * r.H / 4)
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// packFrame builds the binary frame message described in docs/PROTOCOL.md.
func packFrame(seq uint32, key bool, w, h int, rects []rect, jpegs [][]byte) []byte {
	size := frameHeaderSize
	for _, j := range jpegs {
		size += rectHeaderSize + len(j)
	}
	b := make([]byte, size)
	b[0] = frameTypeImage
	if key {
		b[1] = 1
	}
	le := binary.LittleEndian
	le.PutUint32(b[2:], seq)
	le.PutUint16(b[6:], uint16(w))
	le.PutUint16(b[8:], uint16(h))
	le.PutUint16(b[10:], uint16(len(rects)))
	off := frameHeaderSize
	for i, r := range rects {
		le.PutUint16(b[off:], uint16(r.X))
		le.PutUint16(b[off+2:], uint16(r.Y))
		le.PutUint16(b[off+4:], uint16(r.W))
		le.PutUint16(b[off+6:], uint16(r.H))
		le.PutUint32(b[off+8:], uint32(len(jpegs[i])))
		off += rectHeaderSize
		off += copy(b[off:], jpegs[i])
	}
	return b
}
