package main

// How fast the link to a viewer is, from the viewer's transport-cc reports.
// It replaces pion's GCC for two things a remote desktop hits all the time:
// GCC takes a jump in Wi-Fi delay during a quiet moment for congestion and
// falls to 85% of the few bytes then being sent, and it climbs back at 8% a
// second. Here only a queue that lasts (even the fastest packet of a report
// is late) slows us down, to what really got through; the rate then doubles
// about once a second while the link is used and has no queue.

import (
	"math"
	"sync"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

const (
	rateHistory  = 1 << 13                // packets remembered until reported
	rateQueueBad = 45 * time.Millisecond  // delay above the link's best that means congestion
	rateQueueLow = 20 * time.Millisecond  // below this there is room for more
	rateWindow   = 400 * time.Millisecond // over which throughput and loss are taken
	rateLoad     = 150 * time.Millisecond // over which the rate we send at is taken
	rateBaseAge  = 10 * time.Second       // the best delay is forgotten after this (clocks drift, routes change)
	rateCeilAge  = 15 * time.Second       // so is the speed at which the link last filled up
	ratePace     = 2.5                    // a frame leaves at this multiple of the rate: quickly, but not as one burst
)

type sentPacket struct {
	seq  uint16
	size int
	at   time.Time // zero: free, or already reported
}

type ackedPacket struct {
	arrival time.Duration // on the viewer's clock
	size    int
	lost    bool
	seen    time.Time
}

// linkRate is the cc.BandwidthEstimator of one peer connection.
type linkRate struct {
	pacer *gcc.LeakyBucketPacer

	mu        sync.Mutex
	rate      int
	sent      [rateHistory]sentPacket
	acked     []ackedPacket // the last rateWindow
	load      float64       // decaying sum of the bits sent
	loadAt    time.Time
	base      [2]time.Duration
	baseSince time.Time
	wasFull   bool // the last report showed a queue
	ceil      int  // throughput when the link was last full, 0 = not known
	ceilAt    time.Time
	lastDown  time.Time
	lastUp    time.Time
	onChange  func(int)
}

func newLinkRate() *linkRate {
	l := &linkRate{pacer: gcc.NewLeakyBucketPacer(videoStartBitrate)}
	l.setRate(videoStartBitrate)
	return l
}

// setRate is called with mu held (or before anyone else has l).
func (l *linkRate) setRate(r int) {
	l.rate = clampInt(r, videoMinBitrate, videoMaxBitrate)
	l.pacer.SetTargetBitrate(int(float64(l.rate) * ratePace / 1.5)) // the pacer adds its own 1.5
}

const transportCCURI = "http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01"

func (l *linkRate) AddStream(info *interceptor.StreamInfo, w interceptor.RTPWriter) interceptor.RTPWriter {
	var ext uint8
	for _, e := range info.RTPHeaderExtensions {
		if e.URI == transportCCURI {
			ext = uint8(e.ID)
		}
	}
	send := interceptor.RTPWriterFunc(func(h *rtp.Header, payload []byte, a interceptor.Attributes) (int, error) {
		var tcc rtp.TransportCCExtension
		if ext != 0 && tcc.Unmarshal(h.GetExtension(ext)) == nil {
			l.mu.Lock()
			l.onSent(tcc.TransportSequence, h.MarshalSize()+len(payload), time.Now())
			l.mu.Unlock()
		}
		return w.Write(h, payload, a)
	})
	if info.ClockRate == audioRate { // sound is tiny and must not wait behind a picture
		return send
	}
	l.pacer.AddStream(info.SSRC, send)
	return l.pacer
}

// onSent is called with mu held.
func (l *linkRate) onSent(seq uint16, size int, now time.Time) {
	l.sent[seq%rateHistory] = sentPacket{seq, size, now}
	l.load = l.sending(now)*rateLoad.Seconds() + float64(size*8)
	l.loadAt = now
}

// sending is the bits/s given to the link lately.
func (l *linkRate) sending(now time.Time) float64 {
	return l.load * math.Exp(-float64(now.Sub(l.loadAt))/float64(rateLoad)) / rateLoad.Seconds()
}

func (l *linkRate) WriteRTCP(pkts []rtcp.Packet, _ interceptor.Attributes) error {
	for _, p := range pkts {
		if fb, ok := p.(*rtcp.TransportLayerCC); ok {
			l.report(fb, time.Now())
		}
	}
	return nil
}

// report takes in one transport-cc report.
func (l *linkRate) report(fb *rtcp.TransportLayerCC, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	arrival := time.Duration(fb.ReferenceTime) * 64 * time.Millisecond
	seq, left, deltas := fb.BaseSequenceNumber, int(fb.PacketStatusCount), fb.RecvDeltas
	n, lost, best := 0, 0, time.Duration(0)
	burst, first, last := 0, time.Duration(0), time.Duration(0) // this report's packets after its first
	packet := func(symbol uint16) {
		if left--; left < 0 {
			return
		}
		got := symbol == rtcp.TypeTCCPacketReceivedSmallDelta || symbol == rtcp.TypeTCCPacketReceivedLargeDelta
		if got {
			if len(deltas) == 0 {
				left = 0 // malformed
				return
			}
			arrival += time.Duration(deltas[0].Delta) * time.Microsecond
			deltas = deltas[1:]
		}
		s := &l.sent[seq%rateHistory]
		if s.seq == seq && !s.at.IsZero() {
			l.acked = append(l.acked, ackedPacket{arrival, s.size, !got, now})
			if got {
				if d := arrival - time.Duration(s.at.UnixNano()); n == 0 || d < best {
					best = d
				}
				if n == 0 {
					first = arrival
				} else {
					burst += s.size
				}
				n++
				last = max(last, arrival)
				s.at = time.Time{}
			} else {
				lost++
			}
		}
		seq++
	}
	for _, c := range fb.PacketChunks {
		switch c := c.(type) {
		case *rtcp.RunLengthChunk:
			for i := 0; i < int(c.RunLength) && left > 0; i++ {
				packet(c.PacketStatusSymbol)
			}
		case *rtcp.StatusVectorChunk:
			for _, s := range c.SymbolList {
				packet(s)
			}
		}
	}
	if n+lost > 0 {
		// While a queue lasts, packets arrive as fast as the link lets them.
		l.adjust(now, best, n, int(float64(burst*8)/max(last-first, 10*time.Millisecond).Seconds()))
	}
}

// adjust sets the rate after a report of n packets, the fastest of which took
// best (on two unrelated clocks: only differences mean something) and which
// came in at burst bits/s.
func (l *linkRate) adjust(now time.Time, best time.Duration, n, burst int) {
	queue := time.Duration(0)
	if n > 0 { // else everything was lost
		if l.baseSince.IsZero() {
			l.base = [2]time.Duration{best, best}
			l.baseSince = now
		} else if now.Sub(l.baseSince) > rateBaseAge/2 {
			l.base = [2]time.Duration{best, l.base[0]}
			l.baseSince = now
		}
		l.base[0] = min(l.base[0], best)
		queue = best - min(l.base[0], l.base[1])
	}

	for len(l.acked) > rateHistory || len(l.acked) > 0 && now.Sub(l.acked[0].seen) > rateWindow {
		l.acked = l.acked[1:]
	}
	bytes, got, lost := 0, 0, 0
	first, last := time.Duration(1<<62), time.Duration(0)
	for _, a := range l.acked {
		if a.lost {
			lost++
			continue
		}
		got++
		bytes += a.size
		first, last = min(first, a.arrival), max(last, a.arrival)
	}
	through := int(float64(bytes*8) / max(last-first, rateWindow/2).Seconds())
	loss := float64(lost) / float64(got+lost)
	if now.Sub(l.ceilAt) > rateCeilAge {
		l.ceil = 0
	}

	// A late packet says nothing about the speed when we hardly send, and one
	// late report may be a hiccup of the Wi-Fi.
	full := n >= 5 && queue > rateQueueBad && l.sending(now) > float64(l.rate)*0.4
	lasting := full && l.wasFull
	l.wasFull = full
	switch {
	case lasting || (got+lost > 20 && loss > 0.1):
		if now.Sub(l.lastDown) < 250*time.Millisecond {
			return
		}
		l.lastDown = now
		if lasting {
			l.ceil, l.ceilAt = max(through, burst), now
			if r := l.ceil * 85 / 100; r < l.rate {
				l.changed(r)
			}
		} else {
			l.changed(int(float64(l.rate) * (1 - loss/2)))
		}
	case queue < rateQueueLow && loss < 0.02 && through > l.rate*6/10: // used and flowing
		dt := min(now.Sub(l.lastUp), 200*time.Millisecond).Seconds()
		l.lastUp = now
		grow := 0.8 // a second, compounding
		if l.ceil > 0 && l.rate > l.ceil*85/100 {
			grow = 0.1 // near where it filled up last time
		}
		l.changed(l.rate + int(float64(l.rate)*grow*dt) + 1000)
	case queue < rateQueueLow && loss < 0.02 && n >= 10 && burst*8/10 > l.rate && (l.ceil == 0 || l.rate < l.ceil*85/100):
		// One frame's packets came through faster than the rate: the link has
		// more to give, even if a quiet screen seldom asks for it.
		l.lastUp = now
		l.changed(min(l.rate*5/4, burst*8/10))
	default:
		l.lastUp = now
	}
}

func (l *linkRate) changed(r int) {
	l.setRate(r)
	if l.onChange != nil {
		go l.onChange(l.rate)
	}
}

func (l *linkRate) GetTargetBitrate() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rate
}

func (l *linkRate) OnTargetBitrateChange(f func(int)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onChange = f
}

func (l *linkRate) GetStats() map[string]any { return nil }

func (l *linkRate) Close() error { return l.pacer.Close() }
