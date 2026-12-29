//go:build windows

package main

import (
	"slices"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

// rtcPair negotiates a viewer (offerer) with the host side of p2p.go and
// returns the host's video track (nil when the viewer offered no video).
func rtcPair(t *testing.T, wantVideo bool) (viewer *webrtc.PeerConnection, v *videoTrack, got chan *webrtc.TrackRemote) {
	t.Helper()
	viewer, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	return negotiate(t, viewer, wantVideo)
}

func negotiate(t *testing.T, viewer *webrtc.PeerConnection, wantVideo bool) (_ *webrtc.PeerConnection, v *videoTrack, got chan *webrtc.TrackRemote) {
	t.Helper()
	t.Cleanup(func() { viewer.Close() })
	if _, err := viewer.CreateDataChannel("mydesk", nil); err != nil {
		t.Fatal(err)
	}
	if wantVideo {
		if _, err := viewer.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo,
			webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	got = make(chan *webrtc.TrackRemote, 1)
	viewer.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { got <- tr })
	offer, _ := viewer.CreateOffer(nil)
	gv := webrtc.GatheringCompletePromise(viewer)
	viewer.SetLocalDescription(offer)
	<-gv

	host, estimate, err := newRTCPeer(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.Close() })
	acceptChannel(host)
	if err := host.SetRemoteDescription(*viewer.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	v, err = attachVideo(host, estimate)
	if err != nil {
		t.Fatal(err)
	}
	answer, _ := host.CreateAnswer(nil)
	gh := webrtc.GatheringCompletePromise(host)
	host.SetLocalDescription(answer)
	<-gh
	if err := viewer.SetRemoteDescription(*host.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	return viewer, v, got
}

// Extra channels need no sign-in and each one buffers: they end the connection.
func TestSecondChannelEndsConnection(t *testing.T) {
	viewer, _, _ := rtcPair(t, false)
	state := make(chan webrtc.PeerConnectionState, 9)
	viewer.OnConnectionStateChange(func(s webrtc.PeerConnectionState) { state <- s })
	want := func(ok ...webrtc.PeerConnectionState) {
		t.Helper()
		for late := time.After(15 * time.Second); ; {
			select {
			case s := <-state:
				if slices.Contains(ok, s) {
					return
				}
			case <-late:
				t.Fatalf("never %v", ok)
			}
		}
	}
	want(webrtc.PeerConnectionStateConnected)
	if _, err := viewer.CreateDataChannel("mydesk", nil); err != nil {
		t.Fatal(err)
	}
	want(webrtc.PeerConnectionStateClosed, webrtc.PeerConnectionStateDisconnected, webrtc.PeerConnectionStateFailed)
}

func TestVideoTrackNeedsH264(t *testing.T) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, PayloadType: 96,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatal(err)
	}
	viewer, err := webrtc.NewAPI(webrtc.WithMediaEngine(m)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { viewer.Close() })
	if _, v, _ := negotiate(t, viewer, true); v != nil {
		t.Fatal("a viewer that can't decode H.264 must get JPEG frames, not a dead track")
	}
}

func TestVideoTrackOnlyWhenOffered(t *testing.T) {
	if _, v, _ := rtcPair(t, false); v != nil {
		t.Fatal("a viewer without a video m-line must get no track (JPEG fallback)")
	}
}

func TestVideoTrackDeliversH264AndKeyRequests(t *testing.T) {
	const w, h = 640, 360
	enc, err := newH264Encoder(w, h, 30, 1_000_000, false, nil)
	if err != nil {
		t.Skipf("no H.264 encoder: %v", err)
	}
	defer enc.Close()
	peer, _, err := newRTCPeer(webrtc.Configuration{}) // knows the extensions a browser knows
	if err != nil {
		t.Fatal(err)
	}
	viewer, v, got := negotiate(t, peer, true)
	if v == nil {
		t.Fatal("no video track although the viewer offered one")
	}
	pix := make([]byte, w*h*4)
	stop, stopped := make(chan struct{}), make(chan struct{})
	defer func() { close(stop); <-stopped }() // the encoder is closed after that
	go func() { // stream until the test ends
		defer close(stopped)
		for f := 0; ; f++ {
			select {
			case <-stop:
				return
			case <-time.After(33 * time.Millisecond):
			}
			for i := range pix {
				pix[i] = byte(i + f)
			}
			if au, err := enc.Encode(pix, w, h, f == 0, 0, qpRef); err == nil && len(au) > 0 {
				v.write(au)
			}
		}
	}()
	var tr *webrtc.TrackRemote
	select {
	case tr = <-got:
	case <-time.After(15 * time.Second):
		t.Fatal("viewer got no track")
	}
	if tr.Codec().MimeType != webrtc.MimeTypeH264 {
		t.Fatalf("codec %s", tr.Codec().MimeType)
	}
	ext := map[string]uint8{}
	for _, x := range viewer.GetReceivers()[0].GetParameters().HeaderExtensions {
		ext[x.URI] = uint8(x.ID)
	}
	sawIDR := false
	var ts0 uint32
	var t0 time.Time
	for i := 0; i < 400 && !sawIDR; i++ {
		pkt, _, err := tr.ReadRTP()
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			ts0, t0 = pkt.Timestamp, time.Now()
			if d := pkt.GetExtension(ext[playoutDelayURI]); !slices.Equal(d, playoutDelay) {
				t.Errorf("playout delay % x (%v)", d, ext)
			}
			if d := pkt.GetExtension(ext["http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01"]); len(d) != 2 {
				t.Errorf("the packet number for the bandwidth estimate is % x", d)
			}
		}
		if len(pkt.Payload) == 0 {
			continue
		}
		n := pkt.Payload[0] & 0x1f
		switch {
		case n == 5 || n == 7:
			sawIDR = true
		case n == 24 && len(pkt.Payload) > 3: // STAP-A: first aggregated NAL
			sawIDR = pkt.Payload[3]&0x1f == 7
		case n == 28 && len(pkt.Payload) > 1: // FU-A
			sawIDR = pkt.Payload[1]&0x1f == 5
		}
	}
	if !sawIDR {
		t.Fatal("no key frame arrived")
	}
	// RTP time follows the wall clock (90 kHz), however irregular the frames.
	time.Sleep(500 * time.Millisecond)
	for {
		pkt, _, err := tr.ReadRTP()
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(t0) < 600*time.Millisecond {
			continue
		}
		rate := float64(pkt.Timestamp-ts0) / float64(time.Since(t0).Milliseconds())
		if rate < 70 || rate > 110 {
			t.Fatalf("RTP clock runs at %.1f ticks/ms, want ~90", rate)
		}
		break
	}
	// A picture-loss indication from the viewer reaches the encoder loop.
	viewer.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(tr.SSRC())}})
	deadline := time.Now().Add(5 * time.Second)
	for !v.key.Load() {
		if time.Now().After(deadline) {
			t.Fatal("PLI not seen by the host")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestVideoBitrate(t *testing.T) {
	if b := videoBitrateCap(80, 1920, 1080, 30); b < 5_000_000 || b > 7_000_000 {
		t.Errorf("High at 1080p30: %d", b)
	}
	if b := videoBitrateCap(10, 160, 90, 1); b != videoMinBitrate {
		t.Errorf("tiny stream: %d", b)
	}
	if b := videoTarget(6_000_000, 0); b != videoStartBitrate {
		t.Errorf("no estimate yet: %d", b)
	}
	if b := videoTarget(6_000_000, 2_000_000); b != 1_700_000 {
		t.Errorf("estimate-bound: %d", b)
	}
	if b := videoTarget(1_000_000, 50_000_000); b != 1_000_000 {
		t.Errorf("quality-bound: %d", b)
	}
}
