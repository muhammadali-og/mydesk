package main

import (
	"math"
	"testing"
	"time"
)

func TestQPControl(t *testing.T) {
	const page = 1920 * 1080.0
	size := func(qp int, density float64) float64 { return density * page * math.Exp2(-float64(qp-qpRef)/qpDouble) }
	floor, rest := qpFloor(60)
	now := time.Now()

	// a fast link: a new page is sharp at once, and one more frame perfects it
	var q qpControl
	if qp := q.move(now, 60, 40_000_000, 60, page); qp != floor {
		t.Errorf("fast link, new page: QP %d, want %d", qp, floor)
	}
	if qp, ok := q.sharpen(60, 40_000_000, page); !ok || qp != rest {
		t.Errorf("fast link, at rest: QP %d %v, want %d", qp, ok, rest)
	}
	if _, ok := q.sharpen(60, 40_000_000, page); ok {
		t.Error("sharpened twice")
	}

	// a slow link: a new page fits in the burst, and rest brings it to full sharpness
	q = qpControl{}
	const slow = 4_000_000
	qp := q.move(now, 60, slow, 60, page)
	if bits := size(qp, qpNewArea); bits > slow*0.2 {
		t.Errorf("slow link, new page: QP %d takes %.0f ms", qp, bits/slow*1000)
	}
	steps := 0
	for ok := true; ok; steps++ {
		_, ok = q.sharpen(60, slow, page)
	}
	if q.last != rest || steps > 9 {
		t.Errorf("slow link: QP %d after %d steps, want %d", q.last, steps, rest)
	}

	// ... in few steps when it took less than feared: each one is visible
	q = qpControl{}
	qp = q.move(now, 60, slow, 60, page)
	q.sent(size(qp, 0.3), page, qp)
	steps = 0
	for ok := true; ok; steps++ {
		_, ok = q.sharpen(60, slow, page)
	}
	if steps > 5 {
		t.Errorf("a page of text on a slow link: %d steps", steps)
	}
	if qp > qpLegible {
		t.Errorf("a new page at QP %d can't be read", qp)
	}

	// a caret that blinks right after that page doesn't bring all of it at once
	q = qpControl{}
	qp = q.move(now, 60, slow, 60, page)
	q.sent(size(qp, qpNewArea), page, qp)
	if next := q.move(now.Add(50*time.Millisecond), 60, slow, 60, 256); next < qp-1 {
		t.Errorf("small change after a coarse page: QP %d after %d", next, qp)
	}

	// scrolling costs little per pixel: it gets sharp again within a few frames
	q = qpControl{}
	for i := range 20 {
		qp = q.move(now.Add(time.Duration(i)*time.Second/60), 60, slow, 60, page)
		q.sent(size(qp, 0.03), page, qp)
	}
	if qp > 32 {
		t.Errorf("scrolling on a slow link: QP %d", qp)
	}

	// video that is all new keeps to its share of the link
	total := 0.0
	for i := range 60 {
		qp = q.move(now.Add(time.Second+time.Duration(i)*time.Second/60), 60, 20_000_000, 60, page)
		b := size(qp, 0.6)
		q.sent(b, page, qp)
		if i > 0 {
			total += b
		}
	}
	if total > 20_000_000 {
		t.Errorf("a second of video took %.1f Mbit on a 20 Mbit/s link", total/1e6)
	}
}
