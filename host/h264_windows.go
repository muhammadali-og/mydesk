//go:build windows

package main

// H.264 encoding through Media Foundation: the graphics chip's encoder when
// there is one (Intel Quick Sync, AMD, NVIDIA: a few ms a frame, hardly any
// CPU), else the software encoder that ships with Windows 8+
// (CLSID_CMSH264EncoderMFT). Licensed with Windows, no extra DLL, no cgo. The
// MFT is driven through its COM vtables on one locked OS thread. It feeds the
// WebRTC video track (video.go, docs/PROTOCOL_P2P.md).

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	ole32  = syscall.NewLazyDLL("ole32.dll")
	mfplat = syscall.NewLazyDLL("mfplat.dll")
	winmm  = windows.NewLazySystemDLL("winmm.dll")

	pTimeBeginPeriod = winmm.NewProc("timeBeginPeriod")
	pTimeEndPeriod   = winmm.NewProc("timeEndPeriod")

	pCoInitializeEx       = ole32.NewProc("CoInitializeEx")
	pCoUninitialize       = ole32.NewProc("CoUninitialize")
	pCoCreateInstance     = ole32.NewProc("CoCreateInstance")
	pMFStartup            = mfplat.NewProc("MFStartup")
	pMFCreateMediaType    = mfplat.NewProc("MFCreateMediaType")
	pMFCreateSample       = mfplat.NewProc("MFCreateSample")
	pMFCreateMemoryBuffer = mfplat.NewProc("MFCreateMemoryBuffer")
	pMFTEnumEx            = mfplat.NewProc("MFTEnumEx")
)

// GUIDs from the Windows SDK (mfapi.h, codecapi.h, wmcodecdsp.idl, mftransform.idl).
var (
	clsidMSH264Encoder = mustGUID("{6ca50344-051a-4ded-9779-a43305165e35}")
	iidIMFTransform    = mustGUID("{bf94c121-5b05-4e6f-8000-ba598961414d}")
	iidICodecAPI       = mustGUID("{901db4c7-31ce-41a2-85dc-8fa0bf41b8da}")
	iidIMFEventGen     = mustGUID("{2cd0bd52-bcd5-4b89-b62c-eadc0c031e7d}")
	iidIMFShutdown     = mustGUID("{97ec2ea4-0e42-4937-97ac-9d6d328824e1}")

	mftCategoryVideoEncoder = mustGUID("{f79eac7d-e545-4387-bdee-d647d7bde42a}")
	mfTransformAsyncUnlock  = mustGUID("{e5666d6b-3422-4eb6-a421-da7db1f8e207}")

	mfMTMajorType        = mustGUID("{48eba18e-f8c9-4687-bf11-0a74c9f96a8f}")
	mfMTSubtype          = mustGUID("{f7e34c9a-42e8-4714-b74b-cb29d72c35e5}")
	mfMTFrameSize        = mustGUID("{1652c33d-d6b2-4012-b834-72030849a37d}")
	mfMTFrameRate        = mustGUID("{c459a2e8-3d2c-4e44-b132-fee5156c7bb0}")
	mfMTAvgBitrate       = mustGUID("{20332624-fb0d-4d9e-bd0d-cbf6786c102e}")
	mfMTInterlaceMode    = mustGUID("{e2724bb8-e676-4806-b4b2-a8d6efb44ccd}")
	mfMTPixelAspectRatio = mustGUID("{c6376a1e-8d0a-4027-be45-6d9a0ad39bb6}")
	mfMTMpeg2Profile     = mustGUID("{ad76a80b-2d5c-4e0b-b375-64e520137036}")
	mfMediaTypeVideo     = mustGUID("{73646976-0000-0010-8000-00aa00389b71}")
	mfVideoFormatH264    = mustGUID("{34363248-0000-0010-8000-00aa00389b71}")
	mfVideoFormatNV12    = mustGUID("{3231564e-0000-0010-8000-00aa00389b71}")

	codecAPIRateControlMode = mustGUID("{1c0608e9-370c-4710-8a58-cb6181c42423}")
	codecAPIEncodeQP        = mustGUID("{2cb5696b-23fb-4ce1-a0f9-ef5b90fd55ca}")
	codecAPIMeanBitRate     = mustGUID("{f7222374-2144-4815-b550-a37f8e12ee52}")
	codecAPILowLatencyMode  = mustGUID("{9c27891a-ed7a-40e1-88e8-b22727a024ee}")
	codecAPIGOPSize         = mustGUID("{95f31b26-95a4-41aa-9303-246a7fc6eef1}")
	codecAPIBPictureCount   = mustGUID("{8d390aac-dc5c-4200-b57f-814d04babab2}")
	codecAPIBufferSize      = mustGUID("{0db96574-b6a4-4c8b-8106-3773de0310cd}")
	codecAPIForceKeyFrame   = mustGUID("{398c1b98-8353-475a-9ef2-8f265d260345}")
)

const (
	mfVersion          = 0x00020070
	clsctxInprocServer = 1
	coinitMulti        = 0
	rpcEChangedMode    = 0x80010106

	mfENotAccepting     = 0xC00D36B5
	mfENeedMoreInput    = 0xC00D6D72
	mfEStreamChange     = 0xC00D6D61
	mftProvidesSamples  = 0x100
	mftMsgBeginStream   = 0x10000000
	mftMsgStartOfStream = 0x10000003

	mftEnumHardware  = 0x4 | 0x40 // MFT_ENUM_FLAG_HARDWARE | SORTANDFILTER
	meTransformInput = 601        // METransformNeedInput
	meTransformOut   = 602        // METransformHaveOutput

	vtUI4  = 19
	vtUI8  = 21
	vtBool = 11

	h264ProfileBaseline  = 66
	h264ProfileHigh      = 100 // about 3 dB sharper at the same size, if the viewer can decode it
	interlaceProgressive = 2
)

// vtable slots (IUnknown 0-2, IMFAttributes 3-32, then the interface's own).
const (
	vQueryInterface = 0
	vRelease        = 2

	vSetUINT32 = 21
	vSetUINT64 = 22
	vSetGUID   = 24

	vSetSampleTime             = 36
	vSetSampleDuration         = 38
	vConvertToContiguousBuffer = 41
	vAddBuffer                 = 42

	vBufLock             = 3
	vBufUnlock           = 4
	vBufSetCurrentLength = 6

	vActivateObject = 33 // IMFActivate
	vEventGetType   = 33 // IMFMediaEvent
	vGetEvent       = 3  // IMFMediaEventGenerator
	vShutdown       = 3  // IMFShutdown

	vGetOutputStreamInfo    = 7
	vGetAttributes          = 8
	vGetOutputAvailableType = 14
	vSetInputType           = 15
	vSetOutputType          = 16
	vProcessMessage         = 23
	vProcessInput           = 24
	vProcessOutput          = 25

	vCodecSetValue = 9
)

func mustGUID(s string) windows.GUID {
	g, err := windows.GUIDFromString(s)
	if err != nil {
		panic(err)
	}
	return g
}

// comObj is a COM interface pointer.
type comObj uintptr

// call invokes a vtable slot. Pointer arguments converted to uintptr must
// stay valid until the call returns: uintptrescapes moves their referents to
// the heap, as for syscall's own LazyProc.Call (a goroutine stack can move).
//
//go:uintptrescapes
func (o comObj) call(slot int, args ...uintptr) uintptr {
	vtbl := *(*uintptr)(uptr(uintptr(o)))
	fn := *(*uintptr)(uptr(vtbl + uintptr(slot)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(o)}, args...)...)
	return r
}

func (o comObj) release() {
	if o != 0 {
		o.call(vRelease)
	}
}

func failed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func hrErr(what string, hr uintptr) error { return fmt.Errorf("%s: 0x%08X", what, uint32(hr)) }

// variant is a 64-bit VARIANT holding a scalar.
type variant struct {
	vt  uint16
	_   [3]uint16
	val uint64
	_   uint64
}

// h264Encoder encodes BGRA frames to H.264 Annex B access units
// (low latency, no B-frames). Encode and Close must be
// called from one goroutine.
type h264Encoder struct {
	W, H   int  // encoded size: the source rounded up to even
	HW     bool // the graphics chip encodes
	QP     bool // it takes a QP per frame (videoqp.go); else it keeps to the bitrate
	reqs   chan h264Req
	ended  chan struct{} // closed when the worker is gone
	gpu    *nv12Pool     // pictures stay on the graphics chip (gpu_windows.go); nil: they are in nv12
	nv12   [2][]byte     // one is filled while the worker reads the other
	next   int           // the one filled last
	closed bool
	broken bool        // the MFT stopped answering
	warm   atomic.Bool // it has encoded a picture: the first may take a second
	gone   atomic.Bool // closed without waiting: a late result is dropped

	busyMu   sync.Mutex
	pictures int32 // counted in gpuDev.encoding
	letGo    bool  // no longer counted there
}

const h264Timeout = 3 * time.Second

type h264Req struct {
	nv12    []byte
	tex     comObj // instead of nv12, with a reference
	filled  comObj // tells when the chip has drawn tex
	key     bool
	bitrate int
	qp      int
	done    func(au []byte, err error)
}

// newH264Encoder starts an encoder for frames of srcW x srcH pixels.
// high allows the High profile. With g the pictures may stay on that graphics
// chip (e.gpu, load), if its encoder can do that.
func newH264Encoder(srcW, srcH, fps, bitrate int, high bool, g *gpuDev) (*h264Encoder, error) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		return nil, errors.New("H.264 encoding needs a 64-bit build") // SetUINT64 and VARIANT layout below
	}
	if srcW < 16 || srcH < 16 {
		return nil, errors.New("picture too small for H.264")
	}
	var err error
	for _, k := range []h264Kind{
		{gpu: true, hw: true, qp: true}, {hw: true, qp: true},
		{gpu: true, hw: true}, {hw: true},
		{qp: true}, {},
	} {
		now := time.Now().UnixNano()
		if k.hw && now < hwH264After.Load() || k.gpu && (g == nil || now < gpuH264After.Load()) {
			continue
		}
		k.high = high
		if k.gpu {
			k.luid = g.luid
		}
		works, known := h264Known.Load(k)
		if known && !works.(bool) {
			continue
		}
		e := &h264Encoder{HW: k.hw, QP: k.qp, reqs: make(chan h264Req), ended: make(chan struct{})}
		e.W, e.H = evenSize(srcW, srcH)
		if k.gpu {
			if err = nil; !known {
				err = g.goodColours()
			}
			if err == nil {
				e.gpu, err = newNV12Pool(g, e.W, e.H)
			}
			if err != nil {
				noGPUH264()
				continue
			}
		}
		if e.gpu == nil {
			e.nv12[0], e.nv12[1] = make([]byte, e.W*e.H*3/2), make([]byte, e.W*e.H*3/2)
		}
		ready := make(chan error, 1)
		go e.run(fps, bitrate, high, ready)
		if err = <-ready; err != nil {
			if k.gpu {
				noGPUH264()
			}
			continue
		}
		if known { // the probes take as long as everything else
			return e, nil
		}
		if k.hw { // some drivers only fail, or hold frames back, once they are used
			if au, perr := e.Encode(make([]byte, srcW*srcH*4), srcW, srcH, true, 0, qpRef); perr != nil || len(au) == 0 {
				if k.gpu {
					noGPUH264()
				} else if !k.qp { // it may still work at a constant bitrate
					noHardwareH264()
				}
				e.Close()
				continue
			}
		}
		if k.qp && !e.obeysQP(srcW, srcH) {
			h264Known.Store(k, false)
			e.Close()
			continue
		}
		h264Known.Store(k, true)
		return e, nil
	}
	return nil, err
}

// h264Kind is a way to encode.
type h264Kind struct {
	gpu, hw, qp, high bool
	luid              int64 // gpu: the adapter
}

// h264Known remembers which ways passed the probes in newH264Encoder (true) and
// which take no notice of the QP (false), until an encoder fails: the viewer
// has a new one opened whenever its window changes size.
var h264Known sync.Map

// obeysQP checks that a finer QP really makes a finer picture: a driver may
// accept the setting and ignore it, and the link would be flooded.
func (e *h264Encoder) obeysQP(w, h int) bool {
	pic := make([]byte, w*h*4)
	r := uint32(1)
	for i := range pic {
		r = r*1664525 + 1013904223
		pic[i] = byte(r >> 24)
	}
	// Frames between key frames count: some drivers heed the QP of key frames
	// only. Every one is a new picture, or there would be nothing to code.
	var size [3]int
	for i, qp := range []int{44, 44, 28} {
		au, err := e.Encode(pic, w, h, i == 0, 0, qp)
		if err != nil || len(au) == 0 {
			return false
		}
		size[i] = len(au)
		pic = append(pic[w*4*7:], pic[:w*4*7]...) // rows of noise, moved further than a search for motion would
		for j := range pic {
			pic[j] ^= 0x5a
		}
	}
	return size[2] > size[1]*3/2
}

// hwH264After is when the graphics chip's encoder may be tried again after it
// failed (Unix nanoseconds). A driver restart or a sleep can be the cause, and
// MyDesk runs for weeks.
var hwH264After atomic.Int64

func noHardwareH264() {
	h264Known.Clear()
	hwH264After.Store(time.Now().Add(10 * time.Minute).UnixNano())
}

// gpuH264After is the same for pictures that stay on the graphics chip: its
// encoder may still take them from the CPU.
var gpuH264After atomic.Int64

func noGPUH264() {
	h264Known.Clear()
	gpuH264After.Store(time.Now().Add(10 * time.Minute).UnixNano())
}

var errEncoderStuck = errors.New("H.264 encoder stopped responding")

// Start hands a frame to the worker, waiting for the one before it, and
// returns while it is being encoded: capturing and encoding overlap. bgra can
// be reused right away; nil means the picture of the last call. done gets one access unit (nil while the encoder
// still needs input) on the worker's goroutine. key forces an IDR frame;
// bitrate (bits/s) is applied when it changes, qp when e.QP is set.
func (e *h264Encoder) Start(bgra []byte, srcW, srcH int, key bool, bitrate, qp int, done func([]byte, error)) error {
	if e.closed || e.broken {
		return errors.New("encoder closed")
	}
	if bgra != nil && len(bgra) < srcW*srcH*4 || (srcW+1)&^1 != e.W || (srcH+1)&^1 != e.H {
		return errors.New("frame size does not match the encoder")
	}
	if bgra != nil {
		if e.gpu != nil {
			if err := e.gpu.upload(bgra, srcW, srcH); err != nil {
				return err
			}
		} else {
			e.next ^= 1
			bgraToNV12(e.nv12[e.next], bgra, srcW, srcH, e.W, e.H)
		}
	}
	r := h264Req{nv12: e.nv12[e.next], key: key, bitrate: bitrate, qp: qp, done: done}
	if e.gpu != nil {
		if e.gpu.cur == nil {
			return errors.New("no picture to encode again")
		}
		r.tex, r.filled = e.gpu.hand()
		e.busy(1)
	}
	timeout := h264Timeout
	if e.gpu != nil && e.warm.Load() { // there is another way: don't let the viewer wait
		timeout = time.Second
	}
	stuck := time.NewTimer(timeout)
	defer stuck.Stop()
	select {
	case e.reqs <- r:
		return nil
	case <-stuck.C:
		r.tex.release()
		r.filled.release()
		e.busy(-1)
		e.broken = true
		return errEncoderStuck
	}
}

// load makes a picture on the graphics chip (e.gpu) the one that Start encodes
// for a nil bgra: tex of even size, sw x sh of it in use, scaled to srcW x srcH.
func (e *h264Encoder) load(tex comObj, sw, sh, srcW, srcH int) error {
	if e.closed || e.broken {
		return errors.New("encoder closed")
	}
	if w, h := evenSize(srcW, srcH); w != e.W || h != e.H {
		return errors.New("frame size does not match the encoder")
	}
	return e.gpu.load(tex, sw, sh, srcW, srcH)
}

// Encode is Start and the wait for its result.
func (e *h264Encoder) Encode(bgra []byte, srcW, srcH int, key bool, bitrate, qp int) (au []byte, err error) {
	out := make(chan struct{})
	var res []byte
	var rerr error
	if err := e.Start(bgra, srcW, srcH, key, bitrate, qp, func(b []byte, err error) { res, rerr = b, err; close(out) }); err != nil {
		return nil, err
	}
	select {
	case <-out:
		return res, rerr
	case <-time.After(h264Timeout):
		e.broken = true // its worker may stay stuck
		return nil, errEncoderStuck
	}
}

// h264CloseWait: a busy graphics chip took over 3 s to let go of an encoder,
// and the viewer waits for the next one.
const h264CloseWait = 300 * time.Millisecond

// Close waits for the frame being encoded, so none comes out afterwards.
func (e *h264Encoder) Close() {
	if e.closed {
		return
	}
	e.closed = true
	close(e.reqs)
	if !e.broken {
		select {
		case <-e.ended:
			return
		case <-time.After(h264CloseWait):
		}
	}
	e.gone.Store(true)
	e.busyMu.Lock()
	defer e.busyMu.Unlock()
	if e.gpu != nil && !e.letGo { // its worker may be stuck for good
		e.letGo = true
		e.gpu.g.encoding.Add(-e.pictures)
	}
}

// busy counts the pictures this encoder works on (dupl.acquire).
func (e *h264Encoder) busy(n int32) {
	e.busyMu.Lock()
	defer e.busyMu.Unlock()
	if e.gpu != nil && !e.letGo {
		e.pictures += n
		e.gpu.g.encoding.Add(n)
	}
}

func (e *h264Encoder) run(fps, bitrate int, high bool, ready chan<- error) {
	defer close(e.ended)
	runtime.LockOSThread() // the COM apartment and MF state belong to this thread
	defer runtime.UnlockOSThread()
	var g *gpuDev
	if e.gpu != nil {
		defer e.gpu.close()
		g = e.gpu.g
	}
	m, err := mfOpen(e.W, e.H, fps, bitrate, e.HW, e.QP, high, g)
	ready <- err
	if err != nil {
		return
	}
	defer m.close()
	for r := range e.reqs {
		if g != nil {
			g.wait(r.filled)
		}
		au, err := m.encode(r)
		r.tex.release()
		r.filled.release()
		e.busy(-1)
		e.warm.Store(true)
		if e.gone.Load() {
			return
		}
		r.done(au, err)
	}
}

type mfEncoder struct {
	mft, codec comObj
	events     comObj // hardware MFTs are asynchronous: they say when to feed and drain them
	mgr        comObj // hands the MFT the graphics chip that has the pictures
	wants      int    // METransformNeedInput events not used yet
	w, h, fps  int
	bitrate    int
	byQP       bool
	coInit     bool
	t0         time.Time
	provides   bool   // the MFT allocates output samples
	outSize    uint32 // output buffer size when we allocate
	outSample  comObj
	outBuf     comObj
}

// startMF stays in force for the life of the process: MFShutdown took 350 ms
// after every encoder.
var startMF = sync.OnceValue(func() error {
	if err := pMFStartup.Find(); err != nil {
		return errors.New("Media Foundation is not installed (Windows N edition?)")
	}
	if hr, _, _ := pMFStartup.Call(mfVersion, 0); failed(hr) {
		return hrErr("MFStartup", hr)
	}
	return nil
})

func mfOpen(w, h, fps, bitrate int, hw, byQP, high bool, g *gpuDev) (m *mfEncoder, err error) {
	m = &mfEncoder{w: w, h: h, fps: max(fps, 1), bitrate: bitrate, byQP: byQP, t0: time.Now()}
	defer func() {
		if err != nil {
			m.close()
		}
	}()
	hr, _, _ := pCoInitializeEx.Call(0, coinitMulti)
	switch {
	case !failed(hr):
		m.coInit = true
	case uint32(hr) != rpcEChangedMode: // an STA thread can still use the free-threaded MFT
		return m, hrErr("CoInitializeEx", hr)
	}
	if err := startMF(); err != nil {
		return m, err
	}
	if hw {
		if err := m.openHardware(g); err != nil {
			return m, err
		}
	} else {
		var mft uintptr
		hr, _, _ = pCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidMSH264Encoder)), 0, clsctxInprocServer,
			uintptr(unsafe.Pointer(&iidIMFTransform)), uintptr(unsafe.Pointer(&mft)))
		if failed(hr) {
			return m, hrErr("H.264 encoder", hr)
		}
		m.mft = comObj(mft)
	}
	var codec uintptr
	if hr := m.mft.call(vQueryInterface, uintptr(unsafe.Pointer(&iidICodecAPI)), uintptr(unsafe.Pointer(&codec))); !failed(hr) {
		m.codec = comObj(codec)
		// Rate control has to be chosen before the media types are set.
		mode := uint32(0) // CBR
		if byQP {
			mode = 3 // quality
		}
		m.setUI4(codecAPIRateControlMode, mode)
		m.setBool(codecAPILowLatencyMode, true)
		m.setUI4(codecAPIBPictureCount, 0)
		m.setUI4(codecAPIGOPSize, 0x7fffffff) // key frames only on request: at 1080p one is ~1 MB, a visible hiccup
		m.setUI4(codecAPIMeanBitRate, uint32(bitrate))
		m.setBuffer(bitrate)
	}

	profile := uint32(h264ProfileBaseline)
	if high {
		profile = h264ProfileHigh
	}
	out, err := newMediaType(func(t comObj) error {
		return firstErr(
			setGUID(t, mfMTMajorType, mfMediaTypeVideo),
			setGUID(t, mfMTSubtype, mfVideoFormatH264),
			setU32(t, mfMTAvgBitrate, uint32(bitrate)),
			setU64(t, mfMTFrameSize, uint64(w)<<32|uint64(h)),
			setU64(t, mfMTFrameRate, uint64(m.fps)<<32|1),
			setU32(t, mfMTInterlaceMode, interlaceProgressive),
			setU64(t, mfMTPixelAspectRatio, 1<<32|1),
			setU32(t, mfMTMpeg2Profile, profile),
		)
	})
	if err != nil {
		return m, err
	}
	hr = m.mft.call(vSetOutputType, 0, uintptr(out), 0)
	out.release()
	if failed(hr) {
		return m, hrErr("H.264 output type", hr)
	}
	in, err := newMediaType(func(t comObj) error {
		return firstErr(
			setGUID(t, mfMTMajorType, mfMediaTypeVideo),
			setGUID(t, mfMTSubtype, mfVideoFormatNV12),
			setU64(t, mfMTFrameSize, uint64(w)<<32|uint64(h)),
			setU64(t, mfMTFrameRate, uint64(m.fps)<<32|1),
			setU32(t, mfMTInterlaceMode, interlaceProgressive),
			setU64(t, mfMTPixelAspectRatio, 1<<32|1),
		)
	})
	if err != nil {
		return m, err
	}
	hr = m.mft.call(vSetInputType, 0, uintptr(in), 0)
	in.release()
	if failed(hr) {
		return m, hrErr("H.264 input type", hr)
	}
	if err := m.readStreamInfo(); err != nil {
		return m, err
	}
	m.mft.call(vProcessMessage, mftMsgBeginStream, 0)
	m.mft.call(vProcessMessage, mftMsgStartOfStream, 0)
	return m, nil
}

// openHardware activates the first hardware H.264 encoder, or with g the one
// of that graphics chip, for pictures that are there already.
func (m *mfEncoder) openHardware(g *gpuDev) error {
	if err := pMFTEnumEx.Find(); err != nil {
		return err
	}
	type regType struct{ major, sub windows.GUID }
	in, out := regType{mfMediaTypeVideo, mfVideoFormatNV12}, regType{mfMediaTypeVideo, mfVideoFormatH264}
	var list uintptr
	var n uint32
	var hr uintptr
	if g == nil {
		hr, _, _ = pMFTEnumEx.Call(uintptr(unsafe.Pointer(&mftCategoryVideoEncoder)), mftEnumHardware,
			uintptr(unsafe.Pointer(&in)), uintptr(unsafe.Pointer(&out)), uintptr(unsafe.Pointer(&list)), uintptr(unsafe.Pointer(&n)))
	} else {
		var at comObj
		if hr, _, _ = pMFCreateAttributes.Call(uintptr(unsafe.Pointer(&at)), 1); failed(hr) {
			return hrErr("MFCreateAttributes", hr)
		}
		at.call(vSetBlob, uintptr(unsafe.Pointer(&mftEnumAdapterLUID)), uintptr(unsafe.Pointer(&g.luid)), 8)
		hr, _, _ = pMFTEnum2.Call(uintptr(unsafe.Pointer(&mftCategoryVideoEncoder)), mftEnumHardware,
			uintptr(unsafe.Pointer(&in)), uintptr(unsafe.Pointer(&out)), uintptr(at), uintptr(unsafe.Pointer(&list)), uintptr(unsafe.Pointer(&n)))
		at.release()
	}
	if failed(hr) {
		return hrErr("MFTEnumEx", hr)
	}
	if n == 0 {
		return errors.New("no hardware H.264 encoder")
	}
	defer pCoTaskMemFree.Call(list)
	err := errors.New("no usable hardware H.264 encoder")
	for _, act := range unsafe.Slice((*comObj)(uptr(list)), n) { // a laptop with two graphics chips has two
		if m.mft == 0 {
			var mft comObj
			if hr := act.call(vActivateObject, uintptr(unsafe.Pointer(&iidIMFTransform)), uintptr(unsafe.Pointer(&mft))); failed(hr) {
				err = hrErr("hardware encoder", hr)
			} else {
				m.mft = mft
			}
		}
		act.release()
	}
	if m.mft == 0 {
		return err
	}
	var at comObj
	if hr := m.mft.call(vGetAttributes, uintptr(unsafe.Pointer(&at))); failed(hr) {
		return hrErr("hardware encoder attributes", hr)
	}
	defer at.release()
	if err := setU32(at, mfTransformAsyncUnlock, 1); err != nil {
		return err
	}
	if hr := m.mft.call(vQueryInterface, uintptr(unsafe.Pointer(&iidIMFEventGen)), uintptr(unsafe.Pointer(&m.events))); failed(hr) {
		return hrErr("hardware encoder events", hr)
	}
	if g == nil {
		return nil
	}
	var aware uint32
	if at.call(vGetUINT32, uintptr(unsafe.Pointer(&mfSAD3D11Aware)), uintptr(unsafe.Pointer(&aware))); aware == 0 {
		return errors.New("the hardware encoder takes no pictures from the graphics chip")
	}
	var token uint32
	if hr, _, _ := pMFCreateDXGIDeviceMgr.Call(uintptr(unsafe.Pointer(&token)), uintptr(unsafe.Pointer(&m.mgr))); failed(hr) {
		return hrErr("MFCreateDXGIDeviceManager", hr)
	}
	if hr := m.mgr.call(vMgrResetDevice, uintptr(g.dev), uintptr(token)); failed(hr) {
		return hrErr("device manager", hr)
	}
	if hr := m.mft.call(vProcessMessage, mftMsgSetD3D, uintptr(m.mgr)); failed(hr) {
		return hrErr("hardware encoder on this graphics chip", hr)
	}
	return nil
}

// waitEvent blocks for the hardware encoder's next event and returns its type.
func (m *mfEncoder) waitEvent() (uint32, error) {
	var ev comObj
	if hr := m.events.call(vGetEvent, 0, uintptr(unsafe.Pointer(&ev))); failed(hr) {
		return 0, hrErr("hardware encoder event", hr)
	}
	defer ev.release()
	var typ uint32
	ev.call(vEventGetType, uintptr(unsafe.Pointer(&typ)))
	return typ, nil
}

// encodeAsync feeds one sample and waits for its output: with low latency
// mode each frame comes out before the next goes in.
func (m *mfEncoder) encodeAsync(sample comObj) ([]byte, error) {
	for m.wants == 0 {
		typ, err := m.waitEvent()
		if err != nil {
			return nil, err
		}
		if typ == meTransformInput {
			m.wants++
		}
	}
	m.wants--
	hr := m.mft.call(vProcessInput, 0, uintptr(sample), 0)
	for i := 0; i < 20 && uint32(hr) == mfENotAccepting; i++ { // some drivers ask for a picture a moment too early
		time.Sleep(time.Millisecond)
		hr = m.mft.call(vProcessInput, 0, uintptr(sample), 0)
	}
	if failed(hr) {
		return nil, hrErr("encode", hr)
	}
	for {
		typ, err := m.waitEvent()
		if err != nil {
			return nil, err
		}
		switch typ {
		case meTransformInput:
			m.wants++
		case meTransformOut:
			au, again, err := m.output(nil)
			if !again {
				return au, err
			}
		}
	}
}

func (m *mfEncoder) readStreamInfo() error {
	var info struct{ flags, size, align uint32 }
	if hr := m.mft.call(vGetOutputStreamInfo, 0, uintptr(unsafe.Pointer(&info))); failed(hr) {
		return hrErr("output stream info", hr)
	}
	m.provides = info.flags&mftProvidesSamples != 0
	m.outSize = max(info.size, uint32(m.w*m.h*2)) // compressed frames stay far below raw size
	m.outSample.release()
	m.outBuf.release()
	m.outSample, m.outBuf = 0, 0
	return nil
}

func (m *mfEncoder) close() {
	m.outSample.release()
	m.outBuf.release()
	m.events.release()
	m.codec.release()
	if m.events != 0 { // a hardware MFT keeps everything (65 MB) until it is told
		var sd comObj
		if hr := m.mft.call(vQueryInterface, uintptr(unsafe.Pointer(&iidIMFShutdown)), uintptr(unsafe.Pointer(&sd))); !failed(hr) {
			sd.call(vShutdown)
			sd.release()
		}
	}
	m.mft.release()
	m.mgr.release()
	if m.coInit {
		pCoUninitialize.Call()
	}
}

// setBuffer limits how much a sudden change of the whole screen may take at
// once. Measured: a graphics chip given 0.1 s spreads it over a few frames;
// the software encoder given less than about 0.5 s loses its rate control.
func (m *mfEncoder) setBuffer(bitrate int) {
	if m.events != 0 {
		bitrate /= 5
	}
	m.setUI4(codecAPIBufferSize, uint32(bitrate/2))
}

func (m *mfEncoder) setUI4(key windows.GUID, v uint32) {
	m.setValue(key, variant{vt: vtUI4, val: uint64(v)})
}

func (m *mfEncoder) setBool(key windows.GUID, b bool) {
	v := variant{vt: vtBool}
	if b {
		v.val = 0xFFFF // VARIANT_TRUE
	}
	m.setValue(key, v)
}

// setValue sets an ICodecAPI property. Failures are ignored: every property
// used here only tunes the encoder.
func (m *mfEncoder) setValue(key windows.GUID, v variant) {
	if m.codec != 0 {
		m.codec.call(vCodecSetValue, uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(&v)))
	}
}

func (m *mfEncoder) encode(r h264Req) ([]byte, error) {
	if m.byQP {
		m.setValue(codecAPIEncodeQP, variant{vt: vtUI8, val: uint64(r.qp)})
	} else if d := r.bitrate - m.bitrate; r.bitrate > 0 && (d*10 > m.bitrate || -d*10 > m.bitrate) { // >10% change
		m.bitrate = r.bitrate
		m.setUI4(codecAPIMeanBitRate, uint32(r.bitrate))
		m.setBuffer(r.bitrate)
	}
	if r.key {
		m.setUI4(codecAPIForceKeyFrame, 1)
	}
	sample, err := m.inputSample(r)
	if err != nil {
		return nil, err
	}
	if m.events != 0 {
		defer sample.release()
		return m.encodeAsync(sample)
	}
	hr := m.mft.call(vProcessInput, 0, uintptr(sample), 0)
	var au []byte
	if uint32(hr) == mfENotAccepting { // output pending: drain, then retry once
		if au, err = m.drain(au); err == nil {
			hr = m.mft.call(vProcessInput, 0, uintptr(sample), 0)
		}
	}
	sample.release()
	if err != nil {
		return nil, err
	}
	if failed(hr) {
		return nil, hrErr("encode", hr)
	}
	return m.drain(au)
}

func (m *mfEncoder) inputSample(r h264Req) (comObj, error) {
	n := m.w * m.h * 3 / 2
	var buf uintptr
	if r.tex != 0 {
		if hr, _, _ := pMFCreateDXGISurfaceBuf.Call(uintptr(unsafe.Pointer(&iidID3D11Texture2D)), uintptr(r.tex), 0, 0, uintptr(unsafe.Pointer(&buf))); failed(hr) {
			return 0, hrErr("MFCreateDXGISurfaceBuffer", hr)
		}
	} else if hr, _, _ := pMFCreateMemoryBuffer.Call(uintptr(n), uintptr(unsafe.Pointer(&buf))); failed(hr) {
		return 0, hrErr("MFCreateMemoryBuffer", hr)
	}
	b := comObj(buf)
	defer b.release() // the sample holds its own reference
	if r.tex == 0 {
		var p uintptr
		if hr := b.call(vBufLock, uintptr(unsafe.Pointer(&p)), 0, 0); failed(hr) {
			return 0, hrErr("buffer lock", hr)
		}
		copy(unsafe.Slice((*byte)(uptr(p)), n), r.nv12)
		b.call(vBufUnlock)
	}
	b.call(vBufSetCurrentLength, uintptr(n))
	var s uintptr
	if hr, _, _ := pMFCreateSample.Call(uintptr(unsafe.Pointer(&s))); failed(hr) {
		return 0, hrErr("MFCreateSample", hr)
	}
	sample := comObj(s)
	frame := int64(time.Second/100) / int64(m.fps) // 100 ns units
	sample.call(vAddBuffer, buf)
	sample.call(vSetSampleTime, uintptr(time.Since(m.t0)/100))
	sample.call(vSetSampleDuration, uintptr(frame))
	return sample, nil
}

// drain collects every output sample the software MFT has ready.
func (m *mfEncoder) drain(au []byte) ([]byte, error) {
	for i := 0; i < 16; i++ {
		var again bool
		var err error
		if au, again, err = m.output(au); err != nil || !again {
			return au, err
		}
	}
	return au, nil
}

// output appends one output sample to au. again: call it once more (there
// may be another sample, or the stream format was renegotiated).
func (m *mfEncoder) output(au []byte) (_ []byte, again bool, err error) {
	var ob struct {
		id     uint32
		sample uintptr
		status uint32
		events uintptr
	}
	if !m.provides {
		if m.outSample == 0 {
			var s, b uintptr
			if hr, _, _ := pMFCreateSample.Call(uintptr(unsafe.Pointer(&s))); failed(hr) {
				return au, false, hrErr("MFCreateSample", hr)
			}
			m.outSample = comObj(s)
			if hr, _, _ := pMFCreateMemoryBuffer.Call(uintptr(m.outSize), uintptr(unsafe.Pointer(&b))); failed(hr) {
				return au, false, hrErr("MFCreateMemoryBuffer", hr)
			}
			m.outBuf = comObj(b)
			m.outSample.call(vAddBuffer, b)
		}
		m.outBuf.call(vBufSetCurrentLength, 0)
		ob.sample = uintptr(m.outSample)
	}
	var status uint32
	hr := m.mft.call(vProcessOutput, 0, 1, uintptr(unsafe.Pointer(&ob)), uintptr(unsafe.Pointer(&status)))
	comObj(ob.events).release()
	switch {
	case uint32(hr) == mfENeedMoreInput:
		return au, false, nil
	case uint32(hr) == mfEStreamChange:
		if err := m.renegotiate(); err != nil {
			return au, false, err
		}
		return au, true, nil
	case failed(hr):
		return au, false, hrErr("encoder output", hr)
	}
	au = appendSampleBytes(au, comObj(ob.sample))
	if m.provides {
		comObj(ob.sample).release()
	}
	return au, m.events == 0, nil
}

// renegotiate accepts the output type the MFT proposes after a stream change.
func (m *mfEncoder) renegotiate() error {
	var t uintptr
	if hr := m.mft.call(vGetOutputAvailableType, 0, 0, uintptr(unsafe.Pointer(&t))); failed(hr) {
		return hrErr("output type after stream change", hr)
	}
	hr := m.mft.call(vSetOutputType, 0, t, 0)
	comObj(t).release()
	if failed(hr) {
		return hrErr("set output type after stream change", hr)
	}
	return m.readStreamInfo()
}

func appendSampleBytes(dst []byte, sample comObj) []byte {
	var buf uintptr
	if hr := sample.call(vConvertToContiguousBuffer, uintptr(unsafe.Pointer(&buf))); failed(hr) {
		return dst
	}
	b := comObj(buf)
	defer b.release()
	var p uintptr
	var maxLen, cur uint32
	if hr := b.call(vBufLock, uintptr(unsafe.Pointer(&p)), uintptr(unsafe.Pointer(&maxLen)), uintptr(unsafe.Pointer(&cur))); failed(hr) {
		return dst
	}
	dst = append(dst, withoutFiller(append([]byte(nil), unsafe.Slice((*byte)(uptr(p)), cur)...))...)
	b.call(vBufUnlock)
	return dst
}

func newMediaType(fill func(comObj) error) (comObj, error) {
	var t uintptr
	if hr, _, _ := pMFCreateMediaType.Call(uintptr(unsafe.Pointer(&t))); failed(hr) {
		return 0, hrErr("MFCreateMediaType", hr)
	}
	if err := fill(comObj(t)); err != nil {
		comObj(t).release()
		return 0, err
	}
	return comObj(t), nil
}

func setGUID(t comObj, key, val windows.GUID) error {
	if hr := t.call(vSetGUID, uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(&val))); failed(hr) {
		return hrErr("media type", hr)
	}
	return nil
}

func setU32(t comObj, key windows.GUID, v uint32) error {
	if hr := t.call(vSetUINT32, uintptr(unsafe.Pointer(&key)), uintptr(v)); failed(hr) {
		return hrErr("media type", hr)
	}
	return nil
}

func setU64(t comObj, key windows.GUID, v uint64) error {
	if hr := t.call(vSetUINT64, uintptr(unsafe.Pointer(&key)), uintptr(v)); failed(hr) {
		return hrErr("media type", hr)
	}
	return nil
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// bgraToNV12 converts a top-down BGRA picture (sw x sh) to NV12 (w x h, both
// even) with BT.709 limited-range coefficients, which is what viewers assume
// for a stream that doesn't say; the extra column/row of an
// odd source repeats the last one. Rows are split across the CPUs.
func bgraToNV12(dst, src []byte, sw, sh, w, h int) {
	uv := dst[w*h:]
	pairs := h / 2
	workers := min(runtime.GOMAXPROCS(0), pairs)
	var wg sync.WaitGroup
	for k := 0; k < workers; k++ {
		wg.Add(1)
		go func(p0, p1 int) {
			defer wg.Done()
			for p := p0; p < p1; p++ {
				for dy := 0; dy < 2; dy++ {
					y := 2*p + dy
					row := src[min(y, sh-1)*sw*4:][:sw*4]
					out := dst[y*w : y*w+w]
					for x := range out[:sw] {
						px := binary.LittleEndian.Uint32(row[x*4:])
						b, g, r := px&0xff, px>>8&0xff, px>>16&0xff
						out[x] = byte((47*r+157*g+16*b+128)>>8 + 16)
					}
					out[w-1] = out[sw-1]
				}
				r0 := src[min(2*p, sh-1)*sw*4:]
				r1 := src[min(2*p+1, sh-1)*sw*4:]
				out := uv[p*w : p*w+w]
				for x := 0; x < w; x += 2 {
					i, j := min(x, sw-1)*4, min(x+1, sw-1)*4
					b := int(r0[i]) + int(r0[j]) + int(r1[i]) + int(r1[j])
					g := int(r0[i+1]) + int(r0[j+1]) + int(r1[i+1]) + int(r1[j+1])
					r := int(r0[i+2]) + int(r0[j+2]) + int(r1[i+2]) + int(r1[j+2])
					out[x] = byte((-26*r-86*g+112*b+512)>>10 + 128)
					out[x+1] = byte((112*r-102*g-10*b+512)>>10 + 128)
				}
			}
		}(pairs*k/workers, pairs*(k+1)/workers)
	}
	wg.Wait()
}

// withoutFiller takes the padding (NAL type 12) out of an access unit, in place.
// AMD's encoders add it to hold a constant bitrate. It is never sent, but would
// count as sent: the link would look full, and pictures would be left out.
func withoutFiller(au []byte) []byte {
	start := []byte{0, 0, 1}
	out := au[:0]
	for from := 0; from < len(au); { // from: where a start code begins
		end, i := len(au), bytes.Index(au[from:], start)
		if i < 0 {
			return append(out, au[from:]...)
		}
		nal := from + i + 3
		if j := bytes.Index(au[nal:], start); j >= 0 {
			end = nal + j
			if end > nal && au[end-1] == 0 { // the next one's start code has four bytes
				end--
			}
		}
		if nal >= len(au) || au[nal]&0x1f != 12 {
			out = append(out, au[from:end]...)
		}
		from = end
	}
	return out
}
