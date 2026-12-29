package main

import (
	"testing"
	"time"
)

func TestLinkStat(t *testing.T) {
	var l linkStat
	t0 := time.Now()
	if l.report(t0, 0, 60, true, "") != nil {
		t.Fatal("the first call has nothing to compare with")
	}
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	l.want, l.fresh, l.sent, l.took = 144, 60, 30, 600*time.Millisecond
	l.hold(at(100), true)
	l.hold(at(200), true)
	l.hold(at(400), false)
	l.hold(at(800), true) // still waiting when the second is over
	if l.report(at(900), 0, 60, true, "chip") != nil {
		t.Fatal("too early")
	}
	m := l.report(at(1000), 5_000_000, 60, true, "chip")
	if m["want"] != 60 || m["via"] != "chip" || m["new"] != 60 || m["sent"] != 30 || m["enc"] != 20 || m["held"] != 50 || m["est"] != 5000 {
		t.Fatalf("%v", m)
	}
	l.hold(at(1500), false)
	if m = l.report(at(2000), 0, 60, false, "chip"); m["held"] != 50 || m["sent"] != 0 {
		t.Fatalf("a wait that goes on is counted in the next second too: %v", m)
	}
}
