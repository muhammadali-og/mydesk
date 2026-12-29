package main

import "time"

// A file shares its channel with the mouse, the keys and the sharp text. So no
// more of it is under way than the line carries at once: when the answers begin
// to take longer than they need to, less is sent. (files.js and Pace.kt do the same.)
const (
	paceMin   = 32 << 10
	paceStart = 128 << 10
	paceMax   = 2 << 20
	paceQueue = 80 * time.Millisecond // of file may wait in front of a mouse move
)

type filePace struct {
	window  int
	flight  int
	sent    []pacedChunk // not answered yet
	acked   int          // chunks
	base    time.Duration
	steady  bool // the line's limit was met once: grow slowly from here on
	lowered time.Time
}

type pacedChunk struct {
	at   time.Time
	size int
}

func newFilePace() filePace { return filePace{window: paceStart} }

// chunk is how much to send at once.
func (p *filePace) chunk() int { return min(max(p.window/8, 16<<10), fsChunkSize) }

func (p *filePace) full() bool { return p.flight > 0 && p.flight+p.chunk() > p.window }

func (p *filePace) send(now time.Time, size int) {
	p.sent = append(p.sent, pacedChunk{now, size})
	p.flight += size
}

// ack: the other side has the first n chunks.
func (p *filePace) ack(now time.Time, n int) {
	for ; p.acked < n && len(p.sent) > 0; p.acked++ {
		c := p.sent[0]
		p.sent, p.flight = p.sent[1:], p.flight-c.size
		took := now.Sub(c.at)
		if p.base == 0 || took < p.base {
			p.base = took
		}
		switch {
		case took > p.base+paceQueue:
			p.steady = true
			if c.at.After(p.lowered) { // what was sent before the last step down says nothing about it
				if p.window == paceMin { // so little can't be what takes long: the way itself has become longer
					p.base = took
				}
				p.lowered = now
				p.window = max(p.window*7/10, paceMin)
			}
		case p.steady:
			p.window = min(p.window+c.size*(32<<10)/p.window, paceMax)
		default:
			p.window = min(p.window+c.size, paceMax)
		}
	}
}
