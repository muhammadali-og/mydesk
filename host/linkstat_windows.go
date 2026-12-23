package main

// Once a second a viewer that asked for it is told how the picture fares on
// this side, so it can say what a stutter comes from: the internet, this PC or
// the viewer's own device (clientweb/info.js).

import (
	"time"
	"unsafe"
)

type linkStat struct {
	at          time.Time
	fresh, sent int           // new pictures on the screen; pictures sent
	took        time.Duration // encoding them, together
	held        time.Duration // the next picture waited this long for the link
	heldFrom    time.Time     // it waits since then
	idle, total uint64        // processor time at the last report
}

// hold notes whether a finished picture is waiting for the link.
func (l *linkStat) hold(now time.Time, waiting bool) {
	if !l.heldFrom.IsZero() {
		l.held += now.Sub(l.heldFrom)
	}
	l.heldFrom = time.Time{}
	if waiting {
		l.heldFrom = now
	}
}

// report is due once a second; nil in between. est is the link's estimate in bits/s.
func (l *linkStat) report(now time.Time, est int, hw bool) map[string]any {
	since := now.Sub(l.at)
	if since < time.Second {
		return nil
	}
	l.hold(now, !l.heldFrom.IsZero())
	idle, total := cpuTimes()
	cpu := 0
	if d := total - l.total; l.total > 0 && total > l.total {
		cpu = int(100 - 100*(idle-l.idle)/d)
	}
	per := func(n int) int { return int(float64(n)/since.Seconds() + 0.5) }
	first := l.at.IsZero()
	m := map[string]any{"t": "stat", "new": per(l.fresh), "sent": per(l.sent), "enc": int(l.took.Milliseconds()) / max(l.sent, 1),
		"held": min(100, int(100*l.held/since)), "est": est / 1000, "cpu": cpu, "hw": hw}
	*l = linkStat{at: now, heldFrom: l.heldFrom, idle: idle, total: total}
	if first {
		return nil
	}
	return m
}

var pGetSystemTimes = kernel32.NewProc("GetSystemTimes")

// cpuTimes: the idle time and all time of every processor since the start.
func cpuTimes() (idle, total uint64) {
	var i, k, u uint64 // FILETIMEs; the kernel time includes the idle time
	pGetSystemTimes.Call(uintptr(unsafe.Pointer(&i)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u)))
	return i, k + u
}
