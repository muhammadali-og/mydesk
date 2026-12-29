package main

// WebRTC video track for the screen (docs/PROTOCOL_P2P.md, "Video track").
// A viewer that offers a recvonly video m-line gets the screen as H.264 on
// that track instead of JPEG tiles on the data channel. Send-side bandwidth
// estimation (netrate.go, over transport-cc) steers the encoder's bitrate. The track's
// DTLS fingerprints travel in the MDP-encrypted offer/answer, so SRTP is as
// end-to-end authenticated as the data channel.

import (
	"errors"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

// Pipe-only record types between the service and its desktop helper; never
// on the MDP wire (the service drops them coming from a client).
const (
	innerVideo    = 0x7e // helper -> service: one Annex B access unit
	innerVideoCtl = 0x7f // service -> helper: key-frame flag (1 byte) || target bitrate (4-byte LE)
)

const (
	videoMinBitrate   = 150_000
	videoMaxBitrate   = 40_000_000
	videoStartBitrate = 4_000_000
	videoHeartbeat    = time.Second // resend the (unchanged) screen this often
	videoMTU          = 1200        // RTP packet size, as pion's own tracks use
	videoMaxFails     = 5           // encoder errors in a row before falling back to JPEG
)

// h264High finds an offer to decode the High profile in packets of the kind we send.
var h264High = regexp.MustCompile(`(?i)packetization-mode=1;profile-level-id=6400`)

// playoutDelay tells the viewer to show each picture as soon as it can. Without
// it Chromium's receiver smooths them out first: 24 ms later, and it dropped
// some on the way (measured on a clean line).
const playoutDelayURI = "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay"

var playoutDelay = []byte{0, 0, 0} // from 0 to 0 ms

var errNoVideo = errors.New("no video track on this connection")

// videoWriter is where a session's screen goes: the WebRTC track (*videoTrack).
type videoWriter interface {
	write(au []byte) error
	// feedback reports whether the receiver asked for a key frame since the
	// last call, and the estimated bandwidth in bits/s (0 = not known yet).
	feedback() (key bool, bitrate int)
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
	mu       sync.Mutex // write
	track    *webrtc.TrackLocalStaticRTP
	delayID  uint8 // of the playout delay in the packets; 0: the viewer doesn't know it
	pk       rtp.Packetizer
	t0       time.Time
	estimate func() cc.BandwidthEstimator
	high     bool        // the viewer decodes High profile
	key      atomic.Bool // the receiver asked for a key frame (PLI/FIR)
}

// newRTCPeer creates a peer connection whose API carries send-side bandwidth
// estimation; estimate returns the connection's estimator once it exists.
func newRTCPeer(conf webrtc.Configuration, opts ...func(*webrtc.API)) (*webrtc.PeerConnection, func() cc.BandwidthEstimator, error) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		return nil, nil, err
	}
	if err := m.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: playoutDelayURI}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, nil, err
	}
	reg := &interceptor.Registry{}
	ctrl, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
		return newLinkRate(), nil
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
	pc, err := webrtc.NewAPI(append(opts, webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(reg))...).NewPeerConnection(conf)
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
// receive video and can decode H.264. Returns nil otherwise: that viewer gets
// JPEG frames.
func attachVideo(pc *webrtc.PeerConnection, estimate func() cc.BandwidthEstimator) (*videoTrack, error) {
	wants := false
	for _, t := range pc.GetTransceivers() {
		if t.Kind() == webrtc.RTPCodecTypeVideo {
			wants = true
		}
	}
	if rd := pc.RemoteDescription(); !wants || rd == nil || !strings.Contains(strings.ToUpper(rd.SDP), "H264/90000") {
		return nil, nil
	}
	profile := "42e01f"
	high := h264High.MatchString(pc.RemoteDescription().SDP)
	if high {
		profile = "64001f"
	}
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
		SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + profile,
	}, "screen", "mydesk")
	if err != nil {
		return nil, err
	}
	sender, err := pc.AddTrack(track)
	if err != nil {
		return nil, err
	}
	v := &videoTrack{track: track, high: high, estimate: estimate, t0: time.Now(),
		pk: rtp.NewPacketizer(videoMTU, 0, 0, &codecs.H264Payloader{}, rtp.NewRandomSequencer(), 90000)}
	for _, x := range sender.GetParameters().HeaderExtensions {
		if x.URI == playoutDelayURI {
			v.delayID = uint8(x.ID)
		}
	}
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

// write sends one access unit, stamped with the wall clock (90 kHz): screen
// frames come at irregular times, and the receiver's jitter buffer must see
// when each one was really taken.
func (v *videoTrack) write(au []byte) error {
	v.mu.Lock() // an encoder that was replaced may still be sending its last frame
	defer v.mu.Unlock()
	ts := uint32(time.Since(v.t0) * 90 / time.Millisecond)
	for _, p := range v.pk.Packetize(au, 0) {
		p.Timestamp = ts
		if v.delayID != 0 {
			if err := p.SetExtension(v.delayID, playoutDelay); err != nil {
				return err
			}
		}
		if err := v.track.WriteRTP(p); err != nil {
			return err
		}
	}
	return nil
}

func (v *videoTrack) feedback() (bool, int) {
	br := 0
	if e := v.estimate(); e != nil {
		br = e.GetTargetBitrate()
	}
	return v.key.Swap(false), br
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
