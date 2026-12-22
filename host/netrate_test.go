package main

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/pion/rtcp"
)

// fakeLink feeds a linkRate the reports a viewer behind a link of so many
// bits/s would send, on a made-up clock.
type fakeLink struct {
	l    *linkRate
	now  time.Time
	free time.Time // when the link has sent everything given to it
	seq  uint16
}

const viewerClock = 7 * time.Hour // the two clocks have nothing in common

// run sends at load (share of the current rate, 60 frames a second) for d.
func (f *fakeLink) run(d time.Duration, bits int, load float64, jitter time.Duration) {
	var arr []time.Time
	first := f.seq
	end := f.now.Add(d)
	for frame := 1; f.now.Before(end); frame++ {
		size := float64(f.l.rate) * load / 8 / 60
		for ; size > 0; size -= 1200 {
			n := int(min(size, 1200))
			f.l.onSent(f.seq, n, f.now)
			f.free = later(f.free, f.now).Add(time.Duration(float64(n*8) / float64(bits) * 1e9))
			arr = append(arr, f.free.Add(20*time.Millisecond))
			f.seq++
		}
		f.now = f.now.Add(time.Second / 60)
		if frame%6 == 0 && len(arr) > 0 {
			late := time.Duration(0)
			if jitter > 0 {
				late = rand.N(jitter)
			}
			t0 := time.Unix(0, 0).Add(-viewerClock)
			fb := &rtcp.TransportLayerCC{BaseSequenceNumber: first, PacketStatusCount: uint16(len(arr)),
				PacketChunks: []rtcp.PacketStatusChunk{&rtcp.RunLengthChunk{PacketStatusSymbol: rtcp.TypeTCCPacketReceivedLargeDelta, RunLength: uint16(len(arr))}}}
			fb.ReferenceTime = uint32(arr[0].Sub(t0) / (64 * time.Millisecond))
			at := t0.Add(time.Duration(fb.ReferenceTime) * 64 * time.Millisecond)
			for _, a := range arr {
				a = a.Add(late)
				fb.RecvDeltas = append(fb.RecvDeltas, &rtcp.RecvDelta{Delta: a.Sub(at).Microseconds()})
				at = a
			}
			f.l.report(fb, f.now)
			arr, first = nil, f.seq
		}
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func TestLinkRate(t *testing.T) {
	f := &fakeLink{l: newLinkRate(), now: time.Unix(1000, 0)}
	defer f.l.Close()
	between := func(what string, lo, hi int) {
		t.Helper()
		if r := f.l.GetTargetBitrate(); r < lo || r > hi {
			t.Errorf("%s: %.1f Mbit/s, want %.1f to %.1f", what, float64(r)/1e6, float64(lo)/1e6, float64(hi)/1e6)
		}
	}
	f.run(4*time.Second, 50_000_000, 1, 0)
	between("a fast link is used within seconds", 15_000_000, videoMaxBitrate)
	f.run(4*time.Second, 5_000_000, 1, 0)
	between("slows down to a slow link", 3_000_000, 5_500_000)
	before := f.l.GetTargetBitrate()
	f.run(10*time.Second, 5_000_000, 0.03, 120*time.Millisecond)
	between("Wi-Fi jitter while hardly anything is sent is not congestion", before*9/10, before*11/10)
	f.run(20*time.Second, 50_000_000, 1, 0)
	between("speeds up again", 12_000_000, videoMaxBitrate)
}

func TestLinkRateLossAndGarbage(t *testing.T) {
	l := newLinkRate()
	defer l.Close()
	now := time.Unix(1000, 0)
	for i := range 40 {
		l.sent[i] = sentPacket{uint16(i), 1200, now}
	}
	fb := &rtcp.TransportLayerCC{PacketStatusCount: 40, PacketChunks: []rtcp.PacketStatusChunk{
		&rtcp.RunLengthChunk{PacketStatusSymbol: rtcp.TypeTCCPacketReceivedSmallDelta, RunLength: 20},
		&rtcp.RunLengthChunk{PacketStatusSymbol: rtcp.TypeTCCPacketNotReceived, RunLength: 20}}}
	for range 20 {
		fb.RecvDeltas = append(fb.RecvDeltas, &rtcp.RecvDelta{Delta: 1000})
	}
	l.report(fb, now.Add(100*time.Millisecond))
	if r := l.GetTargetBitrate(); r > videoStartBitrate*8/10 {
		t.Errorf("half of the packets lost: still %d", r)
	}
	for i := range 100 { // nothing arrives any more
		for j := range 40 {
			l.sent[j] = sentPacket{uint16(j), 1200, now}
		}
		l.report(&rtcp.TransportLayerCC{PacketStatusCount: 40, PacketChunks: []rtcp.PacketStatusChunk{
			&rtcp.RunLengthChunk{PacketStatusSymbol: rtcp.TypeTCCPacketNotReceived, RunLength: 40}}}, now.Add(time.Duration(i+4)*50*time.Millisecond))
	}
	if r := l.GetTargetBitrate(); r > videoMinBitrate*2 || len(l.acked) > rateHistory {
		t.Errorf("all packets lost: still %d, %d kept", r, len(l.acked))
	}
	fb.RecvDeltas = fb.RecvDeltas[:3] // says 20 arrived
	l.report(fb, now.Add(200*time.Millisecond))
	l.report(&rtcp.TransportLayerCC{PacketStatusCount: 9}, now)
}

func TestBacklog(t *testing.T) {
	var b backlog
	now := time.Unix(1000, 0)
	if !b.ready(now, 4_000_000) {
		t.Fatal("nothing sent yet")
	}
	b.add(250_000) // 2 Mbit: half a second
	if b.ready(now.Add(300*time.Millisecond), 4_000_000) {
		t.Error("the link is still busy with the last frame")
	}
	if !b.ready(now.Add(450*time.Millisecond), 4_000_000) {
		t.Error("the link is nearly free")
	}
}
