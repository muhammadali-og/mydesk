package main

import (
	"errors"
	"testing"
	"time"
	"unsafe"
)

func TestPickMode(t *testing.T) {
	if s := unsafe.Sizeof(devMode{}); s != 220 {
		t.Fatalf("DEVMODEW is %d bytes, want 220", s)
	}
	var modes []devMode
	for _, m := range [][2]uint32{{640, 480}, {800, 600}, {1024, 768}, {1280, 720}, {1280, 1024}, {1366, 768}, {1600, 900}, {1920, 1080}} {
		modes = append(modes, devMode{W: m[0], H: m[1]})
	}
	for _, c := range []struct{ w, h, wantW, wantH int }{
		{1920, 1080, 1920, 1080}, // full screen
		{1920, 1017, 1600, 900},  // maximized window: the largest that fits
		{1300, 1100, 1280, 1024},
		{3000, 2000, 1920, 1080}, // larger than anything on offer
		{1084, 681, 1024, 768},   // nothing usable fits: this one shrinks least
		{400, 900, 1024, 768},    // a phone held upright
	} {
		m, ok := pickMode(modes, c.w, c.h)
		if !ok || int(m.W) != c.wantW || int(m.H) != c.wantH {
			t.Errorf("%dx%d: %dx%d %v, want %dx%d", c.w, c.h, m.W, m.H, ok, c.wantW, c.wantH)
		}
	}
	if _, ok := pickMode(modes[:2], 800, 600); ok {
		t.Error("a resolution too small for Windows was chosen")
	}
}

// Windows refuses while the PC is locked: the old resolution must still come
// back later. Nothing here changes the real one.
func TestRestoreScreenTriesAgain(t *testing.T) {
	mons := listMonitors()
	if len(mons) == 0 {
		t.Skip("no monitor")
	}
	dev, err := displayDevice(mons[0])
	if err != nil {
		t.Skip(err)
	}
	change, gap := changeDisplay, restoreGap
	defer func() { changeDisplay, restoreGap = change, gap }()
	restoreGap = 5 * time.Millisecond
	calls, done := 0, make(chan bool)
	changeDisplay = func(_ string, m *devMode, _ uintptr) error {
		if calls++; calls <= 3 {
			return errors.New("locked")
		}
		if m != nil {
			close(done)
		}
		return nil
	}
	f := &screenFit
	owner := new(int)
	f.mu.Lock()
	f.owner, f.dev, f.prev = owner, dev, devMode{W: 1, H: 1}
	f.mu.Unlock()
	unfitScreen(owner)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the resolution was never restored")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dev != "" || f.owner != nil {
		t.Fatalf("still changed: %q", f.dev)
	}
}

// Asks Windows whether it would accept the chosen resolution, without changing it.
func TestDisplayModesAreAccepted(t *testing.T) {
	mons := listMonitors()
	if len(mons) == 0 {
		t.Skip("no monitor")
	}
	dev, err := displayDevice(mons[0])
	if err != nil {
		t.Skip(err)
	}
	now, ok := displayMode(dev, enumCurrentSettings)
	if !ok || int(now.W) != mons[0].W || int(now.H) != mons[0].H {
		t.Skipf("current mode %dx%d, monitor %+v", now.W, now.H, mons[0])
	}
	modes := displayModes(dev, now)
	m, ok := pickMode(modes, int(now.W)*95/100, int(now.H)*95/100)
	if !ok {
		t.Skip("only one resolution")
	}
	m.Fields = dmSizeFields
	if err := changeDisplay(dev, &m, cdsTest); err != nil {
		t.Errorf("%s %dx%d@%d: %v", dev, m.W, m.H, m.Frequency, err)
	}
	t.Logf("%s: %d sizes, now %dx%d@%d, a slightly smaller window gets %dx%d@%d", dev, len(modes), now.W, now.H, now.Frequency, m.W, m.H, m.Frequency)
}
