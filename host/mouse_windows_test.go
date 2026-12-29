package main

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Each button presses itself; one Windows doesn't know presses nothing, least of all the left one.
func TestMouseButtons(t *testing.T) {
	fakeInput(t)
	var got []string
	sendMouse = func(flags uint32, data int32) { got = append(got, fmt.Sprintf("%x/%d", flags, data)) }
	ss, _ := testSession(t, fullPerms)
	for b := -1; b <= 5; b++ {
		ss.handle(&clientMsg{T: "md", B: b})
		ss.handle(&clientMsg{T: "mu", B: b})
	}
	if want := []string{"2/0", "4/0", "20/0", "40/0", "8/0", "10/0", "80/1", "100/1", "80/2", "100/2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A key that would give another character here is typed instead; shortcuts stay keys.
func TestTypedAs(t *testing.T) {
	got := fakeInput(t)
	old, caps := capsLock, false
	t.Cleanup(func() { capsLock = old })
	capsLock = func() bool { return caps }
	ss, _ := testSession(t, fullPerms)
	kd := func(k, ch string) string {
		*got = nil
		ss.handle(&clientMsg{T: "kd", K: jsonKey(k), Ch: ch})
		if len(*got) == 0 {
			return ""
		}
		return (*got)[0]
	}
	text := func(r rune) string { return fmt.Sprintf("key 0 %x %x", r, keyUnicode) }
	for _, c := range []struct {
		caps, typed bool
		k, ch       string
	}{{false, false, "a", ""}, {false, true, "a", "A"}, {true, true, "a", ""}, {true, false, "a", "A"}, {false, true, "ا", ""}, {false, false, " ", ""}, {false, false, "Enter", ""}} {
		caps = c.caps
		if s := kd(c.k, c.ch); strings.HasPrefix(s, "key 0 ") != c.typed || s == "" {
			t.Errorf("%+v: %s", c, s)
		}
	}
	caps = false
	kd("Shift", "")
	if s := kd("a", "A"); s == text('A') {
		t.Error("Shift+A was typed as text")
	}
	kd("Control", "")
	if s := kd("a", ""); s == text('a') {
		t.Error("a shortcut was typed as text")
	}
}

// Clicks that arrive together are only a double-click when the viewer made one.
func TestClicksKeptApart(t *testing.T) {
	fakeInput(t)
	old := doubleClick
	t.Cleanup(func() { doubleClick = old })
	doubleClick = func() (time.Duration, int, int) { return 150 * time.Millisecond, 4, 4 }
	var at []time.Time
	sendMouse = func(flags uint32, _ int32) {
		if flags == mouseLeftDown || flags == mouseRightDown {
			at = append(at, time.Now())
		}
	}
	ss, _ := testSession(t, fullPerms)
	ss.mon = Monitor{W: 101, H: 101}
	for _, c := range []struct {
		what   string
		a, b   clientMsg
		waited bool
	}{
		{"two clicks", clientMsg{T: "md", New: true}, clientMsg{T: "md", New: true}, true},
		{"a double-click", clientMsg{T: "md", New: true}, clientMsg{T: "md"}, false},
		{"two taps", clientMsg{T: "click", New: true, X: .5, Y: .5}, clientMsg{T: "click", New: true, X: .5, Y: .5}, true},
		{"somewhere else", clientMsg{T: "click", New: true, X: .5, Y: .5}, clientMsg{T: "click", New: true, X: .6, Y: .5}, false},
		{"the other button", clientMsg{T: "md", New: true}, clientMsg{T: "md", B: 2, New: true}, false},
	} {
		ss.pressed, at = mousePress{}, nil
		ss.handle(&c.a)
		ss.handle(&c.b)
		if len(at) != 2 {
			t.Fatalf("%s: %d presses", c.what, len(at))
		}
		if gap := at[1].Sub(at[0]); (gap >= 150*time.Millisecond) != c.waited {
			t.Errorf("%s: %v apart", c.what, gap)
		}
	}
}
