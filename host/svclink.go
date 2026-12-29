package main

// Session plumbing between the SYSTEM service and the desktop helper (service
// mode). Platform independent so it can be tested over net.Pipe; the named
// pipe, process and token handling is in service_windows.go/helper_windows.go.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"
)

// ctrlMsg is a control message on stream 0.
//
//	service -> helper: ask {rid,name,ip,device_id,trust}, status {connected,error},
//	                   reply {rid,ok,found,error}, notice {name,error}, support_code {key}
//	helper -> service: answer {rid,action,trust_days,admin}, sas,
//	                   untrust {rid,key}, untrust_all {rid}, history_clear {rid},
//	                   support {rid}, support_cancel {rid}
//
// The service is the only writer of the machine config (B3b): the helper's
// control window may only reduce access, and does so through the service.
type ctrlMsg struct {
	T         string `json:"t"`
	Rid       string `json:"rid,omitempty"`
	Name      string `json:"name,omitempty"`
	IP        string `json:"ip,omitempty"`
	DeviceID  string `json:"device_id,omitempty"`  // ask: the verified device of the request
	Trust     bool   `json:"trust,omitempty"`      // ask: offer trust durations
	Action    string `json:"action,omitempty"`     // answer
	TrustDays int    `json:"trust_days,omitempty"` // answer, trust_until: 0, 1, 7, 30, 90 or -1 (no expiry)
	Admin     bool   `json:"admin,omitempty"`      // answer: with administrator access
	Key       string `json:"key,omitempty"`        // untrust: trustKey of the entry
	OK        bool   `json:"ok,omitempty"`         // reply
	Found     bool   `json:"found,omitempty"`      // reply to untrust: the entry existed
	Connected bool   `json:"connected,omitempty"`
	Error     string `json:"error,omitempty"`
	Brokers   int    `json:"brokers,omitempty"` // status: P2P brokers the service is connected to
	Total     int    `json:"total,omitempty"`   // status: P2P brokers it tries
}

// serviceOpTimeout bounds a helper -> service config change.
const serviceOpTimeout = 5 * time.Second

var errServiceUnreachable = errors.New("The MyDesk service is not reachable right now. Try again in a moment.")

// rawChannel is the client side of a forwarded session (*secureChannel).
type rawChannel interface {
	Recv(ctx context.Context) (byte, []byte, error)
	Send(ctx context.Context, inner byte, payload []byte) error
}

// fsWorker runs file operations with the signed-in user's rights.
type fsWorker interface {
	do(fn func())
	stop()
}

const sasMinGap = 2 * time.Second

// ---------- service side ----------

// svcLink is the service's connection to the current desktop helper.
type svcLink struct {
	srv   *server
	sas   func() error            // Ctrl+Alt+Del (SendSAS); nil in tests
	power func(kind string) error // powerPC; nil in tests

	mu      sync.Mutex
	pc      *pipeConn
	asks    map[string]chan ctrlMsg
	lastSAS time.Time
}

func newSvcLink(srv *server, sas func() error) *svcLink {
	return &svcLink{srv: srv, sas: sas, asks: map[string]chan ctrlMsg{}}
}

// attach makes pc the current helper connection. Call before pc.run.
func (l *svcLink) attach(pc *pipeConn) {
	pc.onCtrl = func(b []byte) { l.handleCtrl(pc, b) }
	l.mu.Lock()
	l.pc = pc
	l.mu.Unlock()
}

func (l *svcLink) detach(pc *pipeConn) {
	l.mu.Lock()
	if l.pc == pc {
		l.pc = nil
	}
	l.mu.Unlock()
}

func (l *svcLink) current() *pipeConn {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pc
}

// handleCtrl runs on the pipe reader and must not block.
func (l *svcLink) handleCtrl(pc *pipeConn, b []byte) {
	var m ctrlMsg
	if json.Unmarshal(b, &m) != nil {
		return
	}
	switch m.T {
	case "answer":
		l.mu.Lock()
		ch := l.asks[m.Rid]
		l.mu.Unlock()
		if ch != nil {
			select {
			case ch <- m:
			default:
			}
		}
	case "untrust", "untrust_all", "trust_until", "history_clear", "support", "support_cancel":
		if m.Rid != "" {
			go l.configOp(pc, m)
		}
	case "power": // a remote session with control asked; the helper pipe is SYSTEM-only
		if l.power != nil && slices.Contains(powerKinds, m.Action) {
			go func() {
				if err := l.power(m.Action); err != nil {
					l.srv.logf("%s: %v", m.Action, err)
				}
			}()
		}
	case "sas":
		l.mu.Lock()
		ok := l.sas != nil && time.Since(l.lastSAS) >= sasMinGap
		if ok {
			l.lastSAS = time.Now()
		}
		l.mu.Unlock()
		if ok {
			go func() {
				if err := l.sas(); err != nil {
					l.srv.logf("Ctrl+Alt+Del: %v", err)
				} else {
					l.srv.logf("Ctrl+Alt+Del sent")
				}
			}()
		}
	}
}

// configOp performs a config change the helper's control window asked for.
// Only reductions exist here (removing or shortening trust, clearing the
// history), except
// for a support code, which the PC user confirmed in the helper's own prompt.
func (l *svcLink) configOp(pc *pipeConn, m ctrlMsg) {
	r := ctrlMsg{T: "reply", Rid: m.Rid}
	var err error
	switch m.T {
	case "untrust":
		if !trustKeyRe.MatchString(m.Key) {
			err = errors.New("bad key")
			break
		}
		r.Found, err = l.srv.removeTrusted(m.Key)
	case "trust_until":
		if !trustKeyRe.MatchString(m.Key) {
			err = errors.New("bad key")
			break
		}
		r.Found, err = l.srv.retimeTrusted(m.Key, m.TrustDays, true)
	case "untrust_all":
		err = l.srv.clearTrusted()
	case "support":
		var code string
		if code, _, err = l.srv.support.issue(l.srv.auth.now()); err == nil {
			l.srv.logf("support code created")
			err = pc.sendCtrl(ctrlMsg{T: "support_code", Key: code})
		}
	case "support_cancel":
		l.srv.support.clear()
	case "history_clear":
		if err = l.srv.clearHistory(); err == nil {
			l.srv.logf("connection history cleared from the control window")
		}
	}
	if err != nil {
		r.Error = err.Error()
	} else {
		r.OK = true
	}
	_ = pc.sendCtrl(r)
}

// validTrustDays: the durations the PC user can pick (0 = don't trust).
func validTrustDays(d int) bool {
	if d == 0 {
		return true
	}
	_, err := trustUntil(d, time.Time{})
	return err == nil
}

// notice shows a notification through the helper (server.noticeHook).
func (l *svcLink) notice(title, text string) {
	if pc := l.current(); pc != nil {
		_ = pc.sendCtrl(ctrlMsg{T: "notice", Name: title, Error: text})
	}
}

// ask lets the helper show the "incoming connection" prompt to the PC user.
// The service applies its own ask limits first and only then derives the
// device ID (a slow KDF); with a verified device and trust switched on the
// prompt also offers to trust it. The returned trust_days is validated
// here; authAndServe does the grant (B3b).
func (l *svcLink) ask(ctx context.Context, name, ip string, dev *deviceKey) askAnswer {
	reject := askAnswer{action: "reject"}
	pc := l.current()
	if pc == nil {
		return reject
	}
	if !l.srv.asks.admit(ip) {
		return reject
	}
	defer l.srv.asks.release()
	deviceID, offer := "", false
	if dev != nil {
		dev.ensureID()
		deviceID, offer = dev.id, !l.srv.auth.config().TrustOff
	}
	rid := newSID()
	ch := make(chan ctrlMsg, 1)
	l.mu.Lock()
	l.asks[rid] = ch
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.asks, rid)
		l.mu.Unlock()
	}()
	if pc.sendCtrl(ctrlMsg{T: "ask", Rid: rid, Name: name, IP: ip, DeviceID: deviceID, Trust: offer}) != nil {
		return reject
	}
	t := time.NewTimer(approvalTimeout + 5*time.Second)
	defer t.Stop()
	select {
	case m := <-ch:
		if m.Action != "accept" && m.Action != "view" {
			return reject
		}
		ans := askAnswer{action: m.Action, admin: m.Admin && m.Action == "accept"}
		switch {
		case m.TrustDays == 0:
		case !offer || !validTrustDays(m.TrustDays):
			l.srv.logf("ignored trust_days %d from the desktop helper for %s (%s)", m.TrustDays, name, ip)
		default:
			ans.trustDays = m.TrustDays
		}
		return ans
	case <-t.C:
	case <-ctx.Done():
	case <-pc.closed:
	}
	return reject
}

// forward carries an authenticated session between the client's encrypted
// channel and the helper until either side ends it.
func (l *svcLink) forward(ctx context.Context, ch rawChannel, info sessionInfo) {
	pc := l.current()
	var st *pipeStream
	var err error
	if pc != nil {
		st, err = pc.open(info.toWire())
	}
	if pc == nil || err != nil {
		b, _ := json.Marshal(map[string]string{"t": "error", "msg": "The desktop of this PC is not available right now. Try again in a moment."})
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		ch.Send(sctx, innerJSON, b)
		cancel()
		return
	}
	defer st.Close()
	raisePriority() // this process sends the picture: on a busy PC it would wait its turn, and that looks like a slow network
	l.srv.logf("session %s (%s) handed to the desktop helper", info.Name, info.IP)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { // client -> helper
		defer cancel()
		for {
			inner, data, err := ch.Recv(ctx)
			if err != nil {
				return
			}
			if inner == innerVideo || inner == innerVideoCtl || inner == innerAudio {
				continue // pipe-only types: a client must not forge them
			}
			if st.send(inner, data) != nil {
				return
			}
		}
	}()
	var video videoWriter
	if vc, ok := ch.(interface{ videoSink() videoWriter }); ok {
		video = vc.videoSink()
	}
	var audio audioWriter
	if ac, ok := ch.(interface{ audioSink() audioWriter }); ok {
		audio = ac.audioSink()
	}
	if video != nil {
		go func() { // the track's feedback, also while the screen is still
			t := time.NewTicker(100 * time.Millisecond)
			defer t.Stop()
			lastBR := -1
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
				key, br := video.feedback()
				if !key && br == lastBR {
					continue
				}
				lastBR = br
				fb := make([]byte, 5)
				if key {
					fb[0] = 1
				}
				binary.LittleEndian.PutUint32(fb[1:], uint32(br))
				if st.send(innerVideoCtl, fb) != nil {
					return
				}
			}
		}()
	}
	for { // helper -> client
		inner, data, err := st.Recv(ctx)
		if err != nil {
			return
		}
		if inner == innerVideo { // the screen goes on the WebRTC track
			if video != nil && video.write(data) != nil {
				return
			}
			continue
		}
		if inner == innerAudio {
			if audio != nil && len(data) > 4 && audio.writeAudio(binary.LittleEndian.Uint32(data), data[4:]) != nil {
				return
			}
			continue
		}
		wctx, wcancel := context.WithTimeout(ctx, 15*time.Second)
		err = ch.Send(wctx, inner, data)
		wcancel()
		if err != nil {
			return
		}
	}
}

// statusLoop keeps the helper's control window informed about the server
// connection (which only the service has).
func (l *svcLink) statusLoop(ctx context.Context, rv *rendezvous) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if pc := l.current(); pc != nil {
			ok, e := rv.status()
			m := ctrlMsg{T: "status", Connected: ok, Error: e}
			if l.srv.p2p != nil { // serverless reachability, which only the service has
				m.Brokers, m.Total, _ = l.srv.p2p.status()
			}
			_ = pc.sendCtrl(m)
		}
	}
}

// ---------- helper side ----------

// toWire fills the fields the pipe's session-open message carries for a
// verified device: its ID, key and what the viewer was told in auth_ok.
func (info sessionInfo) toWire() sessionInfo {
	info.DeviceID, info.DevicePub, info.TrustSent = "", "", nil
	if d := info.device; d != nil {
		ts := info.trustSent
		info.DeviceID, info.DevicePub, info.TrustSent = d.id, d.pub, &ts
	}
	return info
}

// fromWire rebuilds the device key from a session-open message (helper), so
// the session card shows its trust and trust changes reach the viewer.
func (info sessionInfo) fromWire() sessionInfo {
	info.device, info.trustSent = nil, -1
	if info.DevicePub == "" {
		return info
	}
	spki, err := b64.DecodeString(info.DevicePub)
	if err != nil || len(spki) == 0 || len(spki) > maxDevicePubLen {
		return info
	}
	info.device = &deviceKey{pub: b64.EncodeToString(spki), spki: spki, id: info.DeviceID}
	if info.TrustSent != nil {
		info.trustSent = *info.TrustSent
	}
	return info
}

// helperOps sends the control window's config changes to the service and
// waits for its replies.
type helperOps struct {
	pc      *pipeConn
	mu      sync.Mutex
	pending map[string]chan ctrlMsg
}

func (h *helperOps) deliver(m ctrlMsg) {
	h.mu.Lock()
	ch := h.pending[m.Rid]
	h.mu.Unlock()
	if ch != nil {
		select {
		case ch <- m:
		default:
		}
	}
}

// do runs op ("untrust" with key, "trust_until" with key and days,
// "untrust_all", "history_clear") in the
// service; found reports whether an untrusted entry existed.
func (h *helperOps) do(op, key string, days int) (found bool, err error) {
	rid := newSID()
	ch := make(chan ctrlMsg, 1)
	h.mu.Lock()
	h.pending[rid] = ch
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.pending, rid)
		h.mu.Unlock()
	}()
	if h.pc.sendCtrl(ctrlMsg{T: op, Rid: rid, Key: key, TrustDays: days}) != nil {
		return false, errServiceUnreachable
	}
	t := time.NewTimer(serviceOpTimeout)
	defer t.Stop()
	select {
	case m := <-ch:
		if !m.OK {
			if m.Error == "" {
				m.Error = "the service refused the change"
			}
			return false, errors.New(m.Error)
		}
		return m.Found, nil
	case <-t.C:
	case <-h.pc.closed:
	}
	return false, errServiceUnreachable
}

// serveHelperConn runs sessions handed over by the service until the pipe
// closes.
func serveHelperConn(ctx context.Context, srv *server, pc *pipeConn) error {
	ops := &helperOps{pc: pc, pending: map[string]chan ctrlMsg{}}
	pc.onOpen = func(st *pipeStream, info sessionInfo) {
		defer st.Close()
		info = info.fromWire()
		info.Name, info.Relay = cleanName(info.Name), true
		srv.runSession(ctx, st, info)
	}
	pc.onCtrl = func(b []byte) {
		var m ctrlMsg
		if json.Unmarshal(b, &m) != nil {
			return
		}
		switch m.T {
		case "ask":
			go func() {
				ans := srv.askRemote(ctx, cleanName(m.Name), cleanAddr(m.IP), m.DeviceID, m.Trust)
				r := ctrlMsg{T: "answer", Rid: m.Rid, Action: ans.action}
				if ans.action != "reject" {
					r.TrustDays, r.Admin = ans.trustDays, ans.admin
				}
				_ = pc.sendCtrl(r)
			}()
		case "reply":
			ops.deliver(m)
		case "support_code":
			srv.support.show(m.Key, srv.auth.now().Add(supportCodeTTL))
		case "notice":
			srv.notice(m.Name, m.Error)
		case "status":
			if srv.rv != nil {
				srv.rv.setStatus(m.Connected, m.Error)
			}
			srv.p2pMirror.Store(int64(max(m.Brokers, 0))<<32 | int64(max(m.Total, 0)))
		}
	}
	srv.sas = func() error { return pc.sendCtrl(ctrlMsg{T: "sas"}) }
	srv.power = func(kind string) error { return pc.sendCtrl(ctrlMsg{T: "power", Action: kind}) }
	srv.setServiceOp(ops.do)
	return pc.run()
}
