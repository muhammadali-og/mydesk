package main

import (
	"bytes"
	"encoding/binary"
	"image/png"
	"math/rand"
	"testing"
	"time"
)

func TestFineLayer(t *testing.T) {
	const w, h = 300, 200 // the last tiles are cut off
	pix := bytes.Repeat([]byte{255, 255, 255, 255}, w*h)
	put := func(x, y int, b, g, r byte) { copy(pix[(y*w+x)*4:], []byte{b, g, r, 255}) }
	for y := 10; y < 50; y += 4 { // tile 0: thin red lines
		for x := 5; x < 60; x++ {
			put(x, y, 0, 0, 255)
		}
	}
	for y := 10; y < 50; y += 4 { // tile 1: black ones, which lose nothing
		for x := 70; x < 120; x++ {
			put(x, y, 0, 0, 0)
		}
	}
	for y := 0; y < 64; y++ { // tile 2: noise, too large
		for x := 128; x < 192; x++ {
			put(x, y, byte(rand.Int()), byte(rand.Int()), byte(rand.Int()))
		}
	}
	for y := 192; y < 200; y++ { // the last tile, 44 x 8
		for x := 256; x < 300; x += 2 {
			put(x, y, 255, 0, 0)
		}
	}
	t0 := time.Now()
	f := newFineLayer(w, h, t0)
	if len(f.due(t0.Add(fineRest/2), 99)) != 0 {
		t.Fatal("still moving")
	}
	due := f.due(t0.Add(fineRest), 99)
	if len(due) != 20 {
		t.Fatalf("%d tiles at rest, want all 20", len(due))
	}
	b := f.frame(t0, pix, due)
	if b[0] != frameTypeImage || b[1] != flagFine || binary.LittleEndian.Uint16(b[10:]) != 2 {
		t.Fatalf("header % x: want two tiles", b[:frameHeaderSize])
	}
	off, le := frameHeaderSize, binary.LittleEndian
	for i := 0; i < 2; i++ {
		x, y, tw, th, n := int(le.Uint16(b[off:])), int(le.Uint16(b[off+2:])), int(le.Uint16(b[off+4:])), int(le.Uint16(b[off+6:])), int(le.Uint32(b[off+8:]))
		if want := []rect{{0, 0, 64, 64}, {256, 192, 44, 8}}[i]; (rect{x, y, tw, th}) != want {
			t.Fatalf("tile %d is %v, want %v", i, rect{x, y, tw, th}, want)
		}
		img, err := png.Decode(bytes.NewReader(b[off+rectHeaderSize:][:n]))
		if err != nil {
			t.Fatal(err)
		}
		for py := 0; py < th; py++ {
			for px := 0; px < tw; px++ {
				r, g, bl, _ := img.At(px, py).RGBA()
				if p := pix[((y+py)*w+x+px)*4:]; byte(r>>8) != p[2] || byte(g>>8) != p[1] || byte(bl>>8) != p[0] {
					t.Fatalf("tile %d is not exact at %d,%d", i, px, py)
				}
			}
		}
		off += rectHeaderSize + n
	}
	if len(f.due(t0.Add(time.Hour), 99)) != 0 {
		t.Fatal("tiles are looked at once")
	}
	if gone := f.changed(t0, []rect{{70, 0, 40, 40}}); gone != nil {
		t.Fatalf("%v was never shown", gone)
	}
	if gone := f.changed(t0, []rect{{-5, 60, 20, 10}}); len(gone) != 1 || gone[0] != (rect{0, 0, 64, 64}) {
		t.Fatalf("gone: %v", gone)
	}
	if due := f.due(t0.Add(fineRest), 99); len(due) != 2 { // tile 1 and the one below 0; tile 0 was taken away at once
		t.Fatalf("%v at rest again", due)
	}
	if due := f.due(t0.Add(2*fineRest), 99); len(due) != 3 {
		t.Fatalf("%v at rest again", due)
	}
}

// A clock that counts the seconds must not flip between video and tile all the time.
func TestFineLayerLeavesClocksAlone(t *testing.T) {
	const w = 64
	pix := bytes.Repeat([]byte{255, 255, 255, 255}, w*w)
	for i := 0; i < len(pix); i += 4 * 3 {
		pix[i] = 0
	}
	now := time.Now()
	f, shown := newFineLayer(w, w, now), 0
	run := func(d, every time.Duration) {
		for end, last := now.Add(d), now; now.Before(end); now = now.Add(100 * time.Millisecond) {
			if now.Sub(last) >= every {
				f.changed(now, []rect{{0, 0, w, w}})
				last = now
			}
			if due := f.due(now, 9); len(due) > 0 && f.frame(now, pix, due) != nil {
				shown++
			}
		}
	}
	if run(time.Minute, time.Second); shown > 1 {
		t.Errorf("shown %d times in a minute", shown)
	}
	if run(20*time.Second, time.Hour); !f.shown[0] {
		t.Error("not shown when it stands still")
	}
}

func BenchmarkFineBatch(b *testing.B) {
	const w, h = 1920, 1080
	pix := bytes.Repeat([]byte{255, 255, 255, 255}, w*h)
	for i := 0; i < len(pix); i += 4 * 7 {
		pix[i] = 0
	}
	f := newFineLayer(w, h, time.Now())
	for b.Loop() {
		f.frame(time.Now(), pix, f.due(time.Now().Add(time.Hour), fineBatch))
		for i := range f.moved {
			f.moved[i] = time.Now()
		}
	}
}
