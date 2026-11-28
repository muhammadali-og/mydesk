//go:build windows

package main

import (
	"time"
	"unicode/utf16"
	"unsafe"
)

func sendMouse(flags uint32, data int32) {
	in := mouseINPUT{Type: inputMouse, Mi: mouseInputW{Flags: flags, MouseData: uint32(data)}}
	pSendInput.Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
}

func sendKey(vk, scan uint16, flags uint32) {
	in := keybdINPUT{Type: inputKeyboard, Ki: keybdInputW{Vk: vk, Scan: scan, Flags: flags}}
	pSendInput.Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
}

func mouseMoveTo(x, y int) {
	pSetCursorPos.Call(uintptr(x), uintptr(y))
}

func cursorPos() (int, int) {
	var p pointW
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&p)))
	return int(p.X), int(p.Y)
}

// mouseButton presses or releases button b (0 left, 1 middle, 2 right).
func mouseButton(b int, down bool) {
	var f uint32
	switch b {
	case 1:
		f = pick(down, mouseMiddleDown, mouseMiddleUp)
	case 2:
		f = pick(down, mouseRightDown, mouseRightUp)
	default:
		f = pick(down, mouseLeftDown, mouseLeftUp)
	}
	sendMouse(f, 0)
}

func mouseClick(b, n int) {
	if n < 1 {
		n = 1
	}
	if n > 3 {
		n = 3
	}
	for i := 0; i < n; i++ {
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

// pressKey presses and releases one key; unknown single characters are typed
// as unicode so any symbol on the phone keyboard works.
func pressKey(name string) {
	if k, ok := lookupNamedKey(name); ok {
		keyEvent(k, true)
		keyEvent(k, false)
		return
	}
	typeText(name)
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

// typeText injects text as unicode key events (layout independent).
func typeText(s string) {
	for _, r := range s {
		switch r {
		case '\n':
			pressKey("Enter")
			continue
		case '\r':
			continue
		case '\t':
			pressKey("Tab")
			continue
		case '\b':
			pressKey("Backspace")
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
