package main

// Serverless P2P mode: find peers through free public MQTT brokers, then
// connect directly with WebRTC. Spec: docs/PROTOCOL_P2P.md.

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
)

const (
	p2pMaxPending   = 8
	p2pHelloTTL     = 10 * time.Second // until a valid sealed offer arrives
	p2pHelloPerMin  = 30               // global HELLO_C rate limit
	p2pRecentSIDs   = 2 * time.Minute  // replay window
	dcPreAuthMax    = 64 << 10         // record size limit before authentication
	p2pHandshakeTTL = 60 * time.Second
	dcFragment      = 16 << 10
	dcMaxRecord     = 8 << 20
	dcMaxBuffered   = 8 << 20
)

type turnServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

var replyTopicRe = regexp.MustCompile(`^mydesk/v1/c/[0-9a-f]{32}$`)

type p2pService struct {
	srv       *server
	id        string
	mu        sync.Mutex
	online    map[string]bool // broker url -> connected
	lastErr   string
	pending   map[[16]byte]*p2pPending
	recent    map[[16]byte]time.Time // sids already handled (replay / late duplicate)
	hellos    []time.Time
	connected atomic.Int32
	router    routerFinder
}

type p2pPending struct {
	sid    [16]byte
	broker *mqttClient
	reply  string
	in     chan []byte
}

func newP2PService(s *server, id string) *p2pService {
	return &p2pService{srv: s, id: id, online: map[string]bool{}, pending: map[[16]byte]*p2pPending{},
		recent: map[[16]byte]time.Time{}}
}

func (p *p2pService) topicInbox() string    { return "mydesk/v1/h/" + p.id }
func (p *p2pService) topicPresence() string { return "mydesk/v1/p/" + p.id }

// status returns how many brokers are connected and the last error.
func (p *p2pService) status() (int, int, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, ok := range p.online {
		if ok {
			n++
		}
	}
	return n, len(p.online), p.lastErr
}

func (p *p2pService) run(ctx context.Context) {
	cfg := p.srv.auth.config()
	brokers := cfg.Brokers
	if len(brokers) == 0 {
		brokers = defaultBrokers
	}
	var wg sync.WaitGroup
	for _, url := range brokers {
		p.mu.Lock()
		p.online[url] = false
		p.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.brokerLoop(ctx, url)
		}()
	}
	wg.Wait()
}

func (p *p2pService) setOnline(url string, ok bool, err error) {
	p.mu.Lock()
	p.online[url] = ok
	if err != nil {
		p.lastErr = shortErr(err)
	}
	p.mu.Unlock()
}

func (p *p2pService) brokerLoop(ctx context.Context, url string) {
	backoff := 2 * time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := p.brokerSession(ctx, url)
		p.setOnline(url, false, err)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			backoff = 2 * time.Second
		}
		sleepCtx(ctx, backoff)
		backoff = min(backoff*2, 60*time.Second)
	}
}

// presenceFixGap limits how often a stale "offline" is corrected (brokerSession).
const presenceFixGap = 5 * time.Second

// presenceAgain: "online" is said again this often, as a public broker may forget it.
const presenceAgain = 3 * time.Minute

func (p *p2pService) brokerSession(ctx context.Context, url string) error {
	will := &mqttWill{Topic: p.topicPresence(), Payload: []byte("0"), Retain: true}
	c, err := mqttDial(ctx, url, will, 30*time.Second)
	if err != nil {
		return err
	}
	defer func() {
		// a clean disconnect discards the will, so say goodbye ourselves
		gctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		c.Publish(gctx, p.topicPresence(), []byte("0"), true)
		cancel()
		c.Close()
	}()
	// Our own presence too: a "0" that lands while we are connected (the
	// goodbye of a MyDesk instance handing over to us, or the will of our own
	// previous connection that the broker only now noticed was dead) would
	// show this PC offline until the next reconnect. Answer it with "1".
	if err := c.Subscribe(ctx, p.topicInbox(), p.topicPresence()); err != nil {
		return err
	}
	if err := c.Publish(ctx, p.topicPresence(), []byte("1"), true); err != nil {
		return err
	}
	p.setOnline(url, true, nil)
	if !p.srv.auth.config().NoPortMap {
		go p.router.get(ctx) // so that the first viewer in this network needn't wait for it
	}
	// At most one correction per presenceFixGap: anyone can publish to the
	// topic of a public broker, and answering a flood would hit its limits.
	var lastFix time.Time
	var fixLater <-chan time.Time
	fix := func() error {
		lastFix, fixLater = time.Now(), nil
		return c.Publish(ctx, p.topicPresence(), []byte("1"), true)
	}
	again := time.NewTicker(presenceAgain)
	defer again.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-c.Done():
			return c.Err()
		case <-again.C:
			if err := fix(); err != nil {
				return err
			}
		case <-fixLater:
			if err := fix(); err != nil {
				return err
			}
		case m := <-c.Messages():
			switch m.Topic {
			case p.topicInbox():
				p.onEnvelope(ctx, c, m.Payload)
			case p.topicPresence():
				switch {
				case string(m.Payload) == "1" || fixLater != nil:
				case time.Since(lastFix) >= presenceFixGap:
					if err := fix(); err != nil {
						return err
					}
				default:
					fixLater = time.After(presenceFixGap - time.Since(lastFix))
				}
			}
		}
	}
}

// onEnvelope routes `sid || replyLen || replyTopic || record` messages.
func (p *p2pService) onEnvelope(ctx context.Context, c *mqttClient, b []byte) {
	if len(b) < 18 || len(b) > 64<<10 {
		return
	}
	var sid [16]byte
	copy(sid[:], b[:16])
	rl := int(b[16])
	if len(b) < 17+rl+1 {
		return
	}
	reply := string(b[17 : 17+rl])
	rec := b[17+rl:]
	if !replyTopicRe.MatchString(reply) {
		return
	}
	p.mu.Lock()
	pd := p.pending[sid]
	if pd != nil {
		p.mu.Unlock()
		if pd.broker == c { // copies via other brokers are duplicates
			select {
			case pd.in <- rec:
			default:
			}
		}
		return
	}
	if rec[0] != recHelloC || len(p.pending) >= p2pMaxPending || !p.allowHello(sid) {
		p.mu.Unlock()
		return
	}
	pd = &p2pPending{sid: sid, broker: c, reply: reply, in: make(chan []byte, 16)}
	pd.in <- rec
	p.pending[sid] = pd
	p.mu.Unlock()
	go p.serve(ctx, pd)
}

// allowHello applies the replay window and the global HELLO_C rate limit.
// Called with p.mu held.
func (p *p2pService) allowHello(sid [16]byte) bool {
	now := time.Now()
	if t, ok := p.recent[sid]; ok && now.Sub(t) < p2pRecentSIDs {
		return false
	}
	if len(p.recent) > 2000 {
		for k, t := range p.recent {
			if now.Sub(t) >= p2pRecentSIDs {
				delete(p.recent, k)
			}
		}
	}
	keep := p.hellos[:0]
	for _, t := range p.hellos {
		if now.Sub(t) < time.Minute {
			keep = append(keep, t)
		}
	}
	p.hellos = keep
	if len(p.hellos) >= p2pHelloPerMin {
		return false
	}
	p.hellos = append(p.hellos, now)
	p.recent[sid] = now
	return true
}

func (p *p2pService) forget(pd *p2pPending) {
	p.mu.Lock()
	if p.pending[pd.sid] == pd {
		delete(p.pending, pd.sid)
	}
	p.mu.Unlock()
}

// mqttSigPipe is the record pipe for the signaling phase.
type mqttSigPipe struct{ pd *p2pPending }

func (m mqttSigPipe) ReadRecord(ctx context.Context) ([]byte, error) {
	select {
	case r := <-m.pd.in:
		return r, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-m.pd.broker.Done():
		return nil, errors.New("broker connection lost")
	}
}

func (m mqttSigPipe) WriteRecord(ctx context.Context, rec []byte) error {
	return m.pd.broker.Publish(ctx, m.pd.reply, append(m.pd.sid[:len(m.pd.sid):len(m.pd.sid)], rec...), false)
}

func (m mqttSigPipe) Close() {}

func (p *p2pService) iceConfig() webrtc.Configuration {
	cfg := p.srv.auth.config()
	stun := cfg.STUNServers
	if len(stun) == 0 {
		stun = defaultICEServers
	}
	conf := webrtc.Configuration{ICEServers: []webrtc.ICEServer{{URLs: stun}}}
	for _, t := range cfg.TURNServers {
		conf.ICEServers = append(conf.ICEServers, webrtc.ICEServer{URLs: t.URLs, Username: t.Username, Credential: t.Credential})
	}
	return conf
}

// serve runs one incoming P2P connection: handshake over MQTT, WebRTC
// upgrade, then the normal authentication and session over the data channel.
func (p *p2pService) serve(ctx context.Context, pd *p2pPending) {
	s := p.srv
	defer p.forget(pd)

	// Half-open handshakes from strangers must not hold slots for long.
	octx, ocancel := context.WithTimeout(ctx, p2pHelloTTL)
	defer ocancel()
	hctx, cancel := context.WithTimeout(ctx, p2pHandshakeTTL)
	defer cancel()
	ai := s.helloAuth(s.auth.config())
	ch, th, hc, err := hostHandshake(octx, mqttSigPipe{pd}, s.ident, p.id, s.deviceName(), ai)
	if err != nil {
		return
	}
	inner, data, err := ch.Recv(octx)
	var offer struct{ T, SDP string }
	if err != nil || inner != innerJSON || json.Unmarshal(data, &offer) != nil || offer.T != "rtc_offer" || len(offer.SDP) > 32<<10 {
		return
	}

	pc, estimate, err := newRTCPeer(p.iceConfig())
	if err != nil {
		s.logf("p2p: %v", err)
		return
	}
	defer pc.Close()
	dcCh := acceptChannel(pc)
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer.SDP}); err != nil {
		return
	}
	video, err := attachVideo(pc, estimate)
	if err != nil {
		s.logf("p2p: video track: %v", err) // the session falls back to JPEG frames
	}
	audio, err := attachAudio(pc)
	if err != nil {
		s.logf("p2p: audio track: %v", err)
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	extra, giveBack := p.askRouter(hctx, pc)
	defer giveBack()
	if err := pc.SetLocalDescription(answer); err != nil {
		return
	}
	select {
	case <-gathered:
	case <-time.After(4 * time.Second):
	case <-hctx.Done():
		return
	}
	sdp := pc.LocalDescription().SDP
	select {
	case add := <-extra:
		if add != nil {
			sdp = add(sdp)
		}
	case <-time.After(routerPatience):
	}
	if err := ch.SendJSON(hctx, map[string]string{"t": "rtc_answer", "sdp": sdp}); err != nil {
		return
	}

	var pipe *dcPipe
	select {
	case pipe = <-dcCh:
	case <-hctx.Done():
		s.logf("p2p: direct connection to %s could not be established", cleanName(hc.Name))
		return
	}
	cancel()
	p.forget(pd) // signaling done; nothing more goes over MQTT
	if s.incoming.Add(1) > maxIncoming {
		s.incoming.Add(-1)
		return
	}
	defer s.incoming.Add(-1)
	ch.rebind(pipe)
	ch.video, ch.audio = video, audio
	ip := "p2p"
	if pair, err := pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair(); err == nil && pair != nil {
		if a := net.ParseIP(pair.Remote.Address); a != nil {
			ip = a.String()
		}
	}
	s.logf("p2p: direct connection with %s (%s)", cleanName(hc.Name), ip)
	s.authAndServe(ctx, ch, th, cleanName(hc.Name), ip, ai, p.id)
}

// routerPatience is how much longer than STUN the router may take.
const routerPatience = 700 * time.Millisecond

// askRouter gets a port from the router as soon as the connection's own is
// known (portmap.go). What comes adds it to the answer; nil if there is none.
// Call it before SetLocalDescription, and giveBack when the connection has ended.
func (p *p2pService) askRouter(ctx context.Context, pc *webrtc.PeerConnection) (extra <-chan func(string) string, giveBack func()) {
	out, done := make(chan func(string) string, 1), make(chan struct{})
	if p.srv.auth.config().NoPortMap {
		close(out)
		return out, func() {}
	}
	ours := make(chan netip.AddrPort, 16)
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil || c.Typ != webrtc.ICECandidateTypeHost || c.Protocol != webrtc.ICEProtocolUDP {
			return
		}
		if a, err := netip.ParseAddr(c.Address); err == nil {
			select {
			case ours <- netip.AddrPortFrom(a, c.Port):
			default:
			}
		}
	})
	go func() {
		defer close(out)
		r := p.router.get(ctx)
		for r != nil {
			select {
			case <-ctx.Done():
				return
			case a := <-ours:
				if a.Addr() != r.local {
					continue
				}
				// not ctx: that ends once the viewer got in another way, and the router may have opened the port by then
				octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				outside, back, err := r.open(octx, a.Port())
				cancel()
				if err != nil {
					go p.router.again(r) // it may be another router now, or answer in another way
					p.srv.logf("p2p: no port from the router: %v", err)
					return
				}
				p.srv.logf("p2p: the router leads port %d here", outside.Port())
				out <- func(sdp string) string { return withCandidate(sdp, a, outside) }
				<-done
				back()
				return
			}
		}
	}()
	return out, sync.OnceFunc(func() { close(done) })
}

// acceptChannel returns the viewer's data channel once it is open. A viewer
// opens one; more would only fill our memory, before anyone has signed in, so
// they end the connection.
func acceptChannel(pc *webrtc.PeerConnection) <-chan *dcPipe {
	ch := make(chan *dcPipe, 1)
	var taken atomic.Bool
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() != "mydesk" || !taken.CompareAndSwap(false, true) {
			go pc.Close()
			return
		}
		pipe := newDCPipe(pc, dc) // reader registered before open: no record is lost
		dc.OnOpen(func() { ch <- pipe })
	})
	return ch
}

// ---------- data channel pipe with fragmentation ----------

type dcPipe struct {
	pc     *webrtc.PeerConnection
	dc     *webrtc.DataChannel
	in     chan []byte
	closed chan struct{}
	once   sync.Once
	asm    []byte
	limit  atomic.Int64 // max record size: small until authenticated
}

func newDCPipe(pc *webrtc.PeerConnection, dc *webrtc.DataChannel) *dcPipe {
	p := &dcPipe{pc: pc, dc: dc, in: make(chan []byte, 64), closed: make(chan struct{})}
	p.limit.Store(dcPreAuthMax)
	dc.OnMessage(func(m webrtc.DataChannelMessage) { p.onMessage(m.Data) })
	dc.OnClose(p.Close)
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		if st == webrtc.PeerConnectionStateFailed || st == webrtc.PeerConnectionStateClosed {
			p.Close()
		}
	})
	return p
}

// onMessage reassembles `flag || payload` fragments (0 whole, 1 more, 2 last).
func (p *dcPipe) onMessage(b []byte) {
	if len(b) < 1 {
		return
	}
	flag, payload := b[0], b[1:]
	switch flag {
	case 0x00:
		if len(p.asm) != 0 || int64(len(payload)) > p.limit.Load() {
			p.Close()
			return
		}
		p.deliver(append([]byte(nil), payload...))
	case 0x01, 0x02:
		if int64(len(p.asm)+len(payload)) > p.limit.Load() {
			p.Close()
			return
		}
		p.asm = append(p.asm, payload...)
		if flag == 0x02 {
			rec := p.asm
			p.asm = nil
			p.deliver(rec)
		}
	default:
		p.Close()
	}
}

func (p *dcPipe) deliver(rec []byte) {
	select {
	case p.in <- rec: // blocks pion's reader when we are slow: natural backpressure
	case <-p.closed:
	}
}

// authed lifts the record size limit once the peer has authenticated.
func (p *dcPipe) authed() { p.limit.Store(dcMaxRecord) }

func (p *dcPipe) ReadRecord(ctx context.Context) ([]byte, error) {
	select {
	case r := <-p.in:
		return r, nil
	case <-p.closed:
		return nil, errors.New("connection closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *dcPipe) WriteRecord(ctx context.Context, rec []byte) error {
	for p.dc.BufferedAmount() > dcMaxBuffered {
		select {
		case <-p.closed:
			return errors.New("connection closed")
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	for off := 0; ; {
		end := min(off+dcFragment, len(rec))
		flag := byte(0x00)
		if off > 0 || end < len(rec) {
			flag = 0x01
			if end == len(rec) {
				flag = 0x02
			}
		}
		msg := make([]byte, 1+end-off)
		msg[0] = flag
		copy(msg[1:], rec[off:end])
		if err := p.dc.Send(msg); err != nil {
			return err
		}
		if end == len(rec) {
			return nil
		}
		off = end
	}
}

func (p *dcPipe) Close() {
	p.once.Do(func() {
		close(p.closed)
		p.dc.Close()
		p.pc.Close()
	})
}
