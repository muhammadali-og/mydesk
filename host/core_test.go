package main

import (
	"bytes"
	"encoding/binary"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func solidFrame(w, h int, v byte) []byte {
	return bytes.Repeat([]byte{v, v, v, 255}, w*h)
}

func TestEncoderFirstFrameIsKeyframe(t *testing.T) {
	e := newEncoder(300, 200)
	rects, key := e.diff(solidFrame(300, 200, 10), false)
	if !key {
		t.Fatal("first frame must be a keyframe")
	}
	area := 0
	for _, r := range rects {
		area += r.W * r.H
	}
	if area != 300*200 {
		t.Fatalf("keyframe covers %d px, want %d", area, 300*200)
	}
}

func TestEncoderNoChangeSendsNothing(t *testing.T) {
	e := newEncoder(300, 200)
	f := solidFrame(300, 200, 10)
	e.diff(f, false)
	if rects, _ := e.diff(f, false); len(rects) != 0 {
		t.Fatalf("unchanged frame produced %d rects", len(rects))
	}
}

func TestEncoderDetectsSmallChange(t *testing.T) {
	w, h := 640, 480
	e := newEncoder(w, h)
	f := solidFrame(w, h, 10)
	e.diff(f, false)
	g := append([]byte(nil), f...)
	// change one pixel at (200, 130): tile (3, 2)
	off := (130*w + 200) * 4
	g[off] = 255
	rects, key := e.diff(g, false)
	if key || len(rects) != 1 {
		t.Fatalf("got key=%v rects=%v", key, rects)
	}
	r := rects[0]
	if r.X != 192 || r.Y != 128 || r.W != 64 || r.H != 64 {
		t.Fatalf("unexpected rect %+v", r)
	}
}

func TestEncoderEdgeTilesClipped(t *testing.T) {
	w, h := 100, 70 // partial edge tiles
	e := newEncoder(w, h)
	f := solidFrame(w, h, 0)
	e.diff(f, false)
	g := append([]byte(nil), f...)
	g[((h-1)*w+(w-1))*4] = 200 // bottom-right pixel
	rects, _ := e.diff(g, false)
	if len(rects) != 1 || rects[0].X+rects[0].W != w || rects[0].Y+rects[0].H != h {
		t.Fatalf("edge rect not clipped: %+v", rects)
	}
}

func TestEncoderLargeChangeBecomesKeyframe(t *testing.T) {
	e := newEncoder(256, 256)
	e.diff(solidFrame(256, 256, 0), false)
	_, key := e.diff(solidFrame(256, 256, 99), false)
	if !key {
		t.Fatal("full-screen change should become a keyframe")
	}
}

func TestMergeTilesStacksColumns(t *testing.T) {
	// 3x3 grid, left column fully changed -> single 64x192 rect
	ch := []bool{true, false, false, true, false, false, true, false, false}
	rects := mergeTiles(ch, 3, 3, 192, 192)
	if len(rects) != 1 || rects[0] != (rect{0, 0, 64, 192}) {
		t.Fatalf("got %+v", rects)
	}
}

func TestPackFrameLayoutAndJPEG(t *testing.T) {
	w := 128
	f := solidFrame(w, 64, 128)
	rects := []rect{{0, 0, 64, 64}, {64, 0, 64, 64}}
	jpegs, err := encodeRects(f, w, rects, 60)
	if err != nil {
		t.Fatal(err)
	}
	b := packFrame(7, true, w, 64, rects, jpegs)
	le := binary.LittleEndian
	if b[0] != 1 || b[1] != 1 || le.Uint32(b[2:]) != 7 || le.Uint16(b[6:]) != 128 ||
		le.Uint16(b[8:]) != 64 || le.Uint16(b[10:]) != 2 {
		t.Fatalf("bad header % x", b[:12])
	}
	off := 12
	for i := 0; i < 2; i++ {
		x := le.Uint16(b[off:])
		n := int(le.Uint32(b[off+8:]))
		img, err := jpeg.Decode(bytes.NewReader(b[off+12 : off+12+n]))
		if err != nil {
			t.Fatalf("rect %d: %v", i, err)
		}
		if int(x) != rects[i].X || img.Bounds().Dx() != 64 {
			t.Fatalf("rect %d mismatch", i)
		}
		off += 12 + n
	}
	if off != len(b) {
		t.Fatalf("trailing bytes: %d != %d", off, len(b))
	}
}

func TestPasswordHashing(t *testing.T) {
	c := &Config{}
	if err := c.setPassword("short"); err == nil {
		t.Fatal("short password accepted")
	}
	if err := c.setPassword("correct horse"); err != nil {
		t.Fatal(err)
	}
	if !c.checkPassword("correct horse") || c.checkPassword("wrong horse!") || c.checkPassword("") {
		t.Fatal("password check wrong")
	}
}

func TestConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	c, _ := loadConfig(dir)
	_ = c.setPassword("some words 12")
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	c2, err := loadConfig(dir)
	if err != nil || !c2.checkPassword("some words 12") {
		t.Fatalf("reload failed: %v", err)
	}
}

func TestLoginLockout(t *testing.T) {
	c := &Config{}
	_ = c.setPassword("goodpassword")
	a := newAuthManager(c)
	a.failDelay = 0
	now := time.Unix(1_000_000, 0)
	a.now = func() time.Time { return now }
	for i := 0; i < maxFails-1; i++ {
		if _, wait, ok := a.login("1.2.3.4", "bad"); ok || wait != 0 {
			t.Fatalf("attempt %d: ok=%v wait=%v", i, ok, wait)
		}
	}
	if _, wait, _ := a.login("1.2.3.4", "bad"); wait < baseLockout-time.Second {
		t.Fatalf("expected lockout, wait=%v", wait)
	}
	// even the right password is refused while locked
	if _, _, ok := a.login("1.2.3.4", "goodpassword"); ok {
		t.Fatal("login allowed during lockout")
	}
	// other IPs unaffected
	tok, _, ok := a.login("5.6.7.8", "goodpassword")
	if !ok || !a.valid(tok) {
		t.Fatal("other IP should log in")
	}
	now = now.Add(baseLockout + time.Second)
	if _, _, ok := a.login("1.2.3.4", "goodpassword"); !ok {
		t.Fatal("lockout should expire")
	}
	a.logout(tok)
	if a.valid(tok) {
		t.Fatal("token valid after logout")
	}
}

// Parallel wrong guesses from one IP must not exceed the lockout budget.
func TestLoginLockoutConcurrent(t *testing.T) {
	c := &Config{}
	_ = c.setPassword("goodpassword")
	a := newAuthManager(c)
	a.failDelay = 0
	var wg sync.WaitGroup
	var checked atomic.Int32
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, wait, _ := a.login("9.9.9.9", "bad"); wait == 0 {
				checked.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := checked.Load(); n > maxFails-1 {
		t.Fatalf("%d guesses evaluated before lockout, want <= %d", n, maxFails-1)
	}
}

func TestIPv6GroupedBy64(t *testing.T) {
	if ipKey("2001:db8:1:2::1") != ipKey("2001:db8:1:2:ffff::9") {
		t.Fatal("same /64 must share a key")
	}
	if ipKey("1.2.3.4") != "1.2.3.4" {
		t.Fatal("ipv4 unchanged")
	}
}

func TestPasswordChangeRevokesSessions(t *testing.T) {
	dir := t.TempDir()
	c, _ := loadConfig(dir)
	_ = c.setPassword("firstpassword")
	_ = c.save()
	a := newAuthManager(c)
	a.failDelay = 0
	tok, _, ok := a.login("ip", "firstpassword")
	if !ok {
		t.Fatal("login failed")
	}
	// another process changes the password
	time.Sleep(20 * time.Millisecond)
	c2, _ := loadConfig(dir)
	_ = c2.setPassword("secondpassword")
	_ = c2.save()
	os.Chtimes(filepath.Join(dir, "config.json"), time.Now(), time.Now().Add(time.Second))
	if _, _, ok := a.login("ip", "firstpassword"); ok {
		t.Fatal("old password still accepted")
	}
	if a.valid(tok) {
		t.Fatal("old session survived password change")
	}
	if _, _, ok := a.login("ip", "secondpassword"); !ok {
		t.Fatal("new password rejected")
	}
}

func TestSessionExpiry(t *testing.T) {
	c := &Config{}
	_ = c.setPassword("goodpassword")
	a := newAuthManager(c)
	a.failDelay = 0
	now := time.Unix(1_000_000, 0)
	a.now = func() time.Time { return now }
	tok, _, _ := a.login("ip", "goodpassword")
	now = now.Add(sessionIdle + time.Minute)
	if a.valid(tok) {
		t.Fatal("expired session accepted")
	}
}

func TestSafeFileName(t *testing.T) {
	cases := map[string]string{
		"photo.jpg":           "photo.jpg",
		`..\..\Windows\x.dll`: "x.dll",
		"../../etc/passwd":    "passwd",
		"a:stream.txt":        "stream.txt", // Windows treats "a:" as a volume
		"x.txt:ads":           "x.txt_ads",
		"bad<>|?*.txt":        "bad_____.txt",
		"trail. ":             "trail",
		"CON":                 "_CON",
		"aux.txt":             "_aux.txt",
		"com1.log":            "_com1.log",
		"console.txt":         "console.txt",
	}
	long := strings.Repeat("é", 300) + ".txt"
	if got, err := safeFileName(long); err != nil || !utf8.ValidString(got) || !strings.HasSuffix(got, ".txt") {
		t.Errorf("long name truncated badly: %q %v", got, err)
	}
	for in, want := range cases {
		got, err := safeFileName(in)
		if err != nil || got != want {
			t.Errorf("safeFileName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "..", ".", "   "} {
		if _, err := safeFileName(bad); err == nil {
			t.Errorf("safeFileName(%q) should fail", bad)
		}
	}
}

func TestCleanAbsRejectsRelative(t *testing.T) {
	for _, p := range []string{"", "relative\\x", "..\\x", "a\x00b", `\\attacker\share\x`, `//attacker/share`, `\\?\C:\x`, `\\.\PhysicalDrive0`, `\??\C:\x`} {
		if _, err := cleanAbs(p); err == nil {
			t.Errorf("cleanAbs(%q) should fail", p)
		}
	}
}

func TestCreateUnique(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o644)
	f, p, err := createUnique(dir, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if filepath.Base(p) != "a (1).txt" {
		t.Fatalf("got %s", p)
	}
}

func TestKeyLookup(t *testing.T) {
	for name, vk := range map[string]uint16{"Enter": 0x0D, "c": 'C', "C": 'C', "7": '7', "F5": 0x74, "F12": 0x7B, "ArrowUp": 0x26, "Meta": 0x5B, " ": 0x20} {
		k, ok := lookupNamedKey(name)
		if !ok || k.vk != vk {
			t.Errorf("%q -> %#x,%v want %#x", name, k.vk, ok, vk)
		}
	}
	if k, _ := lookupNamedKey("ArrowLeft"); !k.ext {
		t.Error("arrows must be extended keys")
	}
	if _, ok := lookupNamedKey("NoSuchKey"); ok {
		t.Error("unknown key resolved")
	}
}

func TestToScreenAndScale(t *testing.T) {
	m := Monitor{X: -1920, Y: 0, W: 1920, H: 1080}
	if x, y := toScreen(m, 0, 0); x != -1920 || y != 0 {
		t.Fatalf("got %d,%d", x, y)
	}
	if x, y := toScreen(m, 1.5, -1); x != -1 || y != 0 {
		t.Fatalf("clamp failed: %d,%d", x, y)
	}
	if w, h := scaledSize(1920, 1080, 0.5); w != 960 || h != 540 {
		t.Fatalf("scale: %dx%d", w, h)
	}
	if w, h := scaledSize(1920, 1080, 5); w != 1920 || h != 1080 {
		t.Fatalf("scale clamp: %dx%d", w, h)
	}
}

func TestCleanAbsAllowsDrivePaths(t *testing.T) {
	for _, p := range []string{`C:\`, `C:\Users\x`, `d:/a/../b`} {
		if _, err := cleanAbs(p); err != nil {
			t.Errorf("cleanAbs(%q): %v", p, err)
		}
	}
}

func TestReleaseHeldLiftsOnlyWhatIsStillDown(t *testing.T) {
	ss := &session{}
	f15, f16 := keyCode{vk: 0x7E}, keyCode{vk: 0x7F} // keys nothing reacts to
	ss.trackHeld(f15, true)
	ss.trackHeld(f16, true)
	ss.trackHeld(f16, false)
	if len(ss.held) != 1 || !ss.held[f15] {
		t.Fatalf("held = %v, want only F15", ss.held)
	}
	ss.releaseHeld()
	if ss.held != nil {
		t.Fatalf("held after release = %v", ss.held)
	}
}
