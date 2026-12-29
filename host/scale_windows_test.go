package main

import (
	"image"
	"image/draw"
	"image/png"
	"math"
	"os"
	"testing"
	"time"
)

func TestScaler(t *testing.T) {
	g := testGPU(t)
	for _, s := range []struct{ w, h, outW, outH int }{{1920, 1080, 1537, 865}, {1366, 768, 1200, 675}, {801, 601, 300, 225}} {
		page := testPage(s.w, s.h)
		d := &dupl{g: g, w: s.w, h: s.h, onGPU: true, have: true}
		defer d.close()
		defer func() { d.g.use() }() // close gives back what the test holds
		if err := d.put(true, screenTexture(t, g, page, s.w, s.h)); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, s.outW*s.outH*4)
		if err := d.pixels(got, s.outW, s.outH); err != nil || d.small == nil {
			t.Fatalf("not scaled on the graphics chip: %v", err)
		}
		fx, wx := lanczos(s.w, s.outW)
		fy, wy := lanczos(s.h, s.outH)
		worst := 0.0
		for i := 0; i < s.outW*s.outH; i += 97 { // here and there: it takes long this way
			x, y := i%s.outW, i/s.outW
			sum := 0.0
			for ky, a := range wy[y] {
				for kx, b := range wx[x] {
					px, py := clampInt(fx[x]+kx, 0, s.w-1), clampInt(fy[y]+ky, 0, s.h-1)
					sum += a * b * float64(page[(py*s.w+px)*4+1])
				}
			}
			worst = max(worst, math.Abs(min(max(sum, 0), 255)-float64(got[i*4+1])))
		}
		if worst > 2 {
			t.Errorf("%+v: off by %.1f", s, worst)
		}
		start := time.Now()
		for range 50 {
			d.small.run()
		}
		if err := d.pixels(got, s.outW, s.outH); err != nil { // waits for all of it
			t.Fatal(err)
		}
		t.Logf("%+v: %v a picture", s, time.Since(start)/50)
	}
	if dir := os.Getenv("MYDESK_SCALE_DIR"); dir != "" { // src.png -> new.png, to look at
		f, _ := os.Open(dir + "/src.png")
		im, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		w, h := im.Bounds().Dx(), im.Bounds().Dy()
		in := image.NewRGBA(im.Bounds())
		draw.Draw(in, in.Bounds(), im, image.Point{}, draw.Src)
		d := &dupl{g: g.use(), w: w, h: h, onGPU: true, have: true}
		defer d.close()
		d.put(true, screenTexture(t, g, in.Pix, w, h))
		out := image.NewRGBA(image.Rect(0, 0, w*8/10, h*8/10))
		if err := d.pixels(out.Pix, w*8/10, h*8/10); err != nil {
			t.Fatal(err)
		}
		o, _ := os.Create(dir + "/new.png")
		png.Encode(o, out)
		o.Close()
	}
}
