//go:build windows

package main

import (
	"bytes"
	"testing"
	"time"
)

// nalTypes lists the NAL unit types of an Annex B access unit.
func nalTypes(au []byte) []int {
	var out []int
	for i := 0; i+3 < len(au); i++ {
		if au[i] == 0 && au[i+1] == 0 && (au[i+2] == 1 || (au[i+2] == 0 && au[i+3] == 1)) {
			j := i + 3
			if au[i+2] == 0 {
				j++
			}
			if j < len(au) {
				out = append(out, int(au[j]&0x1f))
			}
			i = j
		}
	}
	return out
}

func hasNAL(types []int, t int) bool {
	for _, x := range types {
		if x == t {
			return true
		}
	}
	return false
}

func TestH264EncoderKeyFrames(t *testing.T) {
	t.Run("graphics chip", func(t *testing.T) { testH264Encoder(t, true) })
	t.Run("software", func(t *testing.T) { testH264Encoder(t, false) })
}

func testH264Encoder(t *testing.T, hw bool) {
	was := hwH264After.Load()
	defer hwH264After.Store(was)
	hwH264After.Store(0)
	if !hw {
		noHardwareH264()
	}
	const w, h = 1366, 767 // odd height: padded to even
	enc, err := newH264Encoder(w, h, 30, 2_000_000, false, nil)
	if err != nil {
		t.Skipf("no Media Foundation H.264 encoder here: %v", err)
	}
	defer enc.Close()
	if enc.HW != hw {
		t.Skip("no graphics chip encoder here")
	}
	if enc.W != 1366 || enc.H != 768 {
		t.Fatalf("encoded size %dx%d", enc.W, enc.H)
	}
	pix := make([]byte, w*h*4)
	var aus [][]byte
	start := time.Now()
	for f := 0; f < 12; f++ {
		for y := 0; y < h; y++ { // a moving gradient
			for x := 0; x < w; x++ {
				i := (y*w + x) * 4
				pix[i], pix[i+1], pix[i+2], pix[i+3] = byte(x+f*7), byte(y), byte(x^y), 255
			}
		}
		au, err := enc.Encode(pix, w, h, f == 0 || f == 8, 0, qpRef)
		if err != nil {
			t.Fatalf("frame %d: %v", f, err)
		}
		aus = append(aus, au)
	}
	t.Logf("12 frames %dx%d in %v", w, h, time.Since(start))
	var first []byte
	for _, au := range aus {
		if len(au) > 0 {
			first = au
			break
		}
	}
	types := nalTypes(first)
	if !hasNAL(types, 7) || !hasNAL(types, 8) || !hasNAL(types, 5) {
		t.Fatalf("first access unit NAL types %v, want SPS(7) PPS(8) IDR(5)", types)
	}
	keys := 0
	for i, au := range aus[1:] {
		if hasNAL(nalTypes(au), 5) {
			keys++
			if i+1 < 8 {
				t.Errorf("unexpected key frame at %d", i+1)
			}
		}
	}
	if keys == 0 {
		t.Errorf("forced key frame missing")
	}
	// The encoder outputs one access unit per input frame (low latency mode).
	for i, au := range aus {
		if len(au) == 0 {
			t.Errorf("frame %d produced no output", i)
		}
	}
}

func TestBGRAToNV12(t *testing.T) {
	// 3x3 white source, padded to 4x4.
	src := make([]byte, 3*3*4)
	for i := range src {
		src[i] = 255
	}
	dst := make([]byte, 4*4*3/2)
	bgraToNV12(dst, src, 3, 3, 4, 4)
	for i := 0; i < 16; i++ {
		if dst[i] != 235 {
			t.Fatalf("Y[%d]=%d, want 235", i, dst[i])
		}
	}
	for i := 16; i < len(dst); i++ {
		if dst[i] < 127 || dst[i] > 129 {
			t.Fatalf("UV[%d]=%d, want ~128", i-16, dst[i])
		}
	}
	// pure red as BT.709 has it (BT.601 would be 82, 90, 240)
	bgraToNV12(dst, bytes.Repeat([]byte{0, 0, 255, 255}, 16), 4, 4, 4, 4)
	if y, u, v := dst[0], dst[16], dst[17]; y != 63 || u != 102 || v != 240 {
		t.Errorf("red = %d %d %d, want 63 102 240", y, u, v)
	}
}

func TestWithoutFiller(t *testing.T) {
	filler := "\x00\x00\x00\x01\x0c\xff\xff\xff\x80"
	sps, idr, more := "\x00\x00\x00\x01\x67abc", "\x00\x00\x01\x65de\x00\x03f", "\x00\x00\x00\x01\x41xyz"
	for in, want := range map[string]string{
		"": "", "abc": "abc", sps + idr: sps + idr, sps + idr + filler: sps + idr,
		filler + sps + idr: sps + idr, sps + filler + idr + filler + filler + more: sps + idr + more, filler: "",
	} {
		if got := string(withoutFiller([]byte(in))); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
