//go:build adminpc && windows

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// What a real window gets from the viewer's mouse and keyboard. It takes over the pointer:
// only for the GitHub runner (scripts/test-admin.ps1).
func TestMousePC(t *testing.T) {
	const log = pcDir + `\mouse.txt`
	os.Remove(log)
	c := exec.Command("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", `
Add-Type -AssemblyName System.Windows.Forms
$f = New-Object Windows.Forms.Form; $f.WindowState = 'Maximized'; $f.TopMost = $true
$f.add_MouseDown({ Add-Content '`+log+`' "$($_.Button) $($_.Clicks)" })
$f.add_KeyPress({ Add-Content -Encoding utf8 '`+log+`' $_.KeyChar })
$f.add_Shown({ $f.Activate(); Set-Content '`+log+`' 'up' })
[Windows.Forms.Application]::Run($f)`)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { c.Process.Kill(); c.Wait() }()
	read := func() string { b, _ := os.ReadFile(log); return strings.Join(strings.Fields(string(b)), " ") }
	for i := 0; read() != "up"; i++ {
		if i > 100 {
			t.Fatal("no window")
		}
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(time.Second)

	ss, _ := testSession(t, fullPerms)
	ss.mon = listMonitors()[0]
	click := func(b int, own bool) {
		ss.handle(&clientMsg{T: "md", B: b, New: own})
		ss.handle(&clientMsg{T: "mu", B: b})
	}
	key := func(k, ch string) {
		ss.handle(&clientMsg{T: "kd", K: jsonKey(k), Ch: ch})
		ss.handle(&clientMsg{T: "ku", K: jsonKey(k)})
	}
	shifted := func(k, ch string) {
		ss.handle(&clientMsg{T: "kd", K: jsonKey("Shift")})
		key(k, ch)
		ss.handle(&clientMsg{T: "ku", K: jsonKey("Shift")})
	}
	for _, c := range []struct {
		what string
		do   func()
		want string
	}{
		{"back and forward", func() { click(3, true); click(4, true) }, "XButton1 1 XButton2 1"},
		{"a double-click", func() { click(0, true); click(0, false) }, "Left 1 Left 2"},
		{"three clicks that arrive together", func() { click(0, true); click(0, true); click(0, true) }, "Left 1 Left 1 Left 1"},
		{"the same from an older viewer", func() { click(0, false); click(0, false) }, "Left 1 Left 2"},
		{"typing", func() { key("a", ""); shifted("a", "A"); shifted("!", ""); key("1", "") }, "a A ! 1"},
		{"the numpad's signs, another keyboard's letters", func() { key("*", ""); key("+", ""); key("é", ""); key("ا", "") }, "* + é ا"},
		{"Caps Lock only here", func() { key("CapsLock", ""); key("a", ""); shifted("a", "A"); key("1", "") }, "a A 1"},
		{"on both", func() { key("a", "A"); shifted("a", "") }, "A a"},
		{"only at the viewer", func() { key("CapsLock", ""); key("a", "A"); shifted("a", "") }, "A a"},
	} {
		time.Sleep(time.Second)
		os.WriteFile(log, nil, 0o666)
		ss.handle(&clientMsg{T: "mm", X: .5, Y: .5})
		c.do()
		time.Sleep(time.Second)
		if got := strings.ReplaceAll(read(), "\ufeff", ""); got != c.want {
			t.Errorf("%s: the window got %q, want %q", c.what, got, c.want)
		} else {
			t.Logf("%s: %s", c.what, got)
		}
	}
}
