package main

// Screen capture through DXGI Desktop Duplication: the compositor hands the
// desktop over as a GPU texture, far cheaper than GDI's BitBlt from the
// screen DC (45 ms -> a few ms per 1080p frame). GDI stays the fallback:
// rotated screens, basic display drivers, the secure desktop, or any error.

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	d3d11dll            = syscall.NewLazyDLL("d3d11.dll")
	dxgidll             = syscall.NewLazyDLL("dxgi.dll")
	pD3D11CreateDevice  = d3d11dll.NewProc("D3D11CreateDevice")
	pCreateDXGIFactory1 = dxgidll.NewProc("CreateDXGIFactory1")

	iidIDXGIFactory1   = mustGUID("{770aae78-f26f-4dba-a829-253c83d1b387}")
	iidIDXGIOutput1    = mustGUID("{00cddea8-939b-4b83-a340-a685226666cc}")
	iidID3D11Texture2D = mustGUID("{6f15aaf2-d208-4e89-9ab4-489535d34f9c}")
)

// Vtable slots (IUnknown's three included), checked against dxgi.h,
// dxgi1_2.h and d3d11.h.
const (
	vFactoryEnumAdapters1 = 12
	vAdapterEnumOutputs   = 7
	vOutputGetDesc        = 7
	vOutputDuplicate      = 22 // IDXGIOutput1::DuplicateOutput
	vDuplGetDesc          = 7
	vDuplAcquireNextFrame = 8
	vDuplDirtyRects       = 9
	vDuplMoveRects        = 10
	vDuplReleaseFrame     = 14
	vDevCreateTexture2D   = 5
	vCtxMap               = 14
	vCtxUnmap             = 15
	vCtxCopyResource      = 47
	vTexGetDesc           = 10

	dxgiErrWaitTimeout = 0x887A0027
	dxgiFormatBGRA     = 87 // DXGI_FORMAT_B8G8R8A8_UNORM
)

type dxgiOutputDesc struct {
	DeviceName               [32]uint16
	Left, Top, Right, Bottom int32
	Attached                 int32
	Rotation                 uint32
	Monitor                  uintptr
}

type dxgiDuplDesc struct {
	Width, Height, RefreshNum, RefreshDen, Format, Scanline, Scaling uint32
	Rotation                                                         uint32
	InSystemMemory                                                   int32
}

type dxgiFrameInfo struct {
	LastPresentTime, LastMouseUpdateTime int64
	AccumulatedFrames                    uint32
	RectsCoalesced, ProtectedMasked      int32
	PointerX, PointerY, PointerVisible   int32
	MetadataSize, PointerShapeSize       uint32
}

type texture2DDesc struct {
	Width, Height, MipLevels, ArraySize, Format uint32
	SampleCount, SampleQuality                  uint32
	Usage, BindFlags, CPUAccessFlags, MiscFlags uint32
}

type mappedSubresource struct {
	Data                 uintptr
	RowPitch, DepthPitch uint32
}

// dupl duplicates one monitor. Used from one goroutine.
type dupl struct {
	g       *gpuDev
	dd      comObj  // IDXGIOutputDuplication
	staging comObj  // CPU-readable copy of the last desktop image...
	pic     comObj  // ... or this one, that stays on the graphics chip
	onGPU   bool    // which of the two is the last
	small   *scaler // pic in the size of the viewer's window...
	smallOK bool    // ... is up to date
	smallNo bool    // it can't be done here
	copied  comObj  // CPU-readable copy of it
	have    bool    // it is a real image (the first frame is often black)
	w, h    int
	tick    time.Duration // from one picture of the screen to the next; 0 = not known
	present time.Duration // when the last image came on the screen (screenClock)
	shown   int           // images the screen had, also those that were skipped, since someone set it to 0
	changed []rect        // onGPU: what the last frame changed, in screen pixels; nil = everything
	meta    []byte

	ptrDrawn bool // Windows gives no pointer apart from the image: hidden, or (window drags) drawn into it
}

var (
	pQueryPerformanceCounter   = kernel32.NewProc("QueryPerformanceCounter")
	pQueryPerformanceFrequency = kernel32.NewProc("QueryPerformanceFrequency")

	clockRate = sync.OnceValue(func() (f int64) {
		pQueryPerformanceFrequency.Call(uintptr(unsafe.Pointer(&f)))
		return max(f, 1)
	})
)

func clockTime(ticks int64) time.Duration {
	f := clockRate()
	return time.Duration(ticks/f)*time.Second + time.Duration(ticks%f)*time.Second/time.Duration(f)
}

// screenClock is the time on the clock that Windows stamps the screen's pictures with.
func screenClock() time.Duration {
	var c int64
	pQueryPerformanceCounter.Call(uintptr(unsafe.Pointer(&c)))
	return clockTime(c)
}

// errNoDesktopFrame: no image yet; read this one through GDI.
var errNoDesktopFrame = errors.New("desktop duplication: no image yet")

// newDupl duplicates the monitor on the adapter that drives it (a hybrid-GPU
// laptop has two adapters).
func newDupl(mon Monitor) (*dupl, error) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		return nil, errors.New("desktop duplication: 64-bit only")
	}
	if err := pCreateDXGIFactory1.Find(); err != nil {
		return nil, err
	}
	var fac comObj
	if hr, _, _ := pCreateDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidIDXGIFactory1)), uintptr(unsafe.Pointer(&fac))); failed(hr) {
		return nil, hrErr("CreateDXGIFactory1", hr)
	}
	defer fac.release()
	for a := 0; ; a++ {
		var ad comObj
		if failed(fac.call(vFactoryEnumAdapters1, uintptr(a), uintptr(unsafe.Pointer(&ad)))) {
			return nil, errors.New("desktop duplication: no output for this monitor")
		}
		for o := 0; ; o++ {
			var out comObj
			if failed(ad.call(vAdapterEnumOutputs, uintptr(o), uintptr(unsafe.Pointer(&out)))) {
				break
			}
			var od dxgiOutputDesc
			out.call(vOutputGetDesc, uintptr(unsafe.Pointer(&od)))
			if int(od.Left) == mon.X && int(od.Top) == mon.Y && int(od.Right-od.Left) == mon.W && int(od.Bottom-od.Top) == mon.H {
				d, err := duplicate(ad, out, mon)
				out.release()
				ad.release()
				return d, err
			}
			out.release()
		}
		ad.release()
	}
}

func duplicate(ad, out comObj, mon Monitor) (_ *dupl, err error) {
	d := &dupl{w: mon.W, h: mon.H}
	defer func() {
		if err != nil {
			d.close()
		}
	}()
	if d.g, err = openGPU(ad); err != nil {
		return nil, err
	}
	var o1 comObj
	if hr := out.call(vQueryInterface, uintptr(unsafe.Pointer(&iidIDXGIOutput1)), uintptr(unsafe.Pointer(&o1))); failed(hr) {
		return nil, hrErr("IDXGIOutput1", hr)
	}
	defer o1.release()
	if hr := o1.call(vOutputDuplicate, uintptr(d.g.dev), uintptr(unsafe.Pointer(&d.dd))); failed(hr) {
		return nil, hrErr("DuplicateOutput", hr)
	}
	var dd dxgiDuplDesc
	d.dd.call(vDuplGetDesc, uintptr(unsafe.Pointer(&dd)))
	if dd.RefreshNum > 0 {
		d.tick = time.Second * time.Duration(dd.RefreshDen) / time.Duration(dd.RefreshNum)
	}
	if dd.Rotation > 1 { // the texture would be unrotated
		return nil, errors.New("desktop duplication: rotated screen")
	}
	if int(dd.Width) != mon.W || int(dd.Height) != mon.H {
		return nil, fmt.Errorf("desktop duplication: %dx%d, monitor is %dx%d", dd.Width, dd.Height, mon.W, mon.H)
	}
	return d, nil
}

// frame waits up to wait for the desktop to change and writes it into dst
// (dw x dh BGRA), scaled when the sizes differ; with dst nil it stays on the
// graphics chip (pic, changed). When nothing changed, dst is
// left alone if it is current (holds the last image), else filled again; with
// noCursor a pointer that moves is no change. Until
// the first real image arrives (a still screen sends none) it returns
// errNoDesktopFrame.
func (d *dupl) frame(dst []byte, dw, dh int, wait time.Duration, current, noCursor bool) (changed bool, err error) {
	if err := d.hold(dst == nil); err != nil {
		return false, err
	}
	d.changed = nil
	var fi dxgiFrameInfo
	var res comObj
	hr := d.acquire(wait, &fi, &res)
	switch {
	case uint32(hr) == dxgiErrWaitTimeout: // nothing new
		if d.have && current {
			return false, nil
		}
	case failed(hr):
		return false, hrErr("AcquireNextFrame", hr) // e.g. access lost: mode change, desktop switch
	default:
		if fi.LastMouseUpdateTime != 0 {
			d.ptrDrawn = fi.PointerVisible == 0
		}
		if fi.LastPresentTime != 0 { // else only the pointer moved
			d.present = clockTime(fi.LastPresentTime)
			d.shown += max(1, int(fi.AccumulatedFrames))
			d.smallOK = false
			if err = d.take(res); err == nil {
				if d.onGPU && d.have && current {
					d.changed = d.changes(int(fi.MetadataSize))
				}
				d.have = true
			}
		}
		res.release()
		d.dd.call(vDuplReleaseFrame)
		if err != nil {
			return false, err
		}
		if fi.LastPresentTime == 0 && noCursor && d.have && current {
			return false, nil
		}
	}
	if !d.have {
		return false, errNoDesktopFrame
	}
	if dst == nil {
		return true, nil
	}
	return true, d.read(d.staging, d.w, d.h, dst, dw, dh)
}

// acquire waits for the next frame, but not inside the call while a picture is
// being encoded: it holds the device's lock all the time, and the encoder would
// stand still until the screen changes.
func (d *dupl) acquire(wait time.Duration, fi *dxgiFrameInfo, res *comObj) uintptr {
	for start := time.Now(); ; time.Sleep(time.Millisecond) {
		left, busy := max(wait-time.Since(start), 0), d.g.encoding.Load() > 0
		if busy {
			left = min(left, time.Millisecond-1) // 0 ms
		}
		hr := d.dd.call(vDuplAcquireNextFrame, uintptr(left.Milliseconds()), uintptr(unsafe.Pointer(fi)), uintptr(unsafe.Pointer(res)))
		if uint32(hr) != dxgiErrWaitTimeout || !busy || time.Since(start) >= wait {
			return hr
		}
	}
}

// changes lists what the frame just acquired changed; nil when it can't tell.
func (d *dupl) changes(size int) []rect {
	if size <= 0 {
		return nil
	}
	if len(d.meta) < size {
		d.meta = make([]byte, size)
	}
	var out []rect
	add := func(l, t, r, b int32) { out = append(out, rect{int(l), int(t), int(r - l), int(b - t)}) }
	var n uint32
	if failed(d.dd.call(vDuplMoveRects, uintptr(size), uintptr(unsafe.Pointer(&d.meta[0])), uintptr(unsafe.Pointer(&n)))) {
		return nil
	}
	for _, m := range unsafe.Slice((*[6]int32)(unsafe.Pointer(&d.meta[0])), n/24) { // DXGI_OUTDUPL_MOVE_RECT
		add(m[2], m[3], m[4], m[5])
		add(m[0], m[1], m[0]+m[4]-m[2], m[1]+m[5]-m[3])
	}
	if failed(d.dd.call(vDuplDirtyRects, uintptr(size), uintptr(unsafe.Pointer(&d.meta[0])), uintptr(unsafe.Pointer(&n)))) {
		return nil
	}
	for _, r := range unsafe.Slice((*[4]int32)(unsafe.Pointer(&d.meta[0])), n/16) {
		add(r[0], r[1], r[2], r[3])
	}
	return out
}

// take copies the desktop texture into the one that holds the last image.
func (d *dupl) take(res comObj) error {
	var tex comObj
	if hr := res.call(vQueryInterface, uintptr(unsafe.Pointer(&iidID3D11Texture2D)), uintptr(unsafe.Pointer(&tex))); failed(hr) {
		return hrErr("ID3D11Texture2D", hr)
	}
	defer tex.release()
	var td texture2DDesc
	tex.call(vTexGetDesc, uintptr(unsafe.Pointer(&td)))
	if td.Format != dxgiFormatBGRA || int(td.Width) != d.w || int(td.Height) != d.h {
		return fmt.Errorf("desktop duplication: texture %dx%d format %d", td.Width, td.Height, td.Format)
	}
	return d.put(d.onGPU, tex)
}

// put copies src into pic (gpu) or staging. Both have an even size: the extra
// column and row of an odd screen repeat the last ones.
func (d *dupl) put(gpu bool, src comObj) (err error) {
	dst, usage := &d.staging, uint32(d3dUsageStaging)
	if gpu {
		dst, usage = &d.pic, 0
	}
	if *dst == 0 {
		w, h := evenSize(d.w, d.h)
		if *dst, err = d.g.texture(dxgiFormatBGRA, w, h, usage, nil, 0); err != nil {
			return err
		}
	}
	for y := 0; y <= d.h&1; y++ {
		for x := 0; x <= d.w&1; x++ {
			box := [6]uint32{uint32(x * (d.w - 1)), uint32(y * (d.h - 1)), 0, uint32(d.w), uint32(d.h), 1}
			d.g.ctx.call(vCtxCopyRegion, uintptr(*dst), 0, uintptr(x*d.w), uintptr(y*d.h), 0, uintptr(src), 0, uintptr(unsafe.Pointer(&box)))
		}
	}
	return nil
}

// picture is the last image (onGPU) as a w x h one, if it can be scaled well
// here, else as it is: sw x sh of the texture are in use.
func (d *dupl) picture(w, h int) (tex comObj, sw, sh int) {
	if w == d.w && h == d.h || d.smallNo {
		return d.pic, d.w, d.h
	}
	if d.small == nil || d.small.w != w || d.small.h != h {
		d.dropSmall()
		var err error
		if d.small, err = newScaler(d.g, d.pic, d.w, d.h, w, h); err != nil {
			d.smallNo = true
			return d.pic, d.w, d.h
		}
	}
	if !d.smallOK {
		d.small.run()
		d.smallOK = true
	}
	return d.small.out, w, h
}

func (d *dupl) dropSmall() {
	if d.small != nil {
		d.small.close()
	}
	d.copied.release()
	d.small, d.smallOK, d.copied = nil, false, 0
}

// pixels copies the last image (onGPU) to the CPU, exactly as the encoder gets it.
func (d *dupl) pixels(dst []byte, w, h int) error {
	tex, _, _ := d.picture(w, h)
	if tex == d.pic {
		if err := d.put(false, d.pic); err != nil {
			return err
		}
		return d.read(d.staging, d.w, d.h, dst, w, h)
	}
	if d.copied == 0 {
		ew, eh := evenSize(w, h)
		var err error
		if d.copied, err = d.g.texture(dxgiFormatBGRA, ew, eh, d3dUsageStaging, nil, 0); err != nil {
			return err
		}
	}
	d.g.ctx.call(vCtxCopyResource, uintptr(d.copied), uintptr(tex))
	return d.read(d.copied, w, h, dst, w, h)
}

// hold moves the last image to where the next ones go.
func (d *dupl) hold(gpu bool) error {
	if gpu == d.onGPU {
		return nil
	}
	d.onGPU, d.smallOK = gpu, false
	if !d.have {
		return nil
	}
	if gpu {
		return d.put(true, d.staging)
	}
	return d.put(false, d.pic)
}

// read copies sw x sh pixels of a texture that the CPU can read to dst, scaled to dw x dh.
func (d *dupl) read(tex comObj, sw, sh int, dst []byte, dw, dh int) error {
	var m mappedSubresource
	if hr := d.g.ctx.call(vCtxMap, uintptr(tex), 0, 1, 0, uintptr(unsafe.Pointer(&m))); failed(hr) { // D3D11_MAP_READ
		return hrErr("Map", hr)
	}
	defer d.g.ctx.call(vCtxUnmap, uintptr(tex), 0)
	pitch := int(m.RowPitch)
	src := unsafe.Slice((*byte)(uptr(m.Data)), pitch*(sh-1)+sw*4)
	if dw == sw && dh == sh {
		for y := 0; y < dh; y++ {
			copy(dst[y*dw*4:(y+1)*dw*4], src[y*pitch:])
		}
		return nil
	}
	scaleBGRA(dst, dw, dh, src, sw, sh, pitch)
	return nil
}

func (d *dupl) close() {
	d.dropSmall()
	for _, o := range []*comObj{&d.staging, &d.pic, &d.dd} {
		o.release()
		*o = 0
	}
	if d.g != nil {
		d.g.close()
		d.g = nil
	}
}

// scaleBGRA shrinks a BGRA picture (sw x sh, rows pitch bytes apart) to
// dw x dh with bilinear filtering: an exact 2x2 average at scale 0.5. Rows
// are split across the CPUs.
func scaleBGRA(dst []byte, dw, dh int, src []byte, sw, sh, pitch int) {
	type tap struct {
		i0, i1 int
		w1     uint32 // weight of i1, of 256
	}
	axis := func(n, sn int) []tap {
		t := make([]tap, n)
		for i := range t {
			f := max((float64(i)+0.5)*float64(sn)/float64(n)-0.5, 0)
			i0 := min(int(f), sn-1)
			t[i] = tap{i0, min(i0+1, sn-1), uint32((f-float64(i0))*256 + 0.5)}
		}
		return t
	}
	xs, ys := axis(dw, sw), axis(dh, sh)
	workers := min(runtime.GOMAXPROCS(0), dh)
	var wg sync.WaitGroup
	for k := 0; k < workers; k++ {
		wg.Add(1)
		go func(y0, y1 int) {
			defer wg.Done()
			for y := y0; y < y1; y++ {
				ty := ys[y]
				r0, r1 := src[ty.i0*pitch:], src[ty.i1*pitch:]
				wy1 := ty.w1
				wy0 := 256 - wy1
				out := dst[y*dw*4 : (y+1)*dw*4]
				for x, tx := range xs {
					a, b := tx.i0*4, tx.i1*4
					wx1 := tx.w1
					wx0 := 256 - wx1
					for c := 0; c < 4; c++ {
						top := uint32(r0[a+c])*wx0 + uint32(r0[b+c])*wx1
						bot := uint32(r1[a+c])*wx0 + uint32(r1[b+c])*wx1
						out[x*4+c] = byte((top*wy0 + bot*wy1 + 1<<15) >> 16)
					}
				}
			}
		}(dh*k/workers, dh*(k+1)/workers)
	}
	wg.Wait()
}
