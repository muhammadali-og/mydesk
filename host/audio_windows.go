//go:build windows

package main

// WASAPI loopback capture: what the default speakers play, converted by
// Windows to 48 kHz stereo 16-bit.

import (
	"context"
	"errors"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	clsidMMDeviceEnumerator = mustGUID("{bcde0395-e52f-467c-8e3d-c4579291692e}")
	iidIMMDeviceEnumerator  = mustGUID("{a95664d2-9614-4f35-a746-de8db63617e6}")
	iidIAudioClient         = mustGUID("{1cb9ad4c-dbfa-4c32-b178-c2f568a703b2}")
	iidIAudioCaptureClient  = mustGUID("{c8adbd64-e71e-48a0-a4de-185c395cd317}")
	pCoTaskMemFree          = ole32.NewProc("CoTaskMemFree")
)

const (
	vGetDefaultAudioEndpoint = 4
	vDeviceActivate          = 3
	vDeviceGetId             = 5
	vClientInitialize        = 3
	vClientStart             = 10
	vClientStop              = 11
	vClientGetService        = 14
	vCaptureGetBuffer        = 3
	vCaptureReleaseBuffer    = 4
	vCaptureNextPacketSize   = 5

	audclntLoopback       = 0x00020000
	audclntAutoConvertPCM = 0x80000000
	audclntDefaultQuality = 0x08000000
	audclntBufferSilent   = 0x2

	audioDeviceCheck = 2 * time.Second // follow a change of the default speakers
	audioDeviceTries = 5               // failures in a row to open one before giving up
)

var errAudioDeviceChanged = errors.New("the default speakers changed")

// captureAudio calls push with s16le stereo 48 kHz sound until ctx ends or
// push fails. It follows the default output device.
func captureAudio(ctx context.Context, push func(pcm []byte) error) error {
	runtime.LockOSThread() // the COM apartment belongs to this thread
	defer runtime.UnlockOSThread()
	if hr, _, _ := pCoInitializeEx.Call(0, coinitMulti); !failed(hr) {
		defer pCoUninitialize.Call()
	}
	var enum comObj
	if hr, _, _ := pCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enum))); failed(hr) {
		return hrErr("audio devices", hr)
	}
	defer enum.release()
	for fails := 0; ; {
		opened, err := captureDevice(ctx, enum, push)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var pe pushError
		if errors.As(err, &pe) {
			return pe.err
		}
		if fails++; opened {
			fails = 0 // unplugged or switched: open the new default
		} else if fails >= audioDeviceTries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// pushError marks an error of the receiver, not of the device.
type pushError struct{ err error }

func (e pushError) Error() string { return e.err.Error() }

func captureDevice(ctx context.Context, enum comObj, push func([]byte) error) (opened bool, err error) {
	dev, id, err := defaultSpeakers(enum)
	if err != nil {
		return false, err
	}
	defer dev.release()
	var client, capt comObj
	if hr := dev.call(vDeviceActivate, uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxInprocServer, 0, uintptr(unsafe.Pointer(&client))); failed(hr) {
		return false, hrErr("open speakers", hr)
	}
	defer client.release()
	// WAVEFORMATEX: PCM, 2 channels, 48 kHz, 16 bit
	format := [9]uint16{1, 2, audioRate & 0xffff, audioRate >> 16, audioRate * 4 & 0xffff, audioRate * 4 >> 16, 4, 16, 0}
	const buffer = 200 * int64(time.Millisecond/100) // in 100 ns units
	if hr := client.call(vClientInitialize, 0, audclntLoopback|audclntAutoConvertPCM|audclntDefaultQuality,
		uintptr(buffer), 0, uintptr(unsafe.Pointer(&format)), 0); failed(hr) {
		return false, hrErr("start loopback capture", hr)
	}
	if hr := client.call(vClientGetService, uintptr(unsafe.Pointer(&iidIAudioCaptureClient)), uintptr(unsafe.Pointer(&capt))); failed(hr) {
		return false, hrErr("audio capture service", hr)
	}
	defer capt.release()
	if hr := client.call(vClientStart); failed(hr) {
		return false, hrErr("start capture", hr)
	}
	defer client.call(vClientStop)

	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	checked := time.Now()
	var pcm []byte
	for {
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-tick.C:
		}
		pcm = pcm[:0]
		for {
			var data uintptr
			var frames, flags, next uint32
			if hr := capt.call(vCaptureNextPacketSize, uintptr(unsafe.Pointer(&next))); failed(hr) {
				return true, hrErr("read sound", hr)
			}
			if next == 0 {
				break
			}
			if hr := capt.call(vCaptureGetBuffer, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)),
				uintptr(unsafe.Pointer(&flags)), 0, 0); failed(hr) {
				return true, hrErr("read sound", hr)
			}
			if n := int(frames) * 4; flags&audclntBufferSilent != 0 || data == 0 {
				pcm = append(pcm, make([]byte, n)...)
			} else {
				pcm = append(pcm, unsafe.Slice((*byte)(uptr(data)), n)...)
			}
			capt.call(vCaptureReleaseBuffer, uintptr(frames))
		}
		if len(pcm) > 0 {
			if err := push(pcm); err != nil {
				return true, pushError{err}
			}
		}
		if time.Since(checked) >= audioDeviceCheck {
			checked = time.Now()
			if d, now, err := defaultSpeakers(enum); err == nil {
				d.release()
				if now != id {
					return true, errAudioDeviceChanged
				}
			}
		}
	}
}

func defaultSpeakers(enum comObj) (dev comObj, id string, err error) {
	if hr := enum.call(vGetDefaultAudioEndpoint, 0, 0, uintptr(unsafe.Pointer(&dev))); failed(hr) { // eRender, eConsole
		return 0, "", hrErr("no speakers", hr)
	}
	var p uintptr
	if hr := dev.call(vDeviceGetId, uintptr(unsafe.Pointer(&p))); failed(hr) {
		dev.release()
		return 0, "", hrErr("speaker id", hr)
	}
	defer pCoTaskMemFree.Call(p)
	return dev, windows.UTF16PtrToString((*uint16)(uptr(p))), nil
}
