package main

// The PC's sound (docs/PROTOCOL_P2P.md, "Audio track"): what the speakers
// play, as Opus on a WebRTC audio track. The viewer switches it on and off
// with {"t":"audio","on":…}.

import (
	"context"
	"encoding/binary"
	"errors"
	"time"

	"github.com/pion/opus"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// innerAudio is a pipe-only record like innerVideo: helper -> service,
// timestamp (4-byte LE) || one Opus packet.
const innerAudio = 0x7d

const (
	audioRate    = 48000
	audioFrame   = audioRate / 50 // 20 ms
	audioBitrate = 96_000
	audioQuiet   = 25 // after this many silent frames (0.5 s) nothing is sent
)

var errNoAudio = errors.New("no audio track on this connection")

type audioWriter interface {
	writeAudio(ts uint32, pkt []byte) error
}

func (c *secureChannel) audioSink() audioWriter {
	if c.audio == nil {
		return nil // not a typed nil: callers test for nil
	}
	return c.audio
}

type audioTrack struct {
	track *webrtc.TrackLocalStaticRTP
	seq   uint16
	next  uint32 // timestamp that follows the last packet without a gap
}

// attachAudio adds the sound track if the remote offer (already set) has an
// audio m-line; nil otherwise.
func attachAudio(pc *webrtc.PeerConnection) (*audioTrack, error) {
	wants := false
	for _, t := range pc.GetTransceivers() {
		wants = wants || t.Kind() == webrtc.RTPCodecTypeAudio
	}
	if !wants {
		return nil, nil
	}
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeOpus, ClockRate: audioRate, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1",
	}, "sound", "mydesk-sound") // its own stream: the picture must not wait for the sound
	if err != nil {
		return nil, err
	}
	sender, err := pc.AddTrack(track)
	if err != nil {
		return nil, err
	}
	go func() { // the interceptors need RTCP to be read
		b := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(b); err != nil {
				return
			}
		}
	}()
	return &audioTrack{track: track}, nil
}

// writeAudio is called from one goroutine.
func (a *audioTrack) writeAudio(ts uint32, pkt []byte) error {
	a.seq++
	h := rtp.Header{Version: 2, SequenceNumber: a.seq, Timestamp: ts, Marker: ts != a.next} // marker: first after silence
	a.next = ts + audioFrame
	return a.track.WriteRTP(&rtp.Packet{Header: h, Payload: pkt})
}

// audioFramer cuts captured sound into 20 ms frames on a steady clock and
// drops lasting silence. The system delivers nothing while nothing plays, so
// after a pause the clock jumps ahead by the time that passed.
type audioFramer struct {
	t0    time.Time
	buf   []byte // s16le stereo, less than one frame between calls
	ts    uint32
	last  time.Time
	quiet int
	emit  func(ts uint32, frame []byte) error
}

const audioFrameBytes = audioFrame * 4

func (f *audioFramer) push(pcm []byte, now time.Time) error {
	if f.t0.IsZero() {
		f.t0, f.last = now, now
	}
	if f.last.IsZero() { // sound switched on again: the clock went on meanwhile
		f.last = f.t0
	}
	if now.Sub(f.last) > 100*time.Millisecond {
		f.buf = f.buf[:0]
		if at := uint32(now.Sub(f.t0).Milliseconds() * audioRate / 1000); int32(at-f.ts) > 0 {
			f.ts = at
		}
	}
	f.last = now
	f.buf = append(f.buf, pcm...)
	for len(f.buf) >= audioFrameBytes {
		frame := f.buf[:audioFrameBytes]
		if silent(frame) {
			f.quiet++
		} else {
			f.quiet = 0
		}
		if f.quiet <= audioQuiet {
			if err := f.emit(f.ts, frame); err != nil {
				return err
			}
		}
		f.ts += audioFrame
		f.buf = f.buf[:copy(f.buf, f.buf[audioFrameBytes:])]
	}
	return nil
}

func silent(pcm []byte) bool {
	for i := 0; i+1 < len(pcm); i += 2 {
		if v := int16(binary.LittleEndian.Uint16(pcm[i:])); v > 1 || v < -1 { // dither
			return false
		}
	}
	return true
}

// setAudio starts or stops sending this PC's sound.
func (ss *session) setAudio(on bool) {
	ss.audioMu.Lock()
	defer ss.audioMu.Unlock()
	if ss.audioStop != nil {
		ss.audioStop()
		ss.audioStop = nil
	}
	if !on || !ss.info.Audio || ss.srv.auth.config().NoAudio {
		return
	}
	ctx, cancel := context.WithCancel(ss.ctx)
	prev := ss.audioDone
	done := make(chan struct{})
	ss.audioStop, ss.audioDone = cancel, done
	go func() {
		defer close(done)
		defer cancel()
		if prev != nil {
			<-prev // the track has one writer
		}
		if err := ss.sendAudio(ctx); err != nil && !errors.Is(err, context.Canceled) {
			ss.srv.logf("sound: %v", err)
			ss.sendJSON(map[string]string{"t": "error", "msg": "The sound of this PC is not available."})
		}
	}()
}

func (ss *session) sendAudio(ctx context.Context) error {
	enc, err := opus.NewEncoder(opus.WithSampleRate(audioRate), opus.WithChannels(2), opus.WithBitrate(audioBitrate),
		opus.WithApplication(opus.ApplicationAudio), opus.WithComplexity(5))
	if err != nil {
		return err
	}
	pkt := make([]byte, 1276) // the largest Opus packet
	// One clock for the whole session: timestamps that start over look ages old
	// to the viewer, which then drops the sound.
	f := &audioFramer{t0: ss.since, emit: func(ts uint32, frame []byte) error {
		n, err := enc.Encode(frame, pkt)
		if err != nil {
			return err
		}
		return ss.tr.SendAudio(ctx, ts, pkt[:n])
	}}
	heard := false
	return ss.srv.captureAudio(ctx, func(pcm []byte) error {
		if !heard && !silent(pcm) {
			heard = true
			ss.srv.logf("sound: sending what this PC plays")
		}
		if ss.srv.auth.config().NoAudio { // switched off in Settings meanwhile
			return context.Canceled
		}
		return f.push(pcm, time.Now())
	})
}
