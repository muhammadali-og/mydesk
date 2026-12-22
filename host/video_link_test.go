//go:build windows

package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/transport/v5/vnet"
	"github.com/pion/webrtc/v4"
)

// simLink is a simulated network path to the viewer: a bottleneck with a
// queue, then a delay that jumps about like Wi-Fi.
type simLink struct {
	host, viewer *webrtc.PeerConnection
	v            *videoTrack
	tr           *webrtc.TrackRemote
	slow         *vnet.TBFQueue
}

func newSimLink(t *testing.T, bits int, delay, jitter time.Duration) *simLink {
	t.Helper()
	ck := func(err error) {
		if err != nil {
			t.Helper()
			t.Fatal(err)
		}
	}
	router, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "10.0.0.0/24", LoggerFactory: logging.NewDefaultLoggerFactory()})
	ck(err)
	hn, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.0.0.1"}})
	ck(err)
	vn, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.0.0.2"}})
	ck(err)
	df, err := vnet.NewDelayFilter(vn, vnet.WithDelay(delay))
	ck(err)
	l := &simLink{slow: vnet.NewTBFQueue(bits, 6000, 1_000_000)}
	q, err := vnet.NewQueue(df, l.slow)
	ck(err)
	ck(router.AddNet(hn))
	ck(router.AddNet(q))
	ck(router.Start())
	stop := make(chan struct{})
	go func() {
		for jitter > 0 {
			select {
			case <-stop:
				return
			case <-time.After(30 * time.Millisecond):
				df.SetDelay(delay + rand.N(jitter))
			}
		}
	}()

	var hs, vs webrtc.SettingEngine
	hs.SetNet(hn)
	hs.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	vs.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	vs.SetNet(vn)
	host, est, err := newRTCPeer(webrtc.Configuration{}, webrtc.WithSettingEngine(hs))
	ck(err)
	viewer, err := webrtc.NewAPI(webrtc.WithSettingEngine(vs)).NewPeerConnection(webrtc.Configuration{})
	ck(err)
	t.Cleanup(func() {
		close(stop)
		viewer.Close()
		host.Close()
		q.Close()
		df.Close()
		router.Stop()
	})
	_, err = viewer.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	ck(err)
	got := make(chan *webrtc.TrackRemote, 1)
	viewer.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { got <- tr })
	up := make(chan struct{})
	host.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			close(up)
		}
	})
	offer, err := viewer.CreateOffer(nil)
	ck(err)
	gv := webrtc.GatheringCompletePromise(viewer)
	ck(viewer.SetLocalDescription(offer))
	<-gv
	ck(host.SetRemoteDescription(*viewer.LocalDescription()))
	l.v, err = attachVideo(host, est)
	ck(err)
	answer, err := host.CreateAnswer(nil)
	ck(err)
	gh := webrtc.GatheringCompletePromise(host)
	ck(host.SetLocalDescription(answer))
	<-gh
	ck(viewer.SetRemoteDescription(*host.LocalDescription()))
	<-up
	for deadline := time.Now().Add(10 * time.Second); l.tr == nil; { // the track shows up with its first packet
		if time.Now().After(deadline) {
			t.Fatal("no track")
		}
		l.v.write([]byte{0, 0, 0, 1, 0x65, 1, 2, 3})
		select {
		case l.tr = <-got:
		case <-time.After(20 * time.Millisecond):
		}
	}
	l.host, l.viewer = host, viewer
	return l
}

type scene struct {
	name string
	sec  float64
	load float64 // share of the target the picture needs
	bits int     // new link speed
}

func TestVideoOverSlowLink(t *testing.T) {
	if os.Getenv("MYDESK_VIDEO_BENCH") == "" {
		t.Skip("set MYDESK_VIDEO_BENCH=1")
	}
	for _, c := range []struct {
		name string
		bits int
	}{{"wifi 25 Mbit/s", 25_000_000}, {"mobile 5 Mbit/s", 5_000_000}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			l := newSimLink(t, c.bits, 15*time.Millisecond, 25*time.Millisecond)
			lat := make(chan [2]float64, 20000)
			go func() {
				var last uint32
				for {
					p, _, err := l.tr.ReadRTP()
					if err != nil {
						return
					}
					if p.Marker && p.Timestamp != last {
						last = p.Timestamp
						now := uint32(time.Since(l.v.t0) * 90 / time.Millisecond)
						lat <- [2]float64{float64(p.Timestamp) / 90000, float64(int32(now-p.Timestamp)) / 90}
					}
				}
			}()
			const fps = 30
			var marks []float64
			scenes := []scene{{"start", 5, 1, 0}, {"typing", 8, 0.03, 0}, {"scroll", 7, 1, 0}, {"half speed", 6, 1, c.bits / 2}, {"back", 6, 1, c.bits}}
			var rates []string
			sent := map[string]int{}
			var bl backlog
			for _, s := range scenes {
				if s.bits > 0 {
					l.slow.SetRate(s.bits)
				}
				marks = append(marks, time.Since(l.v.t0).Seconds())
				var sum, n int
				for i := 0; i < int(s.sec*fps); i++ {
					start := time.Now()
					_, est := l.v.feedback()
					target := videoTarget(12_000_000, est)
					sum, n = sum+target, n+1
					if bl.ready(start, est) {
						size := float64(target) / 8 / fps * s.load * (0.7 + 0.6*rand.Float64())
						if s.name == "start" && i == 0 {
							size = 250_000
						}
						au := make([]byte, int(size)+8)
						copy(au, []byte{0, 0, 0, 1, 0x65})
						for k := 5; k < len(au); k++ {
							au[k] = 0xaa
						}
						if err := l.v.write(au); err != nil {
							t.Fatal(err)
						}
						bl.add(len(au))
						sent[s.name] += 1
					}
					if d := time.Second/fps - time.Since(start); d > 0 {
						time.Sleep(d)
					}
				}
				rates = append(rates, fmt.Sprintf("%.1f", float64(sum)/float64(n)/1e6))
			}
			time.Sleep(500 * time.Millisecond)
			by := make([][]float64, len(scenes))
			for len(lat) > 0 {
				x := <-lat
				k := len(marks) - 1
				for k > 0 && x[0] < marks[k] {
					k--
				}
				by[k] = append(by[k], x[1])
			}
			for k, s := range scenes {
				d := by[k]
				if len(d) == 0 {
					t.Logf("%-10s nothing arrived", s.name)
					continue
				}
				slices.Sort(d)
				t.Logf("%-10s target %5s Mbit/s  frames %3d of %3d  delay ms: median %4.0f  p95 %5.0f  max %5.0f", s.name, rates[k], len(d), int(s.sec*fps), d[len(d)/2], d[len(d)*95/100], d[len(d)-1])
			}
		})
	}
}
