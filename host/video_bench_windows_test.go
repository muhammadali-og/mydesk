package main

import (
	"fmt"
	"os"
	"slices"
	"testing"
	"time"
)

// Where a frame's time goes, for a 1080p page being scrolled:
// MYDESK_VIDEO_BENCH=1 go test -run VideoPipelineTimes -v
func TestVideoPipelineTimes(t *testing.T) {
	if os.Getenv("MYDESK_VIDEO_BENCH") == "" {
		t.Skip("set MYDESK_VIDEO_BENCH=1")
	}
	const w, h = 1920, 1080
	page := testPage(w, h*3)
	stat := func(name string, d []float64) string {
		slices.Sort(d)
		sum := 0.0
		for _, v := range d {
			sum += v
		}
		return fmt.Sprintf("%-8s avg %6.1f  p95 %6.1f  max %6.1f", name, sum/float64(len(d)), d[len(d)*95/100], d[len(d)-1])
	}
	if mons := listMonitors(); len(mons) > 0 {
		c, err := newCapturer(mons[0], 1)
		if err == nil {
			var ms []float64
			for i := 0; i < 60; i++ {
				s := time.Now()
				c.grab()
				ms = append(ms, float64(time.Since(s).Microseconds())/1000)
			}
			t.Log(c.method(), c.outW, c.outH, stat("grab ms", ms))
			c.close()
		}
	}
	for _, fps := range []int{30, 60} {
		e, err := newH264Encoder(w, h, fps, 6_000_000, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		enc := newEncoder(w, h)
		var diff, code, kb []float64
		var keys []int
		for i := 0; i < fps*12; i++ {
			pix := page[(i*8%(h*2))*w*4:][:w*h*4]
			s := time.Now()
			enc.diff(pix, false)
			diff = append(diff, float64(time.Since(s).Microseconds())/1000)
			s = time.Now()
			au, err := e.Encode(pix, w, h, i == 0, 6_000_000, qpRef)
			if err != nil {
				t.Fatal(err)
			}
			code = append(code, float64(time.Since(s).Microseconds())/1000)
			kb = append(kb, float64(len(au))/1024)
			for _, n := range nalTypes(au) {
				if n == 5 {
					keys = append(keys, i)
					break
				}
			}
		}
		e.Close()
		t.Logf("%d fps\n  %s\n  %s\n  %s\n  key frames at %v", fps, stat("diff ms", diff), stat("H264 ms", code), stat("size KB", kb), keys)
	}
}

// testPage is a picture with text-like detail.
func testPage(w, h int) []byte {
	p := make([]byte, w*h*4)
	seed := uint32(1)
	for i := range p {
		p[i] = 245
	}
	for y := 0; y < h; y += 22 {
		for x := 40; x < w-200; x += 9 {
			seed = seed*1664525 + 1013904223
			if seed>>28 == 0 {
				continue
			}
			for dy := 0; dy < 13 && y+dy < h; dy++ {
				for dx := 0; dx < 7; dx++ {
					if seed>>(uint(dx*3+dy)%31)&1 != 0 {
						o := ((y+dy)*w + x + dx) * 4
						p[o], p[o+1], p[o+2] = 40, 40, 50
					}
				}
			}
		}
	}
	return p
}
