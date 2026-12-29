package main

import (
	"math"
	"strings"
)

// Monitor describes one display in virtual-desktop pixel coordinates.
type Monitor struct {
	I       int  `json:"i"`
	X       int  `json:"x"`
	Y       int  `json:"y"`
	W       int  `json:"w"`
	H       int  `json:"h"`
	Primary bool `json:"primary"`
}

type keyCode struct {
	vk  uint16
	ext bool // needs KEYEVENTF_EXTENDEDKEY
}

var namedKeys = map[string]keyCode{
	"backspace": {0x08, false}, "tab": {0x09, false}, "enter": {0x0D, false}, "return": {0x0D, false},
	"shift": {0x10, false}, "control": {0x11, false}, "ctrl": {0x11, false}, "alt": {0x12, false},
	"pause": {0x13, false}, "capslock": {0x14, false}, "escape": {0x1B, false}, "esc": {0x1B, false},
	" ": {0x20, false}, "space": {0x20, false}, "spacebar": {0x20, false},
	"pageup": {0x21, true}, "pagedown": {0x22, true}, "end": {0x23, true}, "home": {0x24, true},
	"arrowleft": {0x25, true}, "arrowup": {0x26, true}, "arrowright": {0x27, true}, "arrowdown": {0x28, true},
	"left": {0x25, true}, "up": {0x26, true}, "right": {0x27, true}, "down": {0x28, true},
	"printscreen": {0x2C, true}, "insert": {0x2D, true}, "delete": {0x2E, true}, "del": {0x2E, true},
	"meta": {0x5B, true}, "win": {0x5B, true}, "os": {0x5B, true}, "super": {0x5B, true},
	"contextmenu": {0x5D, true}, "numlock": {0x90, true}, "scrolllock": {0x91, false},
	"audiovolumemute": {0xAD, false}, "audiovolumedown": {0xAE, false}, "audiovolumeup": {0xAF, false},
	"mediatracknext": {0xB0, false}, "mediatrackprevious": {0xB1, false}, "mediaplaypause": {0xB3, false}, "mediastop": {0xB2, false},
	"browserback": {0xA6, true}, "browserforward": {0xA7, true}, "browserrefresh": {0xA8, true}, "browserstop": {0xA9, true},
	"browsersearch": {0xAA, true}, "browserfavorites": {0xAB, true}, "browserhome": {0xAC, true},
	"altgraph": {0xA5, true}, // right Alt: without it AltGr+Q (@) arrives as Ctrl+Q
}

func init() {
	for i := 1; i <= 24; i++ {
		namedKeys["f"+itoa(i)] = keyCode{vk: uint16(0x6F + i)}
	}
}

// lookupNamedKey resolves DOM-style key names plus layout-independent
// letters and digits (so Ctrl+C works on any layout).
func lookupNamedKey(name string) (keyCode, bool) {
	if len(name) == 1 {
		c := name[0]
		switch {
		case c >= 'a' && c <= 'z':
			return keyCode{vk: uint16(c - 'a' + 'A')}, true
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			return keyCode{vk: uint16(c)}, true
		case c == ' ':
			return namedKeys[" "], true
		}
		return keyCode{}, false
	}
	k, ok := namedKeys[strings.ToLower(name)]
	return k, ok
}

func itoa(i int) string {
	if i < 10 {
		return string(rune('0' + i))
	}
	return itoa(i/10) + string(rune('0'+i%10))
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampF(v, lo, hi float64) float64 {
	if math.IsNaN(v) {
		return lo
	}
	return math.Max(lo, math.Min(hi, v))
}

// scaledSize returns the stream size for a monitor at a given scale, kept
// even (friendlier to JPEG chroma subsampling) and at least 16px.
func scaledSize(w, h int, scale float64) (int, int) {
	scale = clampF(scale, 0.25, 1)
	if scale >= 0.999 {
		return w, h
	}
	sw := int(math.Round(float64(w)*scale)) &^ 1
	sh := int(math.Round(float64(h)*scale)) &^ 1
	return max(sw, 16), max(sh, 16)
}
