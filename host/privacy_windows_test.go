package main

import (
	"os"
	"testing"
	"time"
	"unsafe"
)

// Turns privacy mode on for real: this PC's screen goes black and its own
// input is blocked for about two seconds, so it runs only on request.
//
//	set MYDESK_TEST_PRIVACY=1
func TestPrivacyCoverIsNotCaptured(t *testing.T) {
	if os.Getenv("MYDESK_TEST_PRIVACY") == "" {
		t.Skip("MYDESK_TEST_PRIVACY not set (blacks out this PC's screen for ~2 s)")
	}
	setDPIAware()
	mon := listMonitors()[0]
	shot := func() []byte { // whichever method the capturer picks
		c, err := newCapturer(mon, 1)
		if err != nil {
			t.Fatal(err)
		}
		defer c.close()
		var pix []byte
		for i := 0; i < 10; i++ { // desktop duplication may need a first real frame
			if pix, err = c.grab(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(30 * time.Millisecond)
		}
		return append([]byte(nil), pix...)
	}
	dark := func(p []byte) float64 { // share of near-black pixels
		n := 0
		for i := 0; i < len(p); i += 4 {
			if p[i] < 8 && p[i+1] < 8 && p[i+2] < 8 {
				n++
			}
		}
		return float64(n) / float64(len(p)/4)
	}
	before := dark(shot())

	owner := new(int)
	if err := setPrivacy(owner, true); err != nil {
		if err == errPrivacyUnsupported {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	defer setPrivacy(owner, false)
	if !privacyActive() {
		t.Fatal("privacy not active")
	}
	time.Sleep(400 * time.Millisecond) // let the covers paint
	fw := user32TR.NewProc("FindWindowW")
	vis := user32TR.NewProc("IsWindowVisible")
	if h, _, _ := fw.Call(uintptr(unsafe.Pointer(pvClass)), 0); h == 0 {
		t.Fatal("no cover window")
	} else if r, _, _ := vis.Call(h); r == 0 {
		t.Fatal("cover window not visible")
	}
	after := dark(shot())
	t.Logf("near-black share of the captured screen: %.2f before, %.2f with privacy on", before, after)
	if after > before+0.2 {
		t.Fatal("the black cover shows up in the capture")
	}

	// Injected input (the remote session's) still works.
	x0, y0 := mon.X+mon.W/3, mon.Y+mon.H/3
	mouseMoveTo(x0, y0)
	time.Sleep(100 * time.Millisecond)
	var p struct{ X, Y int32 }
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&p)))
	if int(p.X) != x0 || int(p.Y) != y0 {
		t.Fatalf("injected mouse move blocked: cursor at %d,%d, want %d,%d", p.X, p.Y, x0, y0)
	}

	setPrivacy(owner, false)
	if privacyActive() {
		t.Fatal("privacy still active")
	}
}
