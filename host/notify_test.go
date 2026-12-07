package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestConnectNotice(t *testing.T) {
	for _, mode := range []string{"resume", "interactive"} {
		if _, _, ok := connectNotice(sessionInfo{Name: "Phone", Mode: mode}); ok {
			t.Errorf("%s: no notification expected", mode)
		}
	}
	title, text, ok := connectNotice(sessionInfo{Name: "Ali's phone", Mode: "trusted", Perm: perms{Input: true}})
	if !ok || title != "MyDesk: a device connected" || !strings.HasPrefix(text, "“Ali's phone” is connected (full control). Trusted device") {
		t.Errorf("trusted: %v %q %q", ok, title, text)
	}
	_, text, ok = connectNotice(sessionInfo{Name: "Web", Mode: "password"})
	if !ok || !strings.Contains(text, "password") || !strings.Contains(text, "(view only)") {
		t.Errorf("password view-only: %v %q", ok, text)
	}
	_, text, ok = connectNotice(sessionInfo{}) // LAN page: no mode, no name
	if !ok || !strings.HasPrefix(text, "A device is connected") {
		t.Errorf("LAN: %v %q", ok, text)
	}
	// a viewer-chosen name can't take over the title or run on forever
	title, text, _ = connectNotice(sessionInfo{Name: strings.Repeat("x", 64) + " Microsoft says", Mode: "password"})
	if title != "MyDesk: a device connected" || strings.Contains(text, "Microsoft") || !strings.Contains(text, strings.Repeat("x", 39)+"…”") {
		t.Errorf("long name: %q %q", title, text)
	}
}

// The mode must reach the desktop helper, which shows the notification in
// service mode.
func TestSessionModeCrossesThePipe(t *testing.T) {
	b, err := json.Marshal(sessionInfo{Name: "Phone", Mode: "trusted"}.toWire())
	if err != nil {
		t.Fatal(err)
	}
	var got sessionInfo
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.fromWire().Mode != "trusted" {
		t.Fatalf("mode after the pipe: %q (%s)", got.Mode, b)
	}
}
