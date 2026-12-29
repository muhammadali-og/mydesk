package main

import (
	"math"
	"time"
)

// Constant quality instead of a constant bitrate: every frame is encoded as
// finely as the picture setting asks for, however much changed, and a still
// screen costs nothing. Only when that frame would hold up the link is it
// made coarser, then sharpened as soon as the screen rests. (With a constant
// bitrate a new page took half a second to become readable: 25 dB at first,
// against 42 dB this way, for the same traffic.)

const (
	qpRef       = 26  // the QP costs are compared at
	qpDouble    = 8.0 // this many steps finer doubles a frame's size (measured on text pages)
	qpNewArea   = 1.0 // bits per pixel at qpRef that never-seen text and pictures take
	qpLeastArea = 0.3 // ... and that a page which was cheap so far may take when it gets finer
	qpWorst     = 46  // text is still recognisable...
	qpLegible   = 40  // ... and here readable: a new page rather takes a little longer, unless the link is really slow
	qpFastEst   = 3_000_000
	qpShare     = 0.75 // of the link: the rest is for input, files, sound and resends

	qpRest       = 120 * time.Millisecond // the screen rests: time to sharpen it
	qpBurstMove  = 130 * time.Millisecond // the most link time a frame may take while things move...
	qpBurstSharp = 250 * time.Millisecond // ... and one that sharpens
)

// qpControl picks the QP of each frame. Used by the capture loop only.
type qpControl struct {
	density float64   // bits per changed pixel at qpRef, from the last frames; 0 = not known
	moved   time.Time // when the last changed frame went out
	rough   float64   // pixels sent coarser than the picture setting wants at rest
	last    int       // QP of the last frame
}

// qpFloor is the finest QP the picture setting allows, while things move and
// at rest.
func qpFloor(quality int) (move, rest int) {
	move = 40 - clampInt(quality, 10, 95)*24/100
	return move, max(move-6, 16)
}

func qpFor(bits, room float64, worst, floor int) int {
	qp := qpRef + qpDouble*math.Log2(max(bits, 1)/max(room, 1))
	return clampInt(int(math.Ceil(qp)), floor, max(worst, floor))
}

// move is the QP for a frame of which area pixels changed, on a link of est bits/s.
func (q *qpControl) move(now time.Time, quality, est, fps int, area float64) int {
	since := now.Sub(q.moved)
	d, worst := q.density, qpWorst
	if d == 0 || since > qpBurstMove { // nothing to go by: it may all be new
		d = qpNewArea
		if est >= qpFastEst {
			worst = qpLegible
		}
	}
	since = min(max(since, time.Second/time.Duration(max(fps, 1))), qpBurstMove)
	floor, rest := qpFloor(quality)
	room := float64(est) * qpShare * since.Seconds()
	qp := qpFor(d*area, room, worst, floor)
	if q.rough > 0 { // a finer frame also redoes everything that is still coarse
		qp = max(qp, min(q.last-1, qpFor(d*area+qpNewArea*q.rough, room, worst, floor)))
	}
	q.last = qp
	q.moved = now
	if q.last > rest {
		q.rough += area
	}
	return q.last
}

// sharpen is the QP for one more frame of a screen at rest; ok is false when
// it is as sharp as it should be.
func (q *qpControl) sharpen(quality, est int, whole float64) (qp int, ok bool) {
	_, rest := qpFloor(quality)
	if q.rough == 0 {
		return rest, false
	}
	q.rough = min(q.rough, whole)
	d := qpNewArea // what the last frames took says how much this one will: a page of text is far from all new
	if q.density > 0 {
		d = min(max(q.density, qpLeastArea), qpNewArea)
	}
	qp = qpFor(d*q.rough, float64(est)*qpShare*qpBurstSharp.Seconds(), qpWorst, rest)
	// Always a step, or it would never end. Three at a time cost 200 to 400 ms
	// at 4 Mbit/s, but most of a second at 1 Mbit/s.
	if step := clampInt(est/1_300_000, 1, 3); qp > q.last-step {
		qp = max(q.last-step, rest)
	}
	q.last = qp
	if qp <= rest {
		q.rough = 0
	}
	return qp, true
}

// sent learns from a changed frame what the next one will take.
func (q *qpControl) sent(bits, area float64, qp int) {
	if area <= 0 {
		return
	}
	d := bits * math.Exp2(float64(qp-qpRef)/qpDouble) / area
	q.density = min(max(d, q.density*0.7), 2*qpNewArea) // quick to rise, slower to fall
}
