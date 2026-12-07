//go:build windows

package main

import (
	"path/filepath"
	"testing"
	"time"
)

// Settings → service mode passes the desktop app's folder: the elevated
// install may run as another account (a standard user typing an admin's
// credentials), whose own folder would give the service a different ID.
func TestImportUserConfigFromGivenFolder(t *testing.T) {
	userDir := t.TempDir()
	user := &Config{path: filepath.Join(userDir, "config.json"), DeviceName: "Desk", IdentityKey: []byte{1, 2, 3},
		Trusted: []trustedDevice{{Pub: "x", ID: "1234567890", Name: "phone", Via: viaInteractive}}}
	user.setPassword("user-password-1")
	if err := user.save(); err != nil {
		t.Fatal(err)
	}
	machine := t.TempDir()
	if _, err := importUserConfig(machine, `relative/path`); err == nil {
		t.Fatal("a relative folder must be refused")
	}
	src, err := importUserConfig(machine, userDir)
	if err != nil || src != filepath.Join(userDir, "config.json") {
		t.Fatalf("import: %q %v", src, err)
	}
	c, _ := loadConfig(machine)
	if string(c.IdentityKey) != "\x01\x02\x03" || c.DeviceName != "Desk" || c.hasPassword() || len(c.Trusted) != 0 {
		t.Fatalf("imported: %+v", c)
	}
}

func TestServiceSwitchGuards(t *testing.T) {
	var s serviceSwitch
	if !s.claimOff() || s.claimOff() {
		t.Fatal("one turn-off prompt at a time")
	}
	release := make(chan struct{})
	if !s.start(func() error { <-release; return errUACDeclined }) {
		t.Fatal("first start refused")
	}
	if s.start(func() error { return nil }) {
		t.Fatal("second start while busy")
	}
	if busy, _ := s.state(); !busy {
		t.Fatal("not busy")
	}
	close(release)
	if !waitFor(2*time.Second, func() bool { b, _ := s.state(); return !b }) {
		t.Fatal("still busy")
	}
	if _, e := s.state(); e != errUACDeclined.Error() {
		t.Fatalf("error %q", e)
	}
}
