package main

// WebRTC video track for the screen (docs/PROTOCOL_P2P.md, "Video track").
// A viewer that offers a recvonly video m-line gets the screen as H.264 on
// that track instead of JPEG tiles on the data channel. Send-side bandwidth
// estimation (GCC over transport-cc) steers the encoder's bitrate. The track's
// DTLS fingerprints travel in the MDP-encrypted offer/answer, so SRTP is as
// end-to-end authenticated as the data channel.

import (
	"errors"
	"sync/atomic"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// Pipe-only record types between the service and its desktop helper; never
// on the MDP wire (the service drops them coming from a client).
const (
	innerVideo    = 0x7e // helper -> service: 8-byte LE duration (ns) || Annex B access unit
	innerVideoCtl = 0x7f // service -> helper: key-frame flag (1 byte) || target bitrate (4-byte LE)
)

const (
	videoMinBitrate   = 150_000
	videoMaxBitrate   = 12_000_000
	videoStartBitrate = 1_500_000
	videoHeartbeat    = time.Second // resend the (unchanged) screen this often
)

var errNoVideo = errors.New("no video track on this connection")

// videoWriter is where a session's screen goes: the WebRTC track (*videoTrack).
type videoWriter interface {
	write(au []byte, dur time.Duration) (key bool, bitrate int, err error)
}

// videoSink is the channel's video track, if it has one (svclink.go).
func (c *secureChannel) videoSink() videoWriter {
	if c.video == nil {
		return nil // not a typed nil: callers test for nil
	}
	return c.video
}

// videoTrack is the host's sending side of the screen track.
type videoTrack struct {
	track    *webrtc.TrackLocalStaticSample
	estimate func() cc.BandwidthEstimator
	key      atomic.Bool // the receiver asked for a key frame (PLI/FIR)
}

// newRTCPeer creates a peer connection whose API carries send-side bandwidth
// estimation; estimate returns the connection's estimator once it exists.
func newRTCPeer(conf webrtc.Configuration) (*webrtc.PeerConnection, func() cc.BandwidthEstimator, error) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		return nil, nil, err
	}
	reg := &interceptor.Registry{}
	ctrl, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
		return gcc.NewSendSideBWE(gcc.SendSideBWEInitialBitrate(videoStartBitrate),
			gcc.SendSideBWEMinBitrate(videoMinBitrate), gcc.SendSideBWEMaxBitrate(videoMaxBitrate))
	})
	if err != nil {
		return nil, nil, err
	}
	var est atomic.Pointer[cc.BandwidthEstimator]
	ctrl.OnNewPeerConnection(func(_ string, e cc.BandwidthEstimator) { est.Store(&e) })
	reg.Add(ctrl)
	if err := webrtc.ConfigureTWCCHeaderExtensionSender(m, reg); err != nil {
		return nil, nil, err
	}
	if err := webrtc.RegisterDefaultInterceptors(m, reg); err != nil {
		return nil, nil, err
	}
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(reg)).NewPeerConnection(conf)
	if err != nil {
		return nil, nil, err
	}
	return pc, func() cc.BandwidthEstimator {
		if p := est.Load(); p != nil {
			return *p
		}
		return nil
	}, nil
}

// attachVideo adds the screen track if the remote offer (already set) asks to
// receive video. Returns nil when it does not: that viewer gets JPEG frames.
func attachVideo(pc *webrtc.PeerConnection, estimate func() cc.BandwidthEstimator) (*videoTrack, error) {
	wants := false
	for _, t := range pc.GetTransceivers() {
		if t.Kind() == webrtc.RTPCodecTypeVideo {
			wants = true
		}
	}
	if !wants {
		return nil, nil
	}
	track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
		SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
	}, "screen", "mydesk")
	if err != nil {
		return nil, err
	}
	sender, err := pc.AddTrack(track)
	if err != nil {
		return nil, err
	}
	v := &videoTrack{track: track, estimate: estimate}
	go func() { // RTCP: key-frame requests; the interceptors consume the rest
		for {
			pkts, _, err := sender.ReadRTCP()
			if err != nil {
				return
			}
			for _, p := range pkts {
				switch p.(type) {
				case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
					v.key.Store(true)
				}
			}
		}
	}()
	return v, nil
}

// write sends one access unit and returns the receiver's feedback: whether it
// wants a key frame, and the estimated bandwidth in bits/s (0 = unknown yet).
func (v *videoTrack) write(au []byte, dur time.Duration) (bool, int, error) {
	if err := v.track.WriteSample(media.Sample{Data: au, Duration: dur}); err != nil {
		return false, 0, err
	}
	return v.feedback()
}

func (v *videoTrack) feedback() (bool, int, error) {
	br := 0
	if e := v.estimate(); e != nil {
		br = e.GetTargetBitrate()
	}
	return v.key.Swap(false), br, nil
}

// videoBitrateCap is the most the quality setting allows for a w x h stream:
// about 0.02-0.12 bits per pixel and frame (High: ~6 Mbit/s at 1080p30).
func videoBitrateCap(quality, w, h, fps int) int {
	bpp := 0.02 + 0.1*float64(clampInt(quality, 10, 95))/100
	return clampInt(int(bpp*float64(w*h*fps)), videoMinBitrate, videoMaxBitrate)
}

// videoTarget combines the quality cap with the network estimate.
func videoTarget(capBR, est int) int {
	if est <= 0 {
		return min(capBR, videoStartBitrate)
	}
	// Leave headroom for the data channel (input, files) and RTP overhead.
	return clampInt(min(capBR, est*85/100), videoMinBitrate, videoMaxBitrate)
}
