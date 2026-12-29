package main

// Shrinking the desktop to the viewer's window with a sharp filter (Lanczos), on
// the graphics chip. Each driver's own video processor uses what it likes, often
// two neighbours only: strokes of one letter came out dark, those of the next pale.

import (
	"fmt"
	"math"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	vMTEnter = 3 // ID3D10Multithread
	vMTLeave = 4

	vDevCreateShaderView   = 7
	vDevCreateTargetView   = 9
	vDevCreateVertexShader = 12
	vDevCreatePixelShader  = 15
	vCtxPSResources        = 8
	vCtxPSShader           = 9
	vCtxPSSamplers         = 10
	vDevCreateSampler      = 23
	vCtxVSShader           = 11
	vCtxDraw               = 13
	vCtxInputLayout        = 17
	vCtxTopology           = 24
	vCtxTargets            = 33
	vCtxViewports          = 44

	dxgiFormatRGBA16F = 10
	dxgiFormatRGBA32F = 2
	d3dBindShader     = 0x8
)

// One pass for the columns, one for the rows. taps has a column for each column
// (row) of the result: where to read (0 to 1) and how much of it, twice in each number.
const scaleHLSL = `
Texture2D<float4> src : register(t0);
Texture2D<float4> taps : register(t1);
SamplerState smooth : register(s0);
struct place { float4 pixel : SV_Position; float2 at : AT; };
place vs(uint i : SV_VertexID) {
	place p;
	p.at = float2(i == 1 ? 2 : 0, i == 2 ? 2 : 0);
	p.pixel = float4(p.at.x * 2 - 1, 1 - p.at.y * 2, 0, 1);
	return p;
}
float4 ps(place p) : SV_Target {
	float4 sum = 0;
	[unroll] for (int k = 0; k < PAIRS; k++) {
		float4 t = taps.Load(int3(int2(p.pixel.xy).AXIS, k, 0));
		p.at.AXIS = t.x;
		sum += t.y * src.SampleLevel(smooth, p.at, 0);
		p.at.AXIS = t.z;
		sum += t.w * src.SampleLevel(smooth, p.at, 0);
	}
	return sum;
}`

var (
	pD3DCompile = windows.NewLazySystemDLL("d3dcompiler_47.dll").NewProc("D3DCompile") // part of Windows since 8.1
	scaleCodes  sync.Map                                                               // what is to be compiled -> []byte
)

// scaleCode compiles "vs", or "ps" for one axis and so many pairs of taps.
func scaleCode(entry, axis string, pairs int) ([]byte, error) {
	if err := pD3DCompile.Find(); err != nil {
		return nil, err
	}
	src := "#define AXIS " + axis + "\n#define PAIRS " + strconv.Itoa(pairs) + "\n" + scaleHLSL
	if code, ok := scaleCodes.Load(entry + src); ok {
		return code.([]byte), nil
	}
	text, _ := syscall.BytePtrFromString(src)
	name, _ := syscall.BytePtrFromString(entry)
	target, _ := syscall.BytePtrFromString(entry + "_4_0")
	var blob, msg comObj // ID3DBlob: 3 GetBufferPointer, 4 GetBufferSize
	hr, _, _ := pD3DCompile.Call(uintptr(unsafe.Pointer(text)), uintptr(len(src)), 0, 0, 0, uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(target)), 1<<15, 0, uintptr(unsafe.Pointer(&blob)), uintptr(unsafe.Pointer(&msg))) // D3DCOMPILE_OPTIMIZATION_LEVEL3
	defer msg.release()
	defer blob.release()
	if failed(hr) {
		err := hrErr("D3DCompile", hr)
		if msg != 0 {
			err = fmt.Errorf("%w: %s", err, windows.BytePtrToString((*byte)(uptr(msg.call(3)))))
		}
		return nil, err
	}
	code := append([]byte(nil), unsafe.Slice((*byte)(uptr(blob.call(3))), blob.call(4))...)
	scaleCodes.Store(entry+src, code)
	return code, nil
}

// lanczos says which of the from pixels, and how much of each, make each of the
// to pixels.
func lanczos(from, to int) (first []int, share [][]float64) {
	const lobes = 2 // 3 is hardly sharper and takes half as long again
	step := float64(from) / float64(to)
	wide := max(step, 1)
	sinc := func(x float64) float64 {
		if x == 0 {
			return 1
		}
		return math.Sin(math.Pi*x) / (math.Pi * x)
	}
	first, share = make([]int, to), make([][]float64, to)
	for i := range first {
		mid := (float64(i)+0.5)*step - 0.5
		a, b := int(math.Ceil(mid-lobes*wide)), int(math.Floor(mid+lobes*wide))
		w, sum := make([]float64, b-a+1), 0.0
		for k := range w {
			x := (float64(a+k) - mid) / wide
			w[k] = sinc(x) * sinc(x/lobes)
			sum += w[k]
		}
		for k := range w {
			w[k] /= sum
		}
		first[i], share[i] = a, w
	}
	return first, share
}

// lanczosTaps is lanczos for the shader, as rows of n (>= to) columns with two
// taps each: the chip reads two neighbours at once, mixed as wanted, if their
// shares have the same sign. The columns after to repeat the last.
func lanczosTaps(from, to, n int) (table []float32, pairs int) {
	whole, _ := evenSize(from, 0) // the texture
	first, share := lanczos(from, to)
	taps := make([][][2]float32, to)
	for i, w := range share {
		for k := 0; k < len(w); k++ {
			at, sum := float64(first[i]+k)+0.5, w[k]
			if k+1 < len(w) && w[k]*w[k+1] > 0 {
				sum += w[k+1]
				at += w[k+1] / sum
				k++
			}
			taps[i] = append(taps[i], [2]float32{float32(at / float64(whole)), float32(sum)})
		}
		pairs = max(pairs, (len(taps[i])+1)/2)
	}
	table = make([]float32, pairs*n*4)
	for i := range n {
		for k, t := range taps[min(i, to-1)] {
			copy(table[(k/2*n+i)*4+k%2*2:], t[:])
		}
	}
	return table, pairs
}

// scaler makes pictures of w x h (in textures of even size) out of one texture.
type scaler struct {
	g      *gpuDev
	w, h   int
	vs     comObj
	smooth comObj // reads between two pixels mix them
	pass   [2]scalePass
	out    comObj // the result
}

type scalePass struct {
	ps, tex, view, target, taps, tview comObj // view: of what it reads; target: of tex, what it makes
	w, h                               int
}

func newScaler(g *gpuDev, src comObj, sw, sh, w, h int) (s *scaler, err error) {
	s = &scaler{g: g, w: w, h: h}
	defer func() {
		if err != nil {
			s.close()
			s = nil
		}
	}()
	var bad uintptr
	make := func(slot int, args ...uintptr) {
		if hr := g.dev.call(slot, args...); failed(hr) {
			bad = hr
		}
	}
	code, err := scaleCode("vs", "x", 1)
	if err != nil {
		return s, err
	}
	make(vDevCreateVertexShader, uintptr(unsafe.Pointer(&code[0])), uintptr(len(code)), 0, uintptr(unsafe.Pointer(&s.vs)))
	linear := struct { // D3D11_SAMPLER_DESC
		filter, u, v, w uint32
		bias            float32
		aniso, compare  uint32
		border          [4]float32
		least, most     float32
	}{filter: 0x14, u: 3, v: 3, w: 3, aniso: 1, compare: 1} // MIN_MAG_LINEAR_MIP_POINT, CLAMP
	if hr := g.dev.call(vDevCreateSampler, uintptr(unsafe.Pointer(&linear)), uintptr(unsafe.Pointer(&s.smooth))); failed(hr) { // not through make: only call keeps &linear in place
		bad = hr
	}
	ew, eh := evenSize(w, h)
	_, ch := evenSize(sw, sh)
	for i := range s.pass {
		p, from, to, format := &s.pass[i], sw, w, uint32(dxgiFormatRGBA16F)
		p.w, p.h = ew, ch
		if i == 1 {
			from, to, format, p.h = sh, h, dxgiFormatBGRA, eh
			src = s.pass[0].tex
		}
		if p.tex, err = g.texture(format, p.w, p.h, 0, nil, 0); err != nil {
			return s, err
		}
		n := []int{p.w, p.h}[i]
		table, pairs := lanczosTaps(from, to, n)
		if p.taps, err = g.texture(dxgiFormatRGBA32F, n, pairs, 0, unsafe.Slice((*byte)(unsafe.Pointer(&table[0])), 4*len(table)), 16*n); err != nil {
			return s, err
		}
		if code, err = scaleCode("ps", []string{"x", "y"}[i], pairs); err != nil {
			return s, err
		}
		make(vDevCreatePixelShader, uintptr(unsafe.Pointer(&code[0])), uintptr(len(code)), 0, uintptr(unsafe.Pointer(&p.ps)))
		make(vDevCreateShaderView, uintptr(src), 0, uintptr(unsafe.Pointer(&p.view)))
		make(vDevCreateShaderView, uintptr(p.taps), 0, uintptr(unsafe.Pointer(&p.tview)))
		make(vDevCreateTargetView, uintptr(p.tex), 0, uintptr(unsafe.Pointer(&p.target)))
	}
	if bad != 0 {
		return s, hrErr("scaling on the graphics chip", bad)
	}
	s.out = s.pass[1].tex
	return s, nil
}

func (s *scaler) run() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	s.g.mt.call(vMTEnter) // another session may be drawing too: what is set here is one state for all
	defer s.g.mt.call(vMTLeave)
	ctx := s.g.ctx
	ctx.call(vCtxInputLayout, 0)
	ctx.call(vCtxTopology, 4) // D3D11_PRIMITIVE_TOPOLOGY_TRIANGLELIST
	ctx.call(vCtxVSShader, uintptr(s.vs), 0, 0)
	ctx.call(vCtxPSSamplers, 0, 1, uintptr(unsafe.Pointer(&s.smooth)))
	for i := range s.pass {
		p := &s.pass[i]
		view := [6]float32{2: float32(p.w), 3: float32(p.h), 5: 1}
		res := [2]comObj{p.view, p.tview}
		ctx.call(vCtxTargets, 1, uintptr(unsafe.Pointer(&p.target)), 0)
		ctx.call(vCtxViewports, 1, uintptr(unsafe.Pointer(&view)))
		ctx.call(vCtxPSShader, uintptr(p.ps), 0, 0)
		ctx.call(vCtxPSResources, 0, 2, uintptr(unsafe.Pointer(&res)))
		ctx.call(vCtxDraw, 3, 0)
		ctx.call(vCtxTargets, 0, 0, 0) // it is read next
	}
	var none [2]comObj
	ctx.call(vCtxPSResources, 0, 2, uintptr(unsafe.Pointer(&none)))
}

func (s *scaler) close() {
	for i := range s.pass {
		p := &s.pass[i]
		for _, o := range []comObj{p.view, p.target, p.tex, p.tview, p.taps, p.ps} {
			o.release()
		}
	}
	s.vs.release()
	s.smooth.release()
}
