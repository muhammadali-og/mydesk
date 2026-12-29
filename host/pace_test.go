package main

import (
	"math"
	"testing"
	"time"
)

func TestPacer(t *testing.T) {
	for _, hz := range []float64{59.94, 60, 75, 100, 120, 144, 165, 240} {
		for _, fps := range []float64{30, 60} {
			tick, gap := time.Duration(1e9/hz), time.Duration(1e9/fps)
			var p pacer
			const n = 600
			at, widest := time.Second/tick*tick, time.Duration(0) // a picture of the screen
			start := at
			for range n {
				wake := p.next(at, tick, gap)
				present := wake / tick * tick // the latest on the screen, or the next one
				if present <= at {
					present = at + tick
				}
				widest = max(widest, present-at)
				at = present
			}
			got, want := n/(at-start).Seconds(), math.Min(fps, hz)
			if math.Abs(got-want) > 1 || widest > gap+tick {
				t.Errorf("%v Hz, %v fps asked: %.1f, longest step %v", hz, fps, got, widest)
			}
		}
	}
}
