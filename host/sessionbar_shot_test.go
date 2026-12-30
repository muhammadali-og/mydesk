package main

import (
	"image"
	"image/color"
	"image/png"
	"os"
	"testing"
	"time"
)

// Draws the bar into a PNG: MYDESK_BAR_SHOT=out.png (run it on a hidden desktop).
func TestSessionBarShot(t *testing.T) {
	out := os.Getenv("MYDESK_BAR_SHOT")
	if out == "" {
		t.Skip("set MYDESK_BAR_SHOT")
	}
	ended := make(chan []string, 1)
	b := startSessionBar(func() {}, func(s []string) { ended <- s })
	if b == nil {
		t.Fatal("no bar")
	}
	defer b.Close()
	b.Set([]frontSession{{"s1", "Ali's Galaxy S23 Ultra", true, os.Getenv("MYDESK_BAR_ADMIN") != "", time.Now().Unix() - 760}})
	time.Sleep(700 * time.Millisecond)
	img := image.NewRGBA(image.Rect(0, 0, b.w, b.h)) // premultiplied, as the bar's own picture is
	for i := 0; i < b.w*b.h; i++ {
		img.Set(i%b.w, i/b.w, color.RGBA{b.pix[i*4+2], b.pix[i*4+1], b.pix[i*4], b.pix[i*4+3]})
	}
	f, _ := os.Create(out)
	defer f.Close()
	png.Encode(f, img)

	end, _ := b.buttons() // a click on Disconnect
	pt := uintptr(end.Left+5) | uintptr(end.Top+5)<<16
	pTrPostMessage.Call(b.hwnd, wmLButtonUp, 0, pt)
	select {
	case s := <-ended:
		if len(s) != 1 || s[0] != "s1" {
			t.Errorf("ended %v", s)
		}
	case <-time.After(2 * time.Second):
		t.Error("Disconnect did nothing")
	}
	b.Set(nil)
	time.Sleep(200 * time.Millisecond)
	if v, _, _ := user32TR.NewProc("IsWindowVisible").Call(b.hwnd); v != 0 {
		t.Error("still shown without a session")
	}
}
