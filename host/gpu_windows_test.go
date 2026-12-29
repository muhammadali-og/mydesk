package main

import (
	"context"
	"io"
	"log"
	"math"
	"os"
	"slices"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// testGPU opens the first graphics chip with a video processor.
func testGPU(t *testing.T) *gpuDev {
	t.Helper()
	var fac comObj
	if hr, _, _ := pCreateDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidIDXGIFactory1)), uintptr(unsafe.Pointer(&fac))); failed(hr) {
		t.Skip("no DXGI here")
	}
	defer fac.release()
	for a := 0; ; a++ {
		var ad comObj
		if failed(fac.call(vFactoryEnumAdapters1, uintptr(a), uintptr(unsafe.Pointer(&ad)))) {
			t.Skip("no graphics chip with a video processor here")
		}
		g, err := openGPU(ad)
		ad.release()
		if err != nil {
			continue
		}
		if g.vdev != 0 && g.goodColours() == nil {
			t.Cleanup(g.close)
			return g
		}
		g.close()
	}
}

// screenTexture is a picture as the duplicated desktop has it.
func screenTexture(t *testing.T, g *gpuDev, pix []byte, w, h int) comObj {
	t.Helper()
	tex, err := g.texture(dxgiFormatBGRA, w, h, 0, pix, w*4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tex.release)
	return tex
}

func psnr(a, b []byte) float64 {
	sum := 0.0
	for i := range a {
		d := float64(a[i]) - float64(b[i])
		sum += d * d
	}
	return 10 * math.Log10(255*255/max(sum/float64(len(a)), 1e-9))
}

func TestGPUConvertMatchesCPU(t *testing.T) {
	g := testGPU(t)
	for _, s := range []struct{ w, h, outW, outH int }{
		{1366, 768, 1366, 768}, {801, 601, 801, 601}, {1920, 1080, 1807, 1017}, {1920, 1080, 480, 270},
	} {
		page := testPage(s.w, s.h)
		for i := range page {
			x, y := i/4%s.w, i/4/s.w
			if s.w != s.outW { // text depends too much on the filter
				page[i] = byte(min(x/8+y/9*(i%4)/3, 255))
			}
			if x < 12 || y < 12 || x >= s.w-12 || y >= s.h-12 { // nothing may be cut off
				page[i] = 0
			}
		}
		d := &dupl{g: g, w: s.w, h: s.h}
		defer func() { d.pic.release(); d.staging.release() }()
		if err := d.put(true, screenTexture(t, g, page, s.w, s.h)); err != nil {
			t.Fatal(err)
		}
		w, h := evenSize(s.outW, s.outH)
		p, err := newNV12Pool(g, w, h)
		if err != nil {
			t.Fatal(err)
		}
		defer p.close()
		if err := p.load(d.pic, s.w, s.h, s.outW, s.outH); err != nil {
			t.Fatal(err)
		}
		got, err := p.read()
		if err != nil {
			t.Fatal(err)
		}
		scaled, want := make([]byte, s.outW*s.outH*4), make([]byte, w*h*3/2)
		scaleBGRA(scaled, s.outW, s.outH, page, s.w, s.h, s.w*4)
		bgraToNV12(want, scaled, s.outW, s.outH, w, h)
		db := psnr(got[:w*h], want[:w*h])
		t.Logf("%+v: luma %.1f dB, colour %.1f dB from the CPU's", s, db, psnr(got[w*h:], want[w*h:]))
		least := 45.0
		if s.w != s.outW {
			least = 28 // another filter
		}
		if db < least {
			t.Errorf("%+v: %.1f dB", s, db)
		}
		for _, i := range []int{w * h / 2, w*h/2 + w - 1, w / 2, (h-1)*w + w/2, w*h - 1} {
			if got[i] > 60 {
				t.Errorf("%+v: border at %d,%d is %d, want black", s, i%w, i/w, got[i])
			}
		}
	}
}

func TestGPUEncodesAgainFiner(t *testing.T) {
	g := testGPU(t)
	const w, h, outW, outH = 1920, 1080, 1807, 1017
	enc, err := newH264Encoder(outW, outH, 60, 4_000_000, true, g)
	if err != nil || enc.gpu == nil {
		t.Skipf("no encoder for pictures on the graphics chip here: %v", err)
	}
	defer enc.Close()
	page := testPage(w, h*2)
	texs := []comObj{screenTexture(t, g, page[:w*h*4], w, h), screenTexture(t, g, page[w*100*4:][:w*h*4], w, h)}
	frame := func(pix []byte, key bool, qp int) int {
		t.Helper()
		au, err := enc.Encode(pix, outW, outH, key, 0, qp)
		if err != nil || len(au) == 0 {
			t.Fatalf("%d bytes, %v", len(au), err)
		}
		return len(au)
	}
	d := &dupl{g: g, w: w, h: h}
	defer func() { d.pic.release(); d.staging.release() }()
	results := make(chan int, 40)
	for i := range cap(results) { // capturing and encoding overlap
		if err := d.put(true, texs[i%2]); err != nil {
			t.Fatal(err)
		}
		if err := enc.load(d.pic, w, h, outW, outH); err != nil {
			t.Fatal(err)
		}
		if err := enc.Start(nil, outW, outH, i == 0, 0, 40, func(au []byte, err error) { results <- len(au) }); err != nil {
			t.Fatal(err)
		}
	}
	for i := range cap(results) {
		if n := <-results; n == 0 {
			t.Errorf("frame %d: %d bytes", i, n)
		}
	}
	if n := len(enc.gpu.slots); n < 2 || n > 3 {
		t.Errorf("%d textures used, want one or two being encoded and one to fill", n)
	}
	if enc.QP {
		if n, still := frame(nil, false, 24), frame(nil, false, 24); n < 20_000 || still > n/4 {
			t.Errorf("the picture again at a finer QP: %d bytes, and once more: %d", n, still)
		}
	}
	frame(make([]byte, outW*outH*4), false, 30) // from the CPU, as while GDI reads the screen
}

// videoSinkTest is a viewer that takes everything.
type videoSinkTest struct {
	transport
	aus chan []byte
}

func (s videoSinkTest) VideoFeedback() (bool, int) { return false, 50_000_000 }
func (s videoSinkTest) SendVideo(_ context.Context, au []byte) error {
	s.aus <- au
	return nil
}

func TestGPUFailureFallsBackToCPU(t *testing.T) {
	defer gpuH264After.Store(gpuH264After.Load())
	t.Run("no free texture", func(t *testing.T) {
		testGPUFailure(t, func(v *videoState) {
			for range nv12Slots { // an encoder that keeps every picture
				if s, err := v.enc.gpu.free(); err == nil {
					s.tex.call(vAddRef)
					t.Cleanup(s.tex.release)
				}
			}
		})
	})
	t.Run("encoder error", func(t *testing.T) {
		testGPUFailure(t, func(v *videoState) {
			for len(v.results) > 0 {
				<-v.results
			}
			v.results <- videoResult{err: errEncoderStuck}
		})
	})
}

func testGPUFailure(t *testing.T, fail func(*videoState)) {
	gpuH264After.Store(0)
	g := testGPU(t)
	const w, h = 1280, 720
	enc, err := newH264Encoder(w, h, 60, 4_000_000, false, g)
	if err != nil {
		t.Skipf("no H.264 encoder here: %v", err)
	}
	v := &videoState{enc: enc, key: true, results: make(chan videoResult, 4)}
	defer func() { v.enc.Close() }()
	if enc.gpu == nil {
		t.Skip("no encoder for pictures on the graphics chip here")
	}
	page := testPage(w, h)
	sink := videoSinkTest{aus: make(chan []byte, 9)}
	ss := &session{srv: &server{logger: log.New(io.Discard, "", 0)}, tr: sink, ctx: context.Background()}
	capt := &capturer{mon: Monitor{W: w, H: h}, outW: w, outH: h, onGPU: true,
		dd: &dupl{g: g, w: w, h: h, pic: screenTexture(t, g, page, w, h)}}
	send := func(pix []byte) {
		t.Helper()
		ss.sendVideo(v, capt, pix, []rect{{0, 0, w, h}}, streamSettings{Quality: 70, FPS: 60})
	}
	got := func() bool {
		select {
		case <-sink.aus:
			return true
		case <-time.After(2 * time.Second):
			return false
		}
	}
	if send(nil); !got() {
		t.Fatal("no picture")
	}
	fail(v)
	v.calm = time.Time{} // the pause after a new picture size is not what is tested
	start := time.Now()
	send(nil)
	if v.enc == enc || v.enc.gpu != nil {
		t.Fatal("the session still uses the failed path")
	}
	capt.onGPU = false // as next() does without capt.gpu
	if send(page); !got() {
		t.Fatal("no picture after the failure")
	}
	t.Logf("fell back in %v", time.Since(start))
	if e, err := newH264Encoder(w, h, 60, 4_000_000, false, g); err != nil || e.gpu != nil {
		t.Errorf("the failed path was tried again at once (%v)", err)
	} else {
		e.Close()
	}
}

// A viewer that sets its decoder up for a new size must not be flooded meanwhile.
func TestNewPictureSizeStartsCalmly(t *testing.T) {
	const w, h = 640, 360
	enc, err := newH264Encoder(w, h, 60, 4_000_000, false, nil)
	if err != nil {
		t.Skipf("no H.264 encoder here: %v", err)
	}
	defer enc.Close()
	v := &videoState{enc: enc, key: true, results: make(chan videoResult, 4)}
	ss := &session{srv: &server{logger: log.New(io.Discard, "", 0)}, tr: videoSinkTest{aus: make(chan []byte, 99)}, ctx: context.Background()}
	page, capt := testPage(w, h), &capturer{outW: w, outH: h}
	send := func() bool { // a picture that changed
		before := v.lastSent
		ss.sendVideo(v, capt, page, []rect{{0, 0, w, h}}, streamSettings{Quality: 70, FPS: 60})
		return v.lastSent != before
	}
	if !send() || send() {
		t.Fatal("want the key frame, then a pause")
	}
	v.lastSent = v.lastSent.Add(-videoCalmGap)
	if !send() {
		t.Fatal("nothing at all during the pause")
	}
	v.calm = time.Now()
	if !send() {
		t.Fatal("still paused afterwards")
	}
}

// The encoder must be the one of the chip that has the picture.
func TestGPUEncoderOfAnotherAdapter(t *testing.T) {
	g := *testGPU(t)
	if err := startMF(); err != nil || pMFTEnum2.Find() != nil {
		t.Skip("no Media Foundation, or an old one")
	}
	g.luid ^= 0x5555
	m := &mfEncoder{}
	if err := m.openHardware(&g); err == nil || m.mft != 0 {
		t.Errorf("an adapter that doesn't exist has an encoder (%v)", err)
	}
}

// The real screen on the graphics chip: the same picture as on the CPU, and no
// change outside the rects.
func TestCaptureOnGPU(t *testing.T) {
	setDPIAware()
	for _, scale := range []float64{1, 0.9417} {
		c, err := newCapturer(listMonitors()[0], scale)
		if err != nil {
			t.Skip(err)
		}
		defer c.close()
		if c.dd == nil || c.dd.g.vdev == 0 {
			t.Skip("no desktop duplication or video processor here")
		}
		c.hideCursor(true)
		for i := 0; i < 50 && !c.dd.have; i++ {
			c.next(20 * time.Millisecond)
		}
		if !c.dd.have {
			t.Skip("the screen did not change: no duplicated image")
		}
		cpu, err := c.grab()
		if err != nil {
			t.Fatal(err)
		}
		cpu = slices.Clone(cpu)
		c.gpu = c.dd.g
		pix, changed, err := c.next(0)
		if err != nil || pix != nil || !changed || !c.onGPU {
			t.Fatalf("not on the graphics chip: %d bytes, %v, %v", len(pix), changed, err)
		}
		got, err := c.pixels()
		if err != nil {
			t.Fatal(err)
		}
		if db := psnr(got, cpu); db < 25 { // the screen may have changed a little
			t.Errorf("scale %v: %.1f dB from the CPU's picture", scale, db)
		}
		tiles := newEncoder(c.outW, c.outH)
		tiles.diff(got, true)
		frames, all := 0, 0
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
			if _, changed, err = c.next(50 * time.Millisecond); err != nil || !c.onGPU {
				t.Fatalf("left the graphics chip: %v", err)
			}
			if !changed {
				continue
			}
			frames++
			rects := c.rects()
			if c.dd.changed == nil {
				all++
			}
			if got, err = c.pixels(); err != nil {
				t.Fatal(err)
			}
			prev := slices.Clone(tiles.prev)
			if found, _ := tiles.diff(got, false); len(found) == 0 {
				continue
			}
			for i := range got {
				if x, y := i/4%c.outW, i/4/c.outW; i%4 < 3 && got[i] != prev[i] &&
					!slices.ContainsFunc(rects, func(r rect) bool { return x >= r.X && y >= r.Y && x < r.X+r.W && y < r.Y+r.H }) {
					t.Fatalf("scale %v: a change at %d,%d is in none of %d rects", scale, x, y, len(rects))
				}
			}
		}
		t.Logf("scale %v: %d frames, %d without a list of changes", scale, frames, all)
		c.close()
	}
}

func TestOutRect(t *testing.T) {
	for _, c := range []struct {
		r            rect
		sw, sh, w, h int
		want         rect
	}{
		{rect{10, 20, 30, 40}, 1920, 1080, 1920, 1080, rect{10, 20, 30, 40}},
		{rect{0, 0, 1920, 1080}, 1920, 1080, 1807, 1017, rect{0, 0, 1807, 1017}},
		{rect{100, 100, 101, 1}, 1920, 1080, 960, 540, rect{46, 46, 59, 9}},
		{rect{1919, 1079, 1, 1}, 1920, 1080, 960, 540, rect{955, 535, 5, 5}},
		{rect{-10, 1075, 20, 50}, 1920, 1080, 1920, 1080, rect{0, 1075, 10, 5}},
	} {
		if got := outRect(c.r, c.sw, c.sh, c.w, c.h); got != c.want {
			t.Errorf("%v at %dx%d: %v, want %v", c.r, c.w, c.h, got, c.want)
		}
	}
}

// The two ways from the duplicated desktop to H.264, 1080p at up to 60 fps:
// MYDESK_VIDEO_BENCH=1 go test -run GPUAgainstCPU -v
func TestGPUAgainstCPU(t *testing.T) {
	if os.Getenv("MYDESK_VIDEO_BENCH") == "" {
		t.Skip("set MYDESK_VIDEO_BENCH=1")
	}
	g := testGPU(t)
	const w, h, fps, n = 1920, 1080, 60, 600
	page := testPage(w, h*2)
	var texs []comObj
	for i := range 16 {
		texs = append(texs, screenTexture(t, g, page[i*8*w*4:][:w*h*4], w, h))
	}
	cpuTime := func() time.Duration {
		var c, e, k, u syscall.Filetime
		p, _ := syscall.GetCurrentProcess()
		syscall.GetProcessTimes(p, &c, &e, &k, &u)
		return time.Duration(k.Nanoseconds() + u.Nanoseconds())
	}
	pTimeBeginPeriod.Call(1)
	defer pTimeEndPeriod.Call(1)
	for _, gpu := range []bool{false, true} {
		dev := g
		if !gpu {
			dev = nil
		}
		e, err := newH264Encoder(w, h, fps, 6_000_000, true, dev)
		if err != nil {
			t.Fatal(err)
		}
		if gpu && e.gpu == nil {
			t.Fatal("no encoder for pictures on the graphics chip")
		}
		d := &dupl{g: g, w: w, h: h}
		pix, diff := make([]byte, w*h*4), newEncoder(w, h)
		ms := make([]float64, 0, n)
		cpu, start := cpuTime(), time.Now()
		for i := range n {
			s := time.Now()
			if err = d.put(gpu, texs[i%16]); err != nil {
				t.Fatal(err)
			}
			if gpu {
				err = e.load(d.pic, w, h, w, h)
				if err == nil {
					_, err = e.Encode(nil, w, h, i == 0, 0, qpRef)
				}
			} else if err = d.read(d.staging, d.w, d.h, pix, w, h); err == nil {
				diff.diff(pix, false)
				_, err = e.Encode(pix, w, h, i == 0, 0, qpRef)
			}
			if err != nil {
				t.Fatal(err)
			}
			ms = append(ms, float64(time.Since(s).Microseconds())/1000)
			time.Sleep(time.Second/fps - time.Since(s))
		}
		wall := time.Since(start)
		used := cpuTime() - cpu
		slices.Sort(ms)
		sum := 0.0
		for _, v := range ms {
			sum += v
		}
		t.Logf("on the graphics chip %-5v  median %5.1f  avg %5.1f  p95 %5.1f  max %5.1f ms, %4.1f fps, %3.0f%% of a core, %4.1f ms CPU a frame", gpu,
			ms[n/2], sum/n, ms[n*95/100], ms[n-1], n/wall.Seconds(), 100*used.Seconds()/wall.Seconds(), 1000*used.Seconds()/n)
		e.Close()
		d.pic.release()
		d.staging.release()
	}
}
