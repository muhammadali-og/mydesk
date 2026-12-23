package main

// "Match my window": the monitor a viewer looks at takes the resolution that
// fits the viewer's window best, so the picture needs no shrinking. The change
// is temporary (CDS_FULLSCREEN: Windows itself undoes it when this process
// ends, however it ends) and is undone when the session is over.
// shortcut: only the resolutions the monitor offers, a free size needs a signed display driver.

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	pEnumDisplaySettings   = user32.NewProc("EnumDisplaySettingsW")
	pChangeDisplaySettings = user32.NewProc("ChangeDisplaySettingsExW")
	pMonitorFromRect       = user32.NewProc("MonitorFromRect")
)

const (
	enumCurrentSettings = 0xFFFFFFFF
	cdsTest             = 2
	cdsFullscreen       = 4
	dmSizeFields        = 0x40000 | 0x80000 | 0x100000 | 0x400000 // bits, width, height, frequency
	fitMinW, fitMinH    = 1024, 720                               // below this Windows' own dialogs don't fit
)

// devMode is DEVMODEW for a display.
type devMode struct {
	DeviceName                 [32]uint16
	SpecVersion, DriverVersion uint16
	Size, DriverExtra          uint16
	Fields                     uint32
	X, Y                       int32
	Orientation, FixedOutput   uint32
	_                          [5]int16
	FormName                   [32]uint16
	LogPixels                  uint16
	BitsPerPel, W, H           uint32
	Flags, Frequency           uint32
	_                          [8]uint32
}

type monitorInfoEx struct {
	monitorInfo
	Device [32]uint16
}

func newDevMode() (m devMode) {
	m.Size = uint16(unsafe.Sizeof(m))
	return
}

var screenFit struct {
	mu    sync.Mutex
	owner any     // the session that asked last
	dev   string  // "" = nothing changed
	prev  devMode // before the first change
	retry *time.Timer
}

// displayDevice names the monitor, "\\.\DISPLAY1".
func displayDevice(mon Monitor) (string, error) {
	var mi monitorInfoEx
	mi.Size = uint32(unsafe.Sizeof(mi))
	r := rectW{int32(mon.X), int32(mon.Y), int32(mon.X + mon.W), int32(mon.Y + mon.H)}
	h, _, _ := pMonitorFromRect.Call(uintptr(unsafe.Pointer(&r)), 0)
	if h == 0 {
		return "", errors.New("this monitor is gone")
	}
	if ok, _, _ := pGetMonitorInfoW.Call(h, uintptr(unsafe.Pointer(&mi))); ok == 0 {
		return "", errors.New("this monitor is gone")
	}
	return syscall.UTF16ToString(mi.Device[:]), nil
}

func displayMode(dev string, n uint32) (devMode, bool) {
	name, _ := syscall.UTF16PtrFromString(dev)
	m := newDevMode()
	r, _, _ := pEnumDisplaySettings.Call(uintptr(unsafe.Pointer(name)), uintptr(n), uintptr(unsafe.Pointer(&m)))
	return m, r != 0
}

// displayModes lists what the monitor offers in its colour depth, one per
// size: the refresh rate closest to today's.
func displayModes(dev string, now devMode) (out []devMode) {
	seen := map[[2]uint32]int{}
	off := func(m devMode) int {
		return max(int(m.Frequency)-int(now.Frequency), int(now.Frequency)-int(m.Frequency))
	}
	for n := uint32(0); n < 5000; n++ {
		m, ok := displayMode(dev, n)
		if !ok {
			break
		}
		if m.BitsPerPel != now.BitsPerPel {
			continue
		}
		k := [2]uint32{m.W, m.H}
		if i, dup := seen[k]; !dup {
			seen[k] = len(out)
			out = append(out, m)
		} else if off(m) < off(out[i]) {
			out[i] = m
		}
	}
	return out
}

// pickMode chooses the resolution for a window of w x h pixels: the largest
// that fits into it, else the one that has to shrink least.
func pickMode(modes []devMode, w, h int) (best devMode, ok bool) {
	var score float64
	for _, m := range modes {
		if m.W < fitMinW || m.H < fitMinH {
			continue
		}
		s := min(float64(w)/float64(m.W), float64(h)/float64(m.H)) // below 1: it is shrunk by this much
		if s >= 1 {
			s = 1 + float64(m.W)*float64(m.H)
		}
		if s > score {
			best, score, ok = m, s, true
		}
	}
	return
}

var changeDisplay = func(dev string, m *devMode, flags uintptr) error { // replaced in tests
	name, _ := syscall.UTF16PtrFromString(dev)
	r, _, _ := pChangeDisplaySettings.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(m)), 0, flags, 0)
	if r != 0 {
		return fmt.Errorf("Windows refused this resolution (%d)", int32(r))
	}
	return nil
}

// canFitScreen: does the monitor offer more than one usable resolution?
func canFitScreen(mon Monitor) bool {
	dev, err := displayDevice(mon)
	if err != nil {
		return false
	}
	now, ok := displayMode(dev, enumCurrentSettings)
	n := 0
	for _, m := range displayModes(dev, now) {
		if m.W >= fitMinW && m.H >= fitMinH {
			n++
		}
	}
	return ok && n > 1
}

// fitScreen gives mon the resolution that suits a window of w x h pixels, for
// one owner (a session), and returns it.
func fitScreen(owner any, mon Monitor, w, h int) (int, int, error) {
	f := &screenFit
	f.mu.Lock()
	defer f.mu.Unlock()
	dev, err := displayDevice(mon)
	if err != nil {
		return 0, 0, err
	}
	if f.dev != "" && f.dev != dev { // the viewer went to another monitor
		if restoreScreen(); f.dev != "" {
			return 0, 0, errors.New("the other monitor can't get its resolution back right now")
		}
	}
	now, ok := displayMode(dev, enumCurrentSettings)
	if !ok {
		return 0, 0, errors.New("the resolution of this monitor can't be read")
	}
	m, ok := pickMode(displayModes(dev, now), w, h)
	if !ok {
		return 0, 0, errors.New("this monitor offers no other resolution")
	}
	if m.W != now.W || m.H != now.H {
		m.Fields = dmSizeFields
		if err := changeDisplay(dev, &m, cdsTest); err != nil {
			return 0, 0, err
		}
		if err := changeDisplay(dev, &m, cdsFullscreen); err != nil {
			return 0, 0, err
		}
		if f.dev == "" {
			f.dev, f.prev = dev, now
		}
	}
	f.owner = owner
	return int(m.W), int(m.H), nil
}

// unfitScreen undoes the owner's change; one that another session has taken
// over stays.
func unfitScreen(owner any) {
	screenFit.mu.Lock()
	defer screenFit.mu.Unlock()
	if screenFit.owner == owner {
		restoreScreen()
	}
}

var restoreGap = 2 * time.Second

// restoreScreen, with screenFit.mu held. Windows refuses while the PC is locked
// or shows a UAC prompt: it is tried again until it works, unless a session
// takes the monitor over.
func restoreScreen() {
	f := &screenFit
	f.owner = nil
	if f.dev == "" {
		return
	}
	done := false
	onInputDesktop(func() {
		done = changeDisplay(f.dev, nil, 0) == nil                                                                      // the resolution the person set
		if now, ok := displayMode(f.dev, enumCurrentSettings); done && ok && (now.W != f.prev.W || now.H != f.prev.H) { // it was a temporary one
			f.prev.Fields = dmSizeFields
			done = changeDisplay(f.dev, &f.prev, cdsFullscreen) == nil
		}
	})
	if _, there := displayMode(f.dev, enumCurrentSettings); done || !there {
		f.dev = ""
		return
	}
	if f.retry != nil {
		f.retry.Stop()
	}
	f.retry = time.AfterFunc(restoreGap, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.owner == nil {
			restoreScreen()
		}
	})
}
