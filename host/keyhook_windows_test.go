//go:build windows

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestKeyStandIn(t *testing.T) {
	for _, c := range []struct {
		vk        uint32
		alt, ctrl bool
		want      uint16
	}{
		{vkLWin, false, false, vkF24}, {vkRWin, false, false, vkF24},
		{vkTab, true, false, vkF23}, {vkTab, false, false, 0}, {vkTab, false, true, 0}, // Ctrl+Tab stays a browser key
		{vkEsc, true, false, vkF22}, {vkEsc, false, true, vkF22}, {vkEsc, false, false, 0},
		{vkF4, true, false, vkF21},
		{vkF4, false, true, 0},                             // Ctrl+F4 stays with the browser page
		{vkF4, true, false, vkF21}, {vkF4, false, true, 0}, // Ctrl+F4 too
		{'V', false, false, 0}, {'V', true, true, 0},
	} {
		if got := keyStandIn(c.vk, c.alt, c.ctrl); got != c.want {
			t.Errorf("keyStandIn(%#x, alt=%v, ctrl=%v) = %#x, want %#x", c.vk, c.alt, c.ctrl, got, c.want)
		}
	}
}

func TestKeyCaptureAPI(t *testing.T) {
	u := &localUI{}
	for _, c := range []struct {
		body string
		code int
		on   bool
	}{{`{"on":true}`, 200, true}, {`{"on":false}`, 200, false}, {`{}`, 400, false}, {`nope`, 400, false}} {
		w := httptest.NewRecorder()
		u.handleKeyCapture(w, httptest.NewRequest(http.MethodPost, "/ui/api/keycapture", strings.NewReader(c.body)))
		if w.Code != c.code || keyCapture.Load() != c.on {
			t.Errorf("%s: code %d capture %v, want %d %v", c.body, w.Code, keyCapture.Load(), c.code, c.on)
		}
	}
}
