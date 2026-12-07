//go:build windows

package main

import "testing"

// Windows maps an absolute SendInput value v to origin + v*size/65536
// (rounded down); every pixel must survive the round trip.
func TestAbsMouseCoordRoundTrip(t *testing.T) {
	for _, ax := range []struct{ origin, size int }{
		{0, 1920}, {0, 1080}, {-1920, 3840}, {0, 1366}, {-1280, 5120}, {0, 7}, {0, 1},
	} {
		for p := ax.origin; p < ax.origin+ax.size; p++ {
			v := int(absMouseCoord(p, ax.origin, ax.size))
			if v < 0 || v > 65535 {
				t.Fatalf("axis %+v pixel %d: value %d out of range", ax, p, v)
			}
			if back := ax.origin + v*ax.size/65536; back != p {
				t.Fatalf("axis %+v pixel %d -> %d -> %d", ax, p, v, back)
			}
		}
	}
	if v := absMouseCoord(-5000, 0, 1920); v != 0 {
		t.Fatalf("left of the desktop clamps to 0, got %d", v)
	}
	if v := absMouseCoord(99999, 0, 1920); v != 65535 {
		t.Fatalf("right of the desktop clamps to 65535, got %d", v)
	}
}
