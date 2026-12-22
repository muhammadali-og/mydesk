package main

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/pion/opus"
	"github.com/pion/webrtc/v4"
)

func tone(samples, from int, amp float64) []byte {
	b := make([]byte, samples*4)
	for i := range samples {
		v := int16(amp * math.Sin(2*math.Pi*440*float64(from+i)/audioRate))
		binary.LittleEndian.PutUint16(b[4*i:], uint16(v)) // left only
	}
	return b
}

func TestAudioFramer(t *testing.T) {
	var ts []uint32
	f := &audioFramer{emit: func(at uint32, frame []byte) error {
		if len(frame) != audioFrameBytes {
			t.Fatalf("frame of %d bytes", len(frame))
		}
		ts = append(ts, at)
		return nil
	}}
	now := time.Unix(1000, 0)
	f.push(tone(480, 0, 9000), now)
	f.push(tone(480+960+100, 480, 9000), now.Add(10*time.Millisecond))
	if len(ts) != 2 || ts[0] != 0 || ts[1] != 960 {
		t.Fatalf("steady sound: %v", ts)
	}
	f.push(tone(960, 0, 9000), now.Add(3*time.Second)) // nothing played in between
	if len(ts) != 3 || ts[2] != 3*audioRate {
		t.Fatalf("after a pause: %v", ts)
	}
	n := len(ts)
	for i := range 100 {
		f.push(make([]byte, audioFrameBytes), now.Add(3*time.Second+time.Duration(i)*20*time.Millisecond))
	}
	if len(ts)-n != audioQuiet {
		t.Fatalf("%d silent frames sent, want %d", len(ts)-n, audioQuiet)
	}
	// Switched off and on: the clock must not start over.
	ts = nil
	again := &audioFramer{t0: now, emit: f.emit}
	again.push(tone(960, 0, 9000), now.Add(60*time.Second))
	if len(ts) != 1 || ts[0] != 60*audioRate {
		t.Fatalf("switched on again: %v", ts)
	}
}

// The viewer switches sound on in a running session and gets decodable stereo Opus.
func TestAudioSession(t *testing.T) {
	viewer, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	viewer.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	got := make(chan *webrtc.TrackRemote, 1)
	viewer.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { got <- tr })
	host, _, err := newRTCPeer(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	offer, _ := viewer.CreateOffer(nil)
	gv := webrtc.GatheringCompletePromise(viewer)
	viewer.SetLocalDescription(offer)
	<-gv
	if err := host.SetRemoteDescription(*viewer.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	track, err := attachAudio(host)
	if err != nil || track == nil {
		t.Fatalf("no audio track: %v", err)
	}
	answer, _ := host.CreateAnswer(nil)
	gh := webrtc.GatheringCompletePromise(host)
	host.SetLocalDescription(answer)
	<-gh
	if err := viewer.SetRemoteDescription(*host.LocalDescription()); err != nil {
		t.Fatal(err)
	}

	srv := testServer()
	var running atomic.Int32
	srv.captureAudio = func(ctx context.Context, push func([]byte) error) error {
		running.Add(1)
		defer running.Add(-1)
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tick.C:
			}
			if err := push(tone(audioFrame, i*audioFrame, 9000)); err != nil {
				return err
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, _ := newDuplex()
	ch, _ := newSecureChannel(a, make([]byte, 32), make([]byte, 32))
	ch.audio = track
	ss := &session{srv: srv, tr: mdpTransport{ch}, ctx: ctx, stop: cancel, info: sessionInfo{Audio: true}}
	ss.handle(&clientMsg{T: "audio", On: true})

	var tr *webrtc.TrackRemote
	select {
	case tr = <-got:
	case <-time.After(15 * time.Second):
		t.Fatal("viewer got no sound")
	}
	dec, err := opus.NewDecoderWithOutput(audioRate, 2)
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]float32, audioFrame*2)
	var left, right float64
	for i := range 25 {
		pkt, _, err := tr.ReadRTP()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dec.DecodeToFloat32(pkt.Payload, pcm); err != nil {
			t.Fatal(err)
		}
		if i >= 10 {
			for j := 0; j < len(pcm); j += 2 {
				left += float64(pcm[j] * pcm[j])
				right += float64(pcm[j+1] * pcm[j+1])
			}
		}
	}
	if left < 1 || right > left/100 {
		t.Errorf("energy left %.2f right %.2f: want the tone on the left only", left, right)
	}

	ss.handle(&clientMsg{T: "audio", On: false})
	for i := 0; running.Load() != 0; i++ {
		if i > 100 {
			t.Fatal("still capturing after it was switched off")
		}
		time.Sleep(20 * time.Millisecond)
	}
	srv.auth.update(func(c *Config) error { c.NoAudio = true; return nil })
	ss.handle(&clientMsg{T: "audio", On: true})
	time.Sleep(50 * time.Millisecond)
	if running.Load() != 0 {
		t.Error("sound was sent although Settings forbids it")
	}
}

// With MYDESK_SOUND_TEST=1: plays a tone far too quiet to hear and expects to
// capture it from the real speakers' output.
func TestLoopbackCapture(t *testing.T) {
	if os.Getenv("MYDESK_SOUND_TEST") == "" {
		t.Skip("set MYDESK_SOUND_TEST=1")
	}
	winmm := syscall.NewLazyDLL("winmm.dll")
	format := [9]uint16{1, 2, audioRate & 0xffff, audioRate >> 16, audioRate * 4 & 0xffff, audioRate * 4 >> 16, 4, 16, 0}
	var h uintptr
	if r, _, _ := winmm.NewProc("waveOutOpen").Call(uintptr(unsafe.Pointer(&h)), 0xffffffff, uintptr(unsafe.Pointer(&format)), 0, 0, 0); r != 0 {
		t.Skipf("no speakers (%d)", r)
	}
	type waveHdr struct {
		data          uintptr
		length, rec   uint32
		user          uintptr
		flags, loops  uint32
		next, reserve uintptr
	}
	snd := tone(audioRate*2, 0, 40) // -58 dB
	hdr := &waveHdr{data: uintptr(unsafe.Pointer(&snd[0])), length: uint32(len(snd))}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	winmm.NewProc("waveOutPrepareHeader").Call(h, uintptr(unsafe.Pointer(hdr)), unsafe.Sizeof(*hdr))
	winmm.NewProc("waveOutWrite").Call(h, uintptr(unsafe.Pointer(hdr)), unsafe.Sizeof(*hdr))
	total, peak := 0, 0
	err := captureAudio(ctx, func(pcm []byte) error {
		total += len(pcm) / 4
		for i := 0; i < len(pcm); i += 2 {
			peak = max(peak, int(int16(binary.LittleEndian.Uint16(pcm[i:]))))
		}
		return nil
	})
	winmm.NewProc("waveOutReset").Call(h)
	winmm.NewProc("waveOutClose").Call(h)
	t.Logf("captured %.2f s, peak %d, ended with %v", float64(total)/audioRate, peak, err)
	if total < audioRate || peak == 0 {
		t.Fatal("captured no sound")
	}
}
