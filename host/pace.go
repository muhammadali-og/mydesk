package main

import (
	"math"
	"time"
)

// pacer says when to take the next picture of the screen, so that the pictures
// keep the screen's own rhythm: every one, every second one and so on. Without
// it a 144 Hz screen gave 72 pictures a second in uneven steps, and a 60 Hz
// one 37 instead of 30. Times are on the clock the screen's pictures carry.
type pacer struct {
	ideal time.Duration // when the last picture should have come
}

// next is the time to look for the picture after the one of time present, on a
// screen with a picture every tick, for one every gap.
func (p *pacer) next(present, tick, gap time.Duration) time.Duration {
	if d := p.ideal - present; d > gap || d < -gap { // the screen stood still
		p.ideal = present
	}
	p.ideal += gap
	k := max(1, time.Duration(math.Round(float64(p.ideal-present)/float64(tick))))
	if k == 1 {
		return present + tick - tick/5 // then wait for it: it is taken the moment it is there
	}
	return present + k*tick + tick/8 // it is there: the wait would end at once with the one before
}
