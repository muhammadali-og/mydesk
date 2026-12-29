package main

// The picture stays on the graphics chip: the duplicated desktop is converted
// to NV12 (and scaled) by the chip's video processor and encoded from there.
// Copying it to the CPU and back took 17-30 ms a frame on a busy laptop.
// Anything that fails here puts the session on the CPU path (session.go
// videoFailed).

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

var (
	iidID3D11VideoDevice    = mustGUID("{10ec4d5b-975a-4689-b9e4-d0aac30fe333}")
	iidID3D11VideoContext   = mustGUID("{61f21c45-3c0e-4a74-9cea-67100d9ad5e4}")
	iidID3D10Multithread    = mustGUID("{9b7e4e00-342c-4106-a19f-4f2704f689f0}")
	mftEnumAdapterLUID      = mustGUID("{1d39518c-e220-4da8-a07f-ba172552d6b1}")
	mfSAD3D11Aware          = mustGUID("{206b4fc8-fcf9-4c51-afe3-9764369e33a0}")
	pMFTEnum2               = mfplat.NewProc("MFTEnum2") // Windows 10 1703
	pMFCreateAttributes     = mfplat.NewProc("MFCreateAttributes")
	pMFCreateDXGIDeviceMgr  = mfplat.NewProc("MFCreateDXGIDeviceManager")
	pMFCreateDXGISurfaceBuf = mfplat.NewProc("MFCreateDXGISurfaceBuffer")
)

// Vtable slots (IUnknown's three included), checked against d3d11.h, dxgi.h
// and mfobjects.idl.
const (
	vAddRef               = 1
	vAdapterGetDesc       = 8
	vSetMultithread       = 5 // ID3D10Multithread
	vDevRemovedReason     = 39
	vCtxCopyRegion        = 46
	vCtxUpdateSubresource = 48
	vCtxFlush             = 111
	vCtxEnd               = 28
	vCtxGetData           = 29
	vDevCreateQuery       = 24

	vVDevCreateProcessor  = 4
	vVDevCreateInputView  = 8
	vVDevCreateOutputView = 9
	vVDevCreateEnumerator = 10
	vEnumCheckFormat      = 8
	vVCtxOutputTargetRect = 13
	vVCtxOutputColorSpace = 15
	vVCtxStreamFormat     = 27
	vVCtxStreamColorSpace = 28
	vVCtxStreamSourceRect = 30
	vVCtxStreamDestRect   = 31
	vVCtxStreamAutoProc   = 37
	vVCtxBlt              = 53

	vMgrResetDevice  = 7 // IMFDXGIDeviceManager
	vGetUINT32       = 7 // IMFAttributes
	vSetBlob         = 26
	mftMsgSetD3D     = 2
	dxgiFormatNV12   = 103
	d3dBindTarget    = 0x20
	d3dCreateVideo   = 0x800 // D3D11_CREATE_DEVICE_VIDEO_SUPPORT
	d3dUsageStaging  = 3
	d3dCPUAccessRead = 0x20000
)

// gpuDev is a graphics chip's D3D11 device. Whoever uses the chip shares it
// (textures don't cross devices), so an encoder outlives a capturer that is
// replaced. Its calls may come from any thread.
type gpuDev struct {
	dev, ctx   comObj
	mt         comObj // ID3D10Multithread: the lock around several calls
	vdev, vctx comObj // the video processor; 0: pictures go through the CPU
	luid       int64  // the adapter
	name       string // of the chip
	refs       int
	encoding   atomic.Int32 // pictures an encoder is working on (dupl.acquire)
}

var (
	gpuMu   sync.Mutex
	gpuDevs = map[int64]*gpuDev{}
)

// openGPU returns the device of an adapter; close gives it back.
func openGPU(ad comObj) (*gpuDev, error) {
	var desc struct { // DXGI_ADAPTER_DESC
		name [128]uint16
		_    [4]uint32
		_    [3]uintptr
		luid int64
	}
	if hr := ad.call(vAdapterGetDesc, uintptr(unsafe.Pointer(&desc))); failed(hr) {
		return nil, hrErr("adapter", hr)
	}
	gpuMu.Lock()
	defer gpuMu.Unlock()
	if g := gpuDevs[desc.luid]; g != nil && !g.lost() {
		g.refs++
		return g, nil
	}
	g := &gpuDev{luid: desc.luid, name: syscall.UTF16ToString(desc.name[:]), refs: 1}
	const driverUnknown, sdkVersion = 0, 7 // D3D_DRIVER_TYPE_UNKNOWN: the adapter decides
	var hr uintptr
	for _, flags := range []uintptr{d3dCreateVideo, 0} {
		if hr, _, _ = pD3D11CreateDevice.Call(uintptr(ad), driverUnknown, 0, flags, 0, 0, sdkVersion,
			uintptr(unsafe.Pointer(&g.dev)), 0, uintptr(unsafe.Pointer(&g.ctx))); !failed(hr) {
			break
		}
	}
	if failed(hr) {
		return nil, hrErr("D3D11CreateDevice", hr)
	}
	// the encoder uses the device from its own threads
	if hr := g.dev.call(vQueryInterface, uintptr(unsafe.Pointer(&iidID3D10Multithread)), uintptr(unsafe.Pointer(&g.mt))); failed(hr) {
		g.release()
		return nil, hrErr("ID3D10Multithread", hr)
	}
	g.mt.call(vSetMultithread, 1)
	if !failed(g.dev.call(vQueryInterface, uintptr(unsafe.Pointer(&iidID3D11VideoDevice)), uintptr(unsafe.Pointer(&g.vdev)))) &&
		failed(g.ctx.call(vQueryInterface, uintptr(unsafe.Pointer(&iidID3D11VideoContext)), uintptr(unsafe.Pointer(&g.vctx)))) {
		g.vdev.release()
		g.vdev = 0
	}
	gpuDevs[g.luid] = g
	return g, nil
}

// lost: the driver restarted or the chip is gone; the device is of no use any more.
func (g *gpuDev) lost() bool { return failed(g.dev.call(vDevRemovedReason)) }

func (g *gpuDev) use() *gpuDev {
	gpuMu.Lock()
	g.refs++
	gpuMu.Unlock()
	return g
}

func (g *gpuDev) close() {
	gpuMu.Lock()
	defer gpuMu.Unlock()
	if g.refs--; g.refs > 0 {
		return
	}
	if gpuDevs[g.luid] == g {
		delete(gpuDevs, g.luid)
	}
	g.release()
}

func (g *gpuDev) release() {
	for _, o := range []comObj{g.vctx, g.vdev, g.mt, g.ctx, g.dev} {
		o.release()
	}
}

// texture creates a texture: for the CPU to read when usage is staging, else
// one the video processor can use. data (rows of pitch bytes) may be nil.
func (g *gpuDev) texture(format uint32, w, h int, usage uint32, data []byte, pitch int) (tex comObj, err error) {
	td := texture2DDesc{Width: uint32(w), Height: uint32(h), MipLevels: 1, ArraySize: 1, Format: format, SampleCount: 1, Usage: usage}
	if usage == d3dUsageStaging {
		td.CPUAccessFlags = d3dCPUAccessRead
	} else if td.BindFlags = d3dBindTarget; format != dxgiFormatNV12 {
		td.BindFlags |= d3dBindShader // scale_windows.go
	}
	var init uintptr
	if data != nil {
		init = uintptr(unsafe.Pointer(&struct {
			p     *byte
			pitch uint32
			_     uint32
		}{&data[0], uint32(pitch), 0}))
	}
	if hr := g.dev.call(vDevCreateTexture2D, uintptr(unsafe.Pointer(&td)), init, uintptr(unsafe.Pointer(&tex))); failed(hr) {
		return 0, hrErr("CreateTexture2D", hr)
	}
	return tex, nil
}

// evenSize is the size of an encoded picture: H.264 has no odd ones.
func evenSize(w, h int) (int, int) { return (w + 1) &^ 1, (h + 1) &^ 1 }

// nv12Pool holds an encoder's pictures as textures on the graphics chip.
// load, upload and hand are called by the capture loop, close by the
// encoder's thread when it is done.
type nv12Pool struct {
	g     *gpuDev
	w, h  int // even
	slots []*nv12Slot
	cur   *nv12Slot // the last picture; nil: none

	enum, proc comObj // video processor from src to w x h
	src, view  comObj // the desktop picture and the processor's view of it
	up         comObj // a picture from the CPU on its way to the processor
}

type nv12Slot struct {
	tex, out comObj  // out: the video processor's view
	filled   comObj  // ID3D11Query: tells when the chip has finished drawing tex
	idle     uintptr // references to tex when only we have it
}

const nv12Slots = 6 // the encoder holds one or two pictures at a time

func newNV12Pool(g *gpuDev, w, h int) (*nv12Pool, error) {
	if err := firstErr(pMFTEnum2.Find(), pMFCreateAttributes.Find(), pMFCreateDXGIDeviceMgr.Find(), pMFCreateDXGISurfaceBuf.Find()); err != nil {
		return nil, err
	}
	if g.vdev == 0 {
		return nil, errors.New("no video processor")
	}
	return &nv12Pool{g: g.use(), w: w, h: h}, nil
}

func texRefs(tex comObj) uintptr {
	tex.call(vAddRef)
	return tex.call(vRelease)
}

// free returns a texture nobody reads: whoever still has a sample, its buffer
// or the texture itself holds a reference to the texture.
func (p *nv12Pool) free() (*nv12Slot, error) {
	if p.g.lost() {
		return nil, errors.New("the graphics device was lost")
	}
	for _, s := range p.slots {
		if texRefs(s.tex) == s.idle {
			return s, nil
		}
	}
	if len(p.slots) == nv12Slots {
		return nil, errors.New("the encoder gives no picture back")
	}
	tex, err := p.g.texture(dxgiFormatNV12, p.w, p.h, 0, nil, 0)
	if err != nil {
		return nil, err
	}
	s := &nv12Slot{tex: tex, idle: texRefs(tex)}
	event := [2]uint32{} // D3D11_QUERY_EVENT
	if hr := p.g.dev.call(vDevCreateQuery, uintptr(unsafe.Pointer(&event)), uintptr(unsafe.Pointer(&s.filled))); failed(hr) {
		tex.release()
		return nil, hrErr("CreateQuery", hr)
	}
	p.slots = append(p.slots, s)
	return s, nil
}

// load makes the desktop picture tex (sw x sh, in a texture of even size) the
// current one, scaled to outW x outH.
func (p *nv12Pool) load(tex comObj, sw, sh, outW, outH int) error {
	if tex != p.src {
		if err := p.source(tex, sw, sh, outW, outH); err != nil {
			return err
		}
	}
	s, err := p.free()
	if err != nil {
		return err
	}
	if s.out == 0 {
		desc := [4]uint32{1} // D3D11_VPOV_DIMENSION_TEXTURE2D
		if hr := p.g.vdev.call(vVDevCreateOutputView, uintptr(s.tex), uintptr(p.enum), uintptr(unsafe.Pointer(&desc)), uintptr(unsafe.Pointer(&s.out))); failed(hr) {
			return hrErr("video processor output", hr)
		}
		s.idle = texRefs(s.tex)
	}
	stream := struct { // D3D11_VIDEO_PROCESSOR_STREAM
		enable, output, input, past, future uint32
		pastSurfaces                        uintptr
		surface                             comObj
		_                                   [4]uintptr
	}{enable: 1, surface: p.view}
	if hr := p.g.vctx.call(vVCtxBlt, uintptr(p.proc), uintptr(s.out), 0, 1, uintptr(unsafe.Pointer(&stream))); failed(hr) {
		return hrErr("video processor", hr)
	}
	p.g.ctx.call(vCtxEnd, uintptr(s.filled))
	p.g.ctx.call(vCtxFlush) // else the work may wait here for more
	p.cur = s
	return nil
}

// wait returns when the chip has drawn everything up to the query. NVIDIA's
// encoder doesn't: it took textures that still held an older picture, and the
// screen flickered back and forth (Chromium met the same).
func (g *gpuDev) wait(filled comObj) {
	for start := time.Now(); time.Since(start) < 100*time.Millisecond; time.Sleep(200 * time.Microsecond) {
		if hr := g.ctx.call(vCtxGetData, uintptr(filled), 0, 0, 0); hr != 1 { // S_FALSE: not yet
			return
		}
	}
}

// source sets the video processor up for pictures from tex.
func (p *nv12Pool) source(tex comObj, sw, sh, outW, outH int) error {
	p.reset()
	if sw == outW && sh == outH { // 1:1: the texture's extra column and row repeat the last ones
		sw, sh = evenSize(sw, sh)
	}
	type rational struct{ num, den uint32 }
	desc := struct { // D3D11_VIDEO_PROCESSOR_CONTENT_DESC
		format uint32
		inRate rational
		inW    uint32
		inH    uint32
		rate   rational
		w, h   uint32
		usage  uint32
	}{0, rational{60, 1}, uint32(sw), uint32(sh), rational{60, 1}, uint32(p.w), uint32(p.h), 2} // progressive, OPTIMAL_QUALITY
	vdev, vctx := p.g.vdev, p.g.vctx
	if hr := vdev.call(vVDevCreateEnumerator, uintptr(unsafe.Pointer(&desc)), uintptr(unsafe.Pointer(&p.enum))); failed(hr) {
		return hrErr("video processor", hr)
	}
	for format, use := range map[uint32]uint32{dxgiFormatBGRA: 1, dxgiFormatNV12: 2} { // input, output
		var can uint32
		if hr := p.enum.call(vEnumCheckFormat, uintptr(format), uintptr(unsafe.Pointer(&can))); failed(hr) || can&use == 0 {
			return fmt.Errorf("video processor: no format %d", format)
		}
	}
	if hr := vdev.call(vVDevCreateProcessor, uintptr(p.enum), 0, uintptr(unsafe.Pointer(&p.proc))); failed(hr) {
		return hrErr("video processor", hr)
	}
	in := [4]uint32{0, 1} // D3D11_VPIV_DIMENSION_TEXTURE2D
	if hr := vdev.call(vVDevCreateInputView, uintptr(tex), uintptr(p.enum), uintptr(unsafe.Pointer(&in)), uintptr(unsafe.Pointer(&p.view))); failed(hr) {
		return hrErr("video processor input", hr)
	}
	// An odd scaled picture is stretched over the extra column and row: less
	// than a pixel over its whole width.
	from, to := [4]int32{2: int32(sw), 3: int32(sh)}, [4]int32{2: int32(p.w), 3: int32(p.h)}
	rgb, yuv := uint32(2<<4), uint32(1<<2|1<<4) // full range; BT.709, 16-235 (as bgraToNV12)
	proc := uintptr(p.proc)
	vctx.call(vVCtxStreamFormat, proc, 0, 0)
	vctx.call(vVCtxStreamAutoProc, proc, 0, 0) // no denoising, no sharpening
	vctx.call(vVCtxStreamColorSpace, proc, 0, uintptr(unsafe.Pointer(&rgb)))
	vctx.call(vVCtxOutputColorSpace, proc, uintptr(unsafe.Pointer(&yuv)))
	vctx.call(vVCtxStreamSourceRect, proc, 0, 1, uintptr(unsafe.Pointer(&from)))
	vctx.call(vVCtxStreamDestRect, proc, 0, 1, uintptr(unsafe.Pointer(&to)))
	vctx.call(vVCtxOutputTargetRect, proc, 1, uintptr(unsafe.Pointer(&to)))
	p.src = tex // the view keeps it alive: no other texture gets this address
	return nil
}

// reset lets go of everything made for the present source. A texture the
// encoder still reads lives on until it is done.
func (p *nv12Pool) reset() {
	for _, s := range p.slots {
		s.out.release()
		s.filled.release()
		s.tex.release()
	}
	for _, o := range []*comObj{&p.view, &p.proc, &p.enum} {
		o.release()
		*o = 0
	}
	p.slots, p.cur, p.src = nil, nil, 0
}

// upload makes a BGRA picture (w x h) from the CPU the current one. It takes the
// same way as the others: the colours stay the same to the last digit, and some
// NVIDIA drivers can't fill an NV12 texture from the CPU.
func (p *nv12Pool) upload(bgra []byte, w, h int) (err error) {
	if p.up == 0 {
		if p.up, err = p.g.texture(dxgiFormatBGRA, p.w, p.h, 0, nil, 0); err != nil {
			return err
		}
	}
	for y := 0; y <= h&1; y++ { // the extra column and row of an odd picture repeat the last ones
		for x := 0; x <= w&1; x++ {
			box := [6]uint32{uint32(x * w), uint32(y * h), 0, uint32(w + x), uint32(h + y), 1}
			from := &bgra[(y*(h-1)*w+x*(w-1))*4]
			p.g.ctx.call(vCtxUpdateSubresource, uintptr(p.up), 0, uintptr(unsafe.Pointer(&box)), uintptr(unsafe.Pointer(from)), uintptr(w*4), 0)
		}
	}
	return p.load(p.up, w, h, w, h)
}

// hand returns the current picture and its query with a reference each, so it
// stays as it is until the encoder releases them.
func (p *nv12Pool) hand() (tex, filled comObj) {
	p.cur.tex.call(vAddRef)
	p.cur.filled.call(vAddRef)
	return p.cur.tex, p.cur.filled
}

// read copies the current picture back.
func (p *nv12Pool) read() ([]byte, error) {
	st, err := p.g.texture(dxgiFormatNV12, p.w, p.h, d3dUsageStaging, nil, 0)
	if err != nil {
		return nil, err
	}
	defer st.release()
	p.g.ctx.call(vCtxCopyResource, uintptr(st), uintptr(p.cur.tex))
	var m mappedSubresource
	if hr := p.g.ctx.call(vCtxMap, uintptr(st), 0, 1, 0, uintptr(unsafe.Pointer(&m))); failed(hr) { // D3D11_MAP_READ
		return nil, hrErr("Map", hr)
	}
	defer p.g.ctx.call(vCtxUnmap, uintptr(st), 0)
	pitch, rows := int(m.RowPitch), p.h*3/2
	src := unsafe.Slice((*byte)(uptr(m.Data)), pitch*(rows-1)+p.w)
	out := make([]byte, 0, p.w*rows)
	for y := 0; y < rows; y++ {
		out = append(out, src[y*pitch:][:p.w]...)
	}
	return out, nil
}

func (p *nv12Pool) close() {
	p.reset()
	p.up.release()
	p.g.close()
}

// goodColours converts a test card: nobody would tell us that a driver takes
// no notice of the colour spaces.
func (g *gpuDev) goodColours() error {
	const n, patch = 128, 32
	card := make([]byte, n*n*4)
	for i := range n * n {
		c := i/n/patch*4 + i%n/patch // 16 patches
		card[i*4], card[i*4+1], card[i*4+2], card[i*4+3] = byte(c&3*85), byte(c>>1&3*85), byte(c>>2*85), 255
	}
	want := make([]byte, n*n*3/2)
	bgraToNV12(want, card, n, n, n, n)
	tex, err := g.texture(dxgiFormatBGRA, n, n, 0, card, n*4)
	if err != nil {
		return err
	}
	defer tex.release()
	p, err := newNV12Pool(g, n, n)
	if err != nil {
		return err
	}
	defer p.close()
	if err := p.load(tex, n, n, n, n); err != nil {
		return err
	}
	got, err := p.read()
	if err != nil {
		return err
	}
	for y := patch / 2; y < n; y += patch {
		for x := patch / 2; x < n; x += patch {
			uv := n*n + y/2*n + x
			for _, i := range []int{y*n + x, uv, uv + 1} {
				if d := int(got[i]) - int(want[i]); d < -4 || d > 4 {
					return fmt.Errorf("video processor: wrong colours (%d instead of %d)", got[i], want[i])
				}
			}
		}
	}
	return nil
}

// outRect maps a changed area of the screen (sw x sh) to the picture (w x h).
func outRect(r rect, sw, sh, w, h int) rect {
	axis := func(at, n, from, to int) (int, int) {
		k, pad := float64(to)/float64(from), 0.0
		if from != to {
			pad = 4 // what scaling smears
		}
		a := clampInt(int(math.Floor(float64(at)*k-pad)), 0, to)
		return a, clampInt(int(math.Ceil(float64(at+n)*k+pad)), a, to) - a
	}
	x, rw := axis(r.X, r.W, sw, w)
	y, rh := axis(r.Y, r.H, sh, h)
	return rect{x, y, rw, rh}
}
