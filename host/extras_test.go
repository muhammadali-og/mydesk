package main

import (
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestWake(t *testing.T) {
	if b, err := wakePacket("00:11:22:33:44:55"); err != nil || len(b) != 102 || b[5] != 0xff || b[6] != 0 || b[101] != 0x55 {
		t.Fatalf("packet % x, %v", b, err)
	}
	for _, bad := range []string{"", "x", "ff:ff:ff:ff:ff:ff", "00:11:22:33:44", "00:11:22:33:44:55:66:77"} {
		if _, err := wakePacket(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	_, n, _ := net.ParseCIDR("192.168.10.0/23")
	n.IP = net.IPv4(192, 168, 10, 7)
	if got := broadcastAddr(n).String(); got != "192.168.11.255" {
		t.Errorf("broadcast %s", got)
	}

	ss, tr := testSession(t, perms{Input: true})
	var woke []string
	ss.srv.wakeDevice = func(mac string) error { woke = append(woke, mac); return nil }
	ss.handle(&clientMsg{T: "wake", MAC: "m1"})
	ss.handle(&clientMsg{T: "wake", MAC: "m2"}) // too soon
	if a, b := tr.want(t, "woke"), tr.want(t, "woke"); a["ok"] != true || b["ok"] != false || len(woke) != 1 {
		t.Errorf("%v %v %v", a, b, woke)
	}
	ss.lastWake = time.Time{}
	ss.srv.wakeDevice = func(string) error { return errors.New("no network") }
	ss.handle(&clientMsg{T: "wake", MAC: "m3"})
	if m := tr.want(t, "woke"); m["ok"] != false || m["error"] != "no network" {
		t.Errorf("%v", m)
	}
	ss.perm.Input = false
	ss.handle(&clientMsg{T: "wake", MAC: "m4"})
	ss.handle(&clientMsg{T: "sysinfo"})
	if m := tr.want(t, "sysinfo"); len(m["items"].([]any)) < 6 {
		t.Errorf("system info: %v", m)
	} else {
		t.Log(m["items"])
	}
	if len(tr.json) != 0 {
		t.Error("a viewer without control could send a wake-up packet")
	}
}

func TestPower(t *testing.T) {
	ss, tr := testSession(t, perms{Input: true})
	ss.handle(&clientMsg{T: "action", A: "shutdown"})
	tr.want(t, "error") // not offered without service mode
	var got []string
	ss.srv.power = func(k string) error { got = append(got, k); return nil }
	for _, k := range []string{"restart", "signout", "shutdown"} {
		ss.handle(&clientMsg{T: "action", A: k})
	}
	ss.perm.Input = false
	ss.handle(&clientMsg{T: "action", A: "shutdown"})
	if len(got) != 3 {
		t.Errorf("%v", got)
	}
}

func TestDrawLimits(t *testing.T) {
	drawing.running = true // no window in the test
	defer func() { drawing.running, drawing.strokes = false, nil }()
	a, b := "a", "b"
	pt := [][2]int32{{1, 2}}
	drawPoints(a, 0, true, pt)
	drawPoints(a, 0, false, pt)
	drawPoints(b, 1, true, pt)
	if len(drawing.strokes) != 2 || len(drawing.strokes[0].pts) != 2 {
		t.Fatalf("strokes %v", drawing.strokes)
	}
	drawPoints(a, 0, false, make([][2]int32, drawMaxPoints))
	if len(drawing.strokes[0].pts) != 2 {
		t.Error("point limit ignored")
	}
	for range drawMaxStrokes + 10 {
		drawPoints(a, 0, true, pt)
	}
	if n := len(drawing.strokes); n != drawMaxStrokes+1 {
		t.Errorf("%d strokes", n)
	}
	if left := drawExpire(a); left != 1 || drawing.strokes[0].owner != b {
		t.Errorf("%d left after a's went", left)
	}
	drawing.strokes[0].last = time.Now().Add(-drawKeep)
	if drawExpire(nil) != 0 || !drawing.erase {
		t.Error("old stroke stays")
	}
}

func TestDownloadsDir(t *testing.T) {
	d, err := userDownloadsDir()
	if err != nil || !filepath.IsAbs(d) {
		t.Fatalf("Downloads folder: %q, %v", d, err)
	}
}

func TestSwitchOffer(t *testing.T) {
	ss, _ := testSession(t, perms{})
	ss.handle(&clientMsg{T: "switch", ID: "0234567890", Code: "K7QM3XPD"})
	ss.handle(&clientMsg{T: "switch", ID: "1234567890", Code: "k7qm3xp0"})
	if o := ss.offer.Load(); o != nil {
		t.Fatalf("accepted %v", o)
	}
	ss.handle(&clientMsg{T: "switch", ID: "1234567890", Code: "K7QM3XPD"})
	if o := ss.offer.Load(); o == nil || o.ID != "1234567890" {
		t.Fatalf("offer = %v", o)
	}
}
