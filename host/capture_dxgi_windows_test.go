package main

import (
	"testing"
	"time"
)

func TestScaleBGRA(t *testing.T) {
	// 4x2 picture with padded rows (pitch 20): halving averages each 2x2 block.
	src := make([]byte, 20*2)
	for y := 0; y < 2; y++ {
		for x := 0; x < 4; x++ {
			v := byte(0)
			if (x+y)%2 == 0 {
				v = 200
			}
			copy(src[y*20+x*4:], []byte{v, v, v, 255})
		}
	}
	dst := make([]byte, 2*1*4)
	scaleBGRA(dst, 2, 1, src, 4, 2, 20)
	for i := 0; i < len(dst); i += 4 {
		if dst[i] != 100 || dst[i+3] != 255 {
			t.Fatalf("pixel %d = %v, want gray 100", i/4, dst[i:i+4])
		}
	}
	// A flat picture stays flat at any scale.
	flat := make([]byte, 100*60*4)
	for i := range flat {
		flat[i] = 77
	}
	out := make([]byte, 75*45*4)
	scaleBGRA(out, 75, 45, flat, 100, 60, 400)
	for i, v := range out {
		if v != 77 {
			t.Fatalf("byte %d = %d, want 77", i, v)
		}
	}
}

// The duplicated screen must look like what GDI captures (same layout and
// colours), at full size and scaled. Skipped where duplication is unavailable.
func TestDesktopDuplicationMatchesGDI(t *testing.T) {
	setDPIAware()
	mon := listMonitors()[0]
	tries := 0
	for scales := []float64{1, 0.75}; len(scales) > 0; {
		scale := scales[0]
		scales = scales[1:]
		c, err := newCapturer(mon, scale)
		if err != nil {
			t.Fatal(err)
		}
		if c.dd == nil {
			c.close()
			t.Skip("desktop duplication unavailable here")
		}
		// Wait for the first real image; the screen must change once for it.
		for i := 0; i < 50 && !c.dd.have; i++ {
			if _, err := c.grab(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !c.dd.have {
			c.close()
			t.Skip("the screen did not change: no duplicated image to compare")
		}
		start := time.Now()
		const n = 20
		for i := 0; i < n; i++ {
			if _, err := c.grab(); err != nil {
				t.Fatal(err)
			}
		}
		perDD := time.Since(start) / n
		pix, err := c.grab()
		if err != nil {
			t.Fatal(err)
		}
		dx := append([]byte(nil), pix...)

		c.dd.close() // the same capturer through GDI
		c.dd, c.ddWorked = nil, false
		start = time.Now()
		gdi, err := c.grab()
		perGDI := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		var diff, cnt int
		for i := 0; i < len(gdi); i += 4 {
			for k := 0; k < 3; k++ { // alpha differs between the two
				d := int(gdi[i+k]) - int(dx[i+k])
				diff += max(d, -d)
			}
			cnt += 3
		}
		c.close()
		mean := float64(diff) / float64(cnt)
		t.Logf("scale %.2f %dx%d: duplication %v/frame, GDI %v; mean difference %.2f", scale, c.outW, c.outH, perDD, perGDI, mean)
		if mean > 6 {
			if tries++; tries < 6 { // someone is using this PC: the screen changed in between
				scales = append(scales, scale)
				continue
			}
			t.Fatalf("duplicated screen differs from GDI by %.2f per channel on average", mean)
		}
	}
}
