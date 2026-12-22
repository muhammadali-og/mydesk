package main

import "testing"

func TestCursorImage(t *testing.T) {
	for name, id := range map[string]uintptr{"arrow": 32512, "text": 32513, "hand": 32649} {
		h, _, _ := user32TR.NewProc("LoadCursorW").Call(0, id)
		img, hx, hy := cursorImage(h)
		if img == nil {
			t.Fatalf("%s: no image", name)
		}
		solid, clear, dark, light := 0, 0, 0, 0
		for i := 0; i < len(img.Pix); i += 4 {
			switch a := img.Pix[i+3]; {
			case a == 0:
				clear++
			case a > 100: // an outline may be partly see-through
				solid++
				if img.Pix[i] < 64 {
					dark++
				} else if img.Pix[i] > 192 {
					light++
				}
			}
		}
		if solid < 20 || clear < solid || dark == 0 || light == 0 {
			t.Errorf("%s: %v solid %d clear %d dark %d light %d", name, img.Rect, solid, clear, dark, light)
		}
		if hx < 0 || hy < 0 || hx >= img.Rect.Dx() || hy >= img.Rect.Dy() {
			t.Errorf("%s: hot spot %d,%d", name, hx, hy)
		}
	}
}

func TestCursorFromPair(t *testing.T) {
	// one pixel each: clear, red, half black, inverting
	black := []byte{0, 0, 0, 0, 0, 0, 255, 0, 0, 0, 0, 0, 255, 255, 255, 0}
	white := []byte{255, 255, 255, 0, 0, 0, 255, 0, 127, 127, 127, 0, 0, 0, 0, 0}
	got := cursorFromPair(black, white, 4, 1).Pix
	want := []byte{0, 0, 0, 0, 255, 0, 0, 255, 0, 0, 0, 128, 0, 0, 0, 255}
	if string(got) != string(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
