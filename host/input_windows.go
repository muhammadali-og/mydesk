//go:build windows

package main

import (
	"time"
	"unicode"
	"unicode/utf16"
	"unsafe"
)

// Variables, so that tests see the input instead of the PC getting it.
var (
	sendMouse = func(flags uint32, data int32) {
		in := mouseINPUT{Type: inputMouse, Mi: mouseInputW{Flags: flags, MouseData: uint32(data)}}
		pSendInput.Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
	}
	sendKey = func(vk, scan uint16, flags uint32) {
		in := keybdINPUT{Type: inputKeyboard, Ki: keybdInputW{Vk: vk, Scan: scan, Flags: flags}}
		pSendInput.Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
	}
	moveMouse = mouseMoveTo
)

// mouseMoveTo moves the pointer as real mouse input (SendInput, absolute on
// the virtual desktop). SetCursorPos alone is not mouse input to Windows: a
// pointer hidden since a keyboard-only sign-in stays hidden (so it is missing
// from the picture), and hover effects can be skipped. SetCursorPos remains
// the fallback when the injected move did not land (UIPI, display change).
func mouseMoveTo(x, y int) {
	vx, _, _ := pGetSystemMetrics.Call(smXVirtualScreen)
	vy, _, _ := pGetSystemMetrics.Call(smYVirtualScreen)
	vw, _, _ := pGetSystemMetrics.Call(smCXVirtualScreen)
	vh, _, _ := pGetSystemMetrics.Call(smCYVirtualScreen)
	if w, h := int(int32(vw)), int(int32(vh)); w > 0 && h > 0 {
		in := mouseINPUT{Type: inputMouse, Mi: mouseInputW{
			Dx:    absMouseCoord(x, int(int32(vx)), w),
			Dy:    absMouseCoord(y, int(int32(vy)), h),
			Flags: mouseMove | mouseAbsolute | mouseVirtualDesk,
		}}
		pSendInput.Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
		if cx, cy := cursorPos(); cx == x && cy == y {
			return
		}
	}
	pSetCursorPos.Call(uintptr(x), uintptr(y))
}

// absMouseCoord converts a screen pixel to SendInput's 0..65535 scale over a
// virtual desktop axis starting at origin with size pixels. Windows maps a
// value v back to origin + v*size/65536 (rounded down), so round up here to
// land on the exact pixel.
func absMouseCoord(p, origin, size int) int32 {
	v := ((p-origin)*65536 + size - 1) / size
	return int32(clampInt(v, 0, 65535))
}

func cursorPos() (int, int) {
	var p pointW
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&p)))
	return int(p.X), int(p.Y)
}

// doubleClick is how close in time and place Windows takes two presses for a double-click.
var doubleClick = func() (time.Duration, int, int) {
	ms, _, _ := pGetDoubleClickTime.Call()
	w, _, _ := pGetSystemMetrics.Call(smCXDoubleClk)
	h, _, _ := pGetSystemMetrics.Call(smCYDoubleClk)
	return time.Duration(ms) * time.Millisecond, int(int32(w)), int(int32(h))
}

// mouseButton presses or releases button b (0 left, 1 middle, 2 right, 3 back, 4 forward).
func mouseButton(b int, down bool) {
	if s, _, _ := pGetSystemMetrics.Call(smSwapButton); s != 0 && (b == 0 || b == 2) {
		b = 2 - b // SendInput presses the physical buttons, which Windows then swaps
	}
	var f uint32
	var data int32
	switch b {
	case 0:
		f = pick(down, mouseLeftDown, mouseLeftUp)
	case 1:
		f = pick(down, mouseMiddleDown, mouseMiddleUp)
	case 2:
		f = pick(down, mouseRightDown, mouseRightUp)
	case 3, 4:
		f, data = pick(down, mouseXDown, mouseXUp), int32(b-2) // XBUTTON1, XBUTTON2
	default:
		return
	}
	sendMouse(f, data)
}

// mouseClick stops at the first press that ok refuses.
func mouseClick(b, n int, ok func() bool) {
	if n < 1 {
		n = 1
	}
	if n > 3 {
		n = 3
	}
	for i := 0; i < n && ok(); i++ {
		mouseButton(b, true)
		mouseButton(b, false)
		if i < n-1 {
			time.Sleep(30 * time.Millisecond)
		}
	}
}

// mouseScroll: positive dy scrolls content down (Windows wheel is the
// opposite sign); positive dx scrolls right.
func mouseScroll(dx, dy int) {
	if dy != 0 {
		sendMouse(mouseWheel, int32(clampInt(-dy, -1200, 1200)))
	}
	if dx != 0 {
		sendMouse(mouseHWheel, int32(clampInt(dx, -1200, 1200)))
	}
}

func keyEvent(k keyCode, down bool) {
	scan, _, _ := pMapVirtualKeyW.Call(uintptr(k.vk), 0)
	flags := uint32(0)
	if k.ext {
		flags |= keyExtended
	}
	if !down {
		flags |= keyUp
	}
	sendKey(k.vk, uint16(scan), flags)
}

// resolveKey maps a DOM key name to a virtual key. Single characters not in
// the table are resolved through the active keyboard layout.
func resolveKey(name string) (keyCode, bool) {
	if k, ok := lookupNamedKey(name); ok {
		return k, true
	}
	r := []rune(name)
	if len(r) != 1 || r[0] > 0xFFFF {
		return keyCode{}, false
	}
	res, _, _ := pVkKeyScanW.Call(uintptr(r[0]))
	if int16(res) == -1 {
		return keyCode{}, false
	}
	return keyCode{vk: uint16(res & 0xFF)}, true
}

var capsLock = func() bool { s, _, _ := pGetKeyState.Call(0x14); return s&1 != 0 }

// pressGives reports whether the key of r gives r here, with Shift held or not.
func pressGives(r rune, shift bool) bool {
	if r > 0xFFFF {
		return false
	}
	res, _, _ := pVkKeyScanW.Call(uintptr(r))
	return int16(res) != -1 && res>>8&7 == uintptr(pick(shift != (unicode.IsLetter(r) && capsLock()), 1, 0))
}

// pressKey presses and releases one key, if ok; unknown ones are typed as
// text, so any symbol on the phone keyboard works.
func pressKey(name string, ok func() bool) {
	k, named := lookupNamedKey(name)
	if !named {
		typeText(name, ok)
	} else if ok() {
		tapKey(k)
	}
}

func tapKey(k keyCode) {
	keyEvent(k, true)
	keyEvent(k, false)
}

func keyCombo(names []string) {
	codes := make([]keyCode, 0, len(names))
	for _, n := range names {
		if k, ok := resolveKey(n); ok {
			codes = append(codes, k)
		}
	}
	for _, k := range codes {
		keyEvent(k, true)
	}
	for i := len(codes) - 1; i >= 0; i-- {
		keyEvent(codes[i], false)
	}
}

// typeText injects text as unicode key events (layout independent), up to the
// first character that ok refuses.
func typeText(s string, ok func() bool) {
	for _, r := range s {
		if !ok() {
			return
		}
		switch r {
		case '\n':
			tapKey(namedKeys["enter"])
			continue
		case '\r':
			continue
		case '\t':
			tapKey(namedKeys["tab"])
			continue
		case '\b':
			tapKey(namedKeys["backspace"])
			continue
		}
		for _, u := range utf16.Encode([]rune{r}) {
			sendKey(0, u, keyUnicode)
			sendKey(0, u, keyUnicode|keyUp)
		}
	}
}

func lockWorkstation() { pLockWorkStation.Call() }

func pick(c bool, a, b uint32) uint32 {
	if c {
		return a
	}
	return b
}
