package main

import "time"

// backlog estimates how much video is still on its way through the link, so
// the capture loop can skip a frame instead of letting a queue (and with it
// the delay) grow: a late frame is worse than a missing one.
type backlog struct {
	bits float64
	at   time.Time
}

const backlogMax = 60 * time.Millisecond

// ready reports whether the next frame may go out now, for a link of est bits/s.
func (b *backlog) ready(now time.Time, est int) bool {
	if est <= 0 {
		est = videoStartBitrate
	}
	b.bits = max(0, b.bits-now.Sub(b.at).Seconds()*float64(est))
	b.at = now
	return b.bits <= backlogMax.Seconds()*float64(est)
}

func (b *backlog) add(bytes int) { b.bits += float64(bytes * 8) }
