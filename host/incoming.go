package main

import (
	"context"
	"encoding/json"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coder/websocket"
)

const (
	approvalTimeout   = 30 * time.Second
	maxPendingAsks    = 3
	askLimitPerMinute = 3
	askGlobalPerMin   = 8
	maxIncoming       = 8 // concurrent relay handshakes/sessions being set up
)

// pendingAsk is an interactive "request access" waiting for the PC user.
type pendingAsk struct {
	rid     string
	name    string
	ip      string
	expires time.Time
	answer  chan string // "accept" | "view" | "reject"
}

type approvals struct {
	mu      sync.Mutex
	pending map[string]*pendingAsk
	recent  map[string][]time.Time // ip -> ask times (spam limit)
	global  []time.Time
}

func (a *approvals) list() []*pendingAsk {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]*pendingAsk, 0, len(a.pending))
	for _, p := range a.pending {
		out = append(out, p)
	}
	return out
}

// resolve answers a pending ask; returns false if it no longer exists.
func (a *approvals) resolve(rid, action string) bool {
	a.mu.Lock()
	p := a.pending[rid]
	a.mu.Unlock()
	if p == nil {
		return false
	}
	select {
	case p.answer <- action:
	default:
	}
	return true
}

func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 64 {
		s = string(r[:64])
	}
	if s == "" {
		s = "Unknown device"
	}
	return s
}

// askUser shows the request in the control window (or a message box when the
// window can't be shown) and waits for the decision.
func (s *server) askUser(ctx context.Context, name, ip string) string {
	a := &s.asks
	a.mu.Lock()
	if a.pending == nil {
		a.pending, a.recent = map[string]*pendingAsk{}, map[string][]time.Time{}
	}
	now := time.Now()
	var recent []time.Time
	for _, t := range a.recent[ip] {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	var global []time.Time
	for _, t := range a.global {
		if now.Sub(t) < time.Minute {
			global = append(global, t)
		}
	}
	a.global = global
	if len(a.pending) >= maxPendingAsks || len(recent) >= askLimitPerMinute || len(global) >= askGlobalPerMin {
		a.mu.Unlock()
		return "reject"
	}
	if len(a.recent) > 1000 { // server-supplied keys: keep the map bounded
		a.recent = map[string][]time.Time{}
	}
	a.recent[ip] = append(recent, now)
	a.global = append(a.global, now)
	p := &pendingAsk{rid: newSID(), name: name, ip: ip, expires: now.Add(approvalTimeout), answer: make(chan string, 1)}
	a.pending[p.rid] = p
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.pending, p.rid)
		a.mu.Unlock()
	}()

	s.logf("access request from %s (%s)", name, ip)
	// Service mode: an approved session can reach the sign-in screen and UAC
	// prompts, so only the prompt owned by the SYSTEM helper may grant it
	// (UIPI stops the user's own programs from clicking it). The control
	// window runs as the user and may only reject.
	if !s.opts.noPrompt && (s.managed || s.ui == nil || !s.ui.ensureVisible(4*time.Second)) {
		go func() {
			runtime.LockOSThread() // never unlocked: the thread that owned the box ends with it
			who := name
			if ip != "" && ip != "p2p" { // "p2p" is a transport marker, not an address
				who += " (" + ip + ")"
			}
			text := who + " wants to connect to this PC.\n\n" +
				"Yes  = allow full control\nNo   = allow view only\nCancel = reject"
			switch messageBoxAsk("MyDesk - incoming connection", text, approvalTimeout) {
			case askYes:
				a.resolve(p.rid, "accept")
			case askNo:
				a.resolve(p.rid, "view")
			default:
				a.resolve(p.rid, "reject")
			}
		}()
	}
	t := time.NewTimer(time.Until(p.expires))
	defer t.Stop()
	select {
	case ans := <-p.answer:
		return ans
	case <-t.C:
		return "reject"
	case <-ctx.Done():
		return "reject"
	}
}

type authMsg struct {
	T      string `json:"t"`
	Mode   string `json:"mode"`
	Proof  string `json:"proof"`
	Ticket string `json:"ticket"` // resume mode
	From   string `json:"from"`   // optional: the client's own MyDesk ID (unverified, see parseFromID)
}

// handleIncoming serves one connection request relayed by the server.
func (s *server) handleIncoming(ctx context.Context, base, sid, ip, name string) {
	if s.incoming.Add(1) > maxIncoming {
		s.incoming.Add(-1)
		return // too many requests at once; the client will time out
	}
	defer s.incoming.Add(-1)
	name, ip = cleanName(name), strings.TrimSpace(ip)
	if ip == "" {
		ip = "unknown"
	}
	relay := base + "/relay?sid=" + url.QueryEscape(sid) + "&role=host"
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	ws, _, err := websocket.Dial(dctx, relay, nil)
	cancel()
	if err != nil {
		s.logf("relay: %v", err)
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(mdpMaxRecord)

	pctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	err = waitPaired(pctx, ws)
	cancel()
	if err != nil {
		return
	}

	cfg := s.auth.config()
	ai := authInfo{Password: cfg.hasPassword(), Interactive: !cfg.NoInteractive, Resume: s.forwardSession == nil}
	if ai.Password {
		ai.Salt, ai.Iter = b64.EncodeToString(cfg.Salt), cfg.Iter
	}
	hctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	ch, th, hc, err := hostHandshake(hctx, wsPipe{ws}, s.ident, cfg.DeviceID, s.deviceName(), ai)
	cancel()
	if err != nil {
		s.logf("handshake with %s failed: %v", ip, err)
		return
	}
	if hc.Name != "" {
		name = cleanName(hc.Name)
	}
	s.authAndServe(ctx, ch, th, name, ip, ai, cfg.DeviceID)
}

// authAndServe runs the MDP authentication (password proof or interactive
// approval) and then the session. Shared by relay and P2P connections.
func (s *server) authAndServe(ctx context.Context, ch *secureChannel, th []byte, name, ip string, ai authInfo, deviceID string) {
	epoch := s.resume.currentEpoch()                        // tickets cleared after this point must not be re-issued to this auth
	actx, cancel := context.WithTimeout(ctx, 3*time.Minute) // user may be typing
	inner, data, err := ch.Recv(actx)
	cancel()
	var am authMsg
	if err != nil || inner != innerJSON || json.Unmarshal(data, &am) != nil || am.T != "auth" {
		return
	}
	fail := func(reason string, retry time.Duration) {
		sctx, c := context.WithTimeout(ctx, 5*time.Second)
		defer c()
		ch.SendJSON(sctx, map[string]any{"t": "auth_fail", "reason": reason, "retry_after": int(retry.Seconds() + 0.999)})
		time.Sleep(200 * time.Millisecond) // let the message leave before closing
		ch.pipe.Close()
	}

	var granted perms
	var gr *grant        // the approval this session (and any resume of it) lives under
	var resumed *session // old session a resume replaces, if it still runs
	switch am.Mode {
	case "password":
		proof, derr := b64.DecodeString(am.Proof)
		if !ai.Password || derr != nil {
			fail("unavailable", 0)
			return
		}
		wait, ok := s.auth.attempt(ip, func(c *Config) bool { return checkPasswordProof(c.PassHash, th, proof) })
		if !ok {
			reason := "wrong_password"
			if wait > 0 {
				reason = "locked"
			}
			s.logf("password FAILED from %s (%s)", name, ip)
			fail(reason, wait)
			return
		}
		granted = fullPerms
	case "interactive":
		if !ai.Interactive {
			fail("unavailable", 0)
			return
		}
		ask := s.askUser
		if s.askHook != nil {
			ask = s.askHook
		}
		switch ask(ctx, name, ip) {
		case "accept":
			granted = fullPerms
		case "view":
			granted = viewPerms
		default:
			s.logf("request from %s (%s) rejected", name, ip)
			fail("rejected", 0)
			return
		}
	case "resume":
		if !ai.Resume {
			fail("unavailable", 0)
			return
		}
		res, ok := s.resume.redeem(am.Ticket, epoch)
		if !ok {
			// Not a lockout strike: 256-bit tickets can't be guessed.
			if s.resume.shouldLogFail(ip) {
				s.logf("resume FAILED from %s (%s)", name, ip)
			}
			fail("resume_failed", 0)
			return
		}
		granted, resumed, gr = res.perm, res.old, res.grant
		if resumed != nil {
			resumed.stop() // before auth_ok: if sending it fails the old session is gone anyway; no bye, so its end stays "abnormal"
		}
		if gr != nil {
			name = gr.name // the name the host user approved, not the one in this hello
		}
		s.logf("resume from %s (%s)", name, ip)
	default:
		fail("unavailable", 0)
		return
	}

	if gr == nil && ai.Resume {
		gr = s.resume.newGrant(name)
	}
	if a, ok := ch.pipe.(interface{ authed() }); ok {
		a.authed() // authenticated: large records (uploads) allowed from now on
	}
	sctx, c := context.WithTimeout(ctx, 10*time.Second)
	okMsg := map[string]any{"t": "auth_ok", "perm": granted, "id": deviceID, "host": s.deviceName()}
	var link *resumeLink
	if ai.Resume {
		var ticket string
		ticket, link = s.resume.issue(granted, gr, epoch)
		if link != nil {
			okMsg["resume"] = ticket
		}
	}
	err = ch.SendJSON(sctx, okMsg)
	c()
	if err != nil {
		s.resume.revokeGrant(link)
		return
	}
	s.recordHistory(am.From, name, am.Mode, !granted.Input)
	info := sessionInfo{Name: name, IP: ip, Relay: ip != "p2p", Perm: granted, link: link} // P2P sessions run over a direct WebRTC link
	if s.forwardSession != nil {
		s.forwardSession(ctx, ch, info)
		return
	}
	s.runSession(ctx, mdpTransport{ch: ch}, info)
}
