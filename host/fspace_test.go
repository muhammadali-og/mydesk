package main

import (
	"slices"
	"testing"
	"time"
)

// A line of a given speed and round trip, with a file going through it: how
// long would a mouse move wait, and how much of the line is used?
func TestFilePaceLongerWay(t *testing.T) { // from Wi-Fi to mobile data in the middle of a file
	p, now, n := newFilePace(), time.Unix(1000, 0), 0
	for i := range 400 {
		rtt := 20 * time.Millisecond
		if i >= 100 {
			rtt = 200 * time.Millisecond
		}
		for !p.full() {
			p.send(now, p.chunk())
			n++
		}
		now = now.Add(rtt)
		p.ack(now, n)
	}
	if p.window < 1<<20 {
		t.Errorf("window %d KB: it never recovers", p.window>>10)
	}
}

func TestFilePace(t *testing.T) {
	for _, c := range []struct {
		name string
		mbit float64
		rtt  time.Duration
		wait time.Duration // at most, once it has settled (95 of 100)
		used float64       // at least
	}{
		{"mobile", 5, 60 * time.Millisecond, 170 * time.Millisecond, 0.85},
		{"slow", 1, 80 * time.Millisecond, 450 * time.Millisecond, 0.85},
		{"home", 40, 20 * time.Millisecond, 120 * time.Millisecond, 0.85},
		{"far away", 40, 150 * time.Millisecond, 120 * time.Millisecond, 0.8},
		{"local network", 600, 2 * time.Millisecond, 100 * time.Millisecond, 0.8},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newFilePace()
			t0 := time.Unix(1000, 0)
			now, free := t0, t0 // free: when the line has sent everything it was given
			type answer struct {
				at time.Time
				n  int
			}
			var answers []answer
			var waits []time.Duration
			n, bytes := 0, 0
			for now.Sub(t0) < 30*time.Second {
				if !p.full() {
					size := p.chunk()
					p.send(now, size)
					if free.Before(now) {
						free = now
					}
					free = free.Add(time.Duration(float64(size*8) / c.mbit * 1000))
					n++
					answers = append(answers, answer{free.Add(c.rtt), n})
					if now.Sub(t0) > 5*time.Second {
						bytes += size
						waits = append(waits, free.Sub(now))
					}
					continue
				}
				now = answers[0].at
				p.ack(now, answers[0].n)
				answers = answers[1:]
			}
			if p.flight > paceMax+fsChunkSize || len(p.sent) != len(answers) {
				t.Fatal("lost count", p.flight, len(p.sent), len(answers))
			}
			wait, used := percentile(waits, 95), float64(bytes*8)/25/1e6/c.mbit
			t.Logf("a mouse move waits %v, %.0f%% of the line used, window %d KB", wait, used*100, p.window>>10)
			if wait > c.wait || used < c.used {
				t.Errorf("want at most %v and at least %.0f%%", c.wait, c.used*100)
			}
		})
	}
}

func percentile(d []time.Duration, p int) time.Duration {
	s := slices.Sorted(slices.Values(d))
	return s[len(s)*p/100]
}
