package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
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
	maxIncoming       = 8           // concurrent relay handshakes/sessions being set up
	minPromptTime     = time.Second // a native box is not shown with less time left
)

// pendingAsk is an interactive "request access" waiting for the PC user.
type pendingAsk struct {
	rid      string
	name     string
	ip       string
	deviceID string // verified device key of the request ("" if none)
	offer    bool   // the PC user may also trust that device (native prompt shows durations)
	expires  time.Time
	answer   chan askAnswer
}

// askAnswer is the PC user's decision on a request.
type askAnswer struct {
	action    string // "accept" | "view" | "reject"
	trustDays int    // 0 = don't trust; 1, 7, 30, 90; -1 = no expiry
	admin     bool   // accept: with administrator access (only MyDesk's own prompt can say so)
}

type approvals struct {
	mu       sync.Mutex
	pending  map[string]*pendingAsk
	reserved int                    // admitted requests not in pending yet (device ID being derived)
	recent   map[string][]time.Time // ip -> ask times (spam limit)
	global   []time.Time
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
func (a *approvals) resolve(rid, action string) bool { return a.resolveTrust(rid, action, 0) }

// resolveTrust answers a pending ask and, with trustDays != 0, asks to
// trust its device (ignored for reject and for a request without one).
func (a *approvals) resolveTrust(rid, action string, trustDays int) bool {
	return a.answer(rid, askAnswer{action: action, trustDays: trustDays})
}

func (a *approvals) answer(rid string, ans askAnswer) bool {
	a.mu.Lock()
	p := a.pending[rid]
	a.mu.Unlock()
	if p == nil {
		return false
	}
	select {
	case p.answer <- ans:
	default:
	}
	return true
}

// get returns a pending ask, or nil.
func (a *approvals) get(rid string) *pendingAsk {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pending[rid]
}

// cleanName makes a name safe to show (prompts, control window, history):
// no control or format characters (bidi overrides, zero-width), no line or
// paragraph separators, at most 64 characters.
func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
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
	return s.askUserDevice(ctx, name, ip, nil).action
}

// askUserDevice is askUser for a request that may carry a verified device
// key, so the PC user can also choose to trust that device. The device ID
// (a slow KDF) is derived only once the request passed the ask limits.
func (s *server) askUserDevice(ctx context.Context, name, ip string, dev *deviceKey) askAnswer {
	reject := askAnswer{action: "reject"}
	a := &s.asks
	if !a.admit(ip) {
		return reject
	}
	deviceID := ""
	if dev != nil {
		dev.ensureID()
		deviceID = dev.id
	}
	return s.askAdmitted(ctx, name, ip, deviceID, deviceID != "" && !s.auth.config().TrustOff)
}

// promptAddr is the address to show in a prompt: only a real IP address
// ("p2p" is a transport marker; the text comes from the server).
func promptAddr(ip string) string {
	if net.ParseIP(ip) == nil {
		return ""
	}
	return ip
}

// cleanAddr keeps an address from the service for the control window: an
// IP address, "p2p", or "unknown".
func cleanAddr(ip string) string {
	if ip == "p2p" || net.ParseIP(ip) != nil {
		return ip
	}
	return "unknown"
}

// askRemote is the desktop helper's side of a service ask (svclink.go): the
// service already applied its own limits and derived the device ID; the
// helper's limits apply too, as for any prompt it shows.
func (s *server) askRemote(ctx context.Context, name, ip, deviceID string, offer bool) askAnswer {
	if !s.asks.admit(ip) {
		return askAnswer{action: "reject"}
	}
	return s.askAdmitted(ctx, name, ip, deviceID, offer && deviceID != "")
}

// askAdmitted turns a slot reserved by admit into a pending request and
// waits for the PC user.
func (s *server) askAdmitted(ctx context.Context, name, ip, deviceID string, offer bool) askAnswer {
	a := &s.asks
	a.mu.Lock()
	a.reserved--
	now := time.Now()
	p := &pendingAsk{rid: newSID(), name: name, ip: ip, deviceID: deviceID, offer: offer,
		expires: now.Add(approvalTimeout), answer: make(chan askAnswer, 1)}
	a.pending[p.rid] = p
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.pending, p.rid)
		a.mu.Unlock()
	}()
	return s.waitAnswer(ctx, p, name, ip)
}

// admit applies the spam limits to a new request and, if it may go ahead,
// charges them and reserves a pending slot (released by the caller).
func (a *approvals) admit(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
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
	if len(a.pending)+a.reserved >= maxPendingAsks || len(recent) >= askLimitPerMinute || len(global) >= askGlobalPerMin {
		return false
	}
	if len(a.recent) > 1000 { // server-supplied keys: keep the map bounded
		a.recent = map[string][]time.Time{}
	}
	a.recent[ip] = append(recent, now)
	a.global = append(a.global, now)
	a.reserved++
	return true
}

// release gives back a slot reserved by admit that never became a pending
// request (the service side of a forwarded ask, svclink.go).
func (a *approvals) release() {
	a.mu.Lock()
	a.reserved--
	a.mu.Unlock()
}

// waitAnswer shows the pending request p and waits for the PC user.
func (s *server) waitAnswer(ctx context.Context, p *pendingAsk, name, ip string) askAnswer {
	reject := askAnswer{action: "reject"}
	s.logf("access request from %s (%s)", name, ip)
	// Service mode: an approved session can reach the sign-in screen and UAC
	// prompts, so only the prompt owned by the SYSTEM helper may grant it
	// (UIPI stops the user's own programs from clicking it). The control
	// window runs as the user and may only reject.
	if !s.opts.noPrompt && (s.managed || s.ui == nil || !s.ui.ensureVisible(4*time.Second)) {
		go s.nativePrompt(p, name, ip)
	}
	t := time.NewTimer(time.Until(p.expires))
	defer t.Stop()
	select {
	case ans := <-p.answer:
		return ans
	case <-t.C:
		return reject
	case <-ctx.Done():
		return reject
	}
}

// nativePrompt shows the request in MyDesk's own prompt on its own locked
// thread (the thread that owned the window ends with it). It is on a private
// desktop (securedesk_windows.go), out of reach of remote input and of the
// user's other programs, where it can offer to trust the device or to give
// administrator access. If that can't be shown (sign-in/lock screen, errors)
// it is a plain prompt that offers neither.
func (s *server) nativePrompt(p *pendingAsk, name, ip string) {
	runtime.LockOSThread() // never unlocked
	a := &s.asks
	if time.Until(p.expires) < minPromptTime {
		return // too late to show a box; the request times out as rejected
	}
	if p.offer || s.adminPC {
		var ans askAnswer
		var perr error
		err := onPromptDesktop(time.Until(p.expires), func() {
			ans, perr = incomingPrompt(incomingDialog(name, ip, p.deviceID, p.offer, s.adminPC), p.expires)
		})
		if err == nil {
			err = perr
		}
		if err == nil {
			a.answer(p.rid, ans)
			return
		}
		s.logf("private prompt unavailable (%v); asking without more choices", err)
	}
	if time.Until(p.expires) < minPromptTime {
		return
	}
	plainPrompt(func() {
		ans, err := incomingPrompt(incomingDialog(name, ip, "", false, false), p.expires)
		if err != nil {
			s.logf("the prompt could not be shown: %v", err)
			ans.action = "reject"
		}
		a.answer(p.rid, ans)
	})
}

type authMsg struct {
	T      string `json:"t"`
	Mode   string `json:"mode"`
	Proof  string `json:"proof"`
	Ticket string `json:"ticket"` // resume mode
	From   string `json:"from"`   // optional: the client's own MyDesk ID (unverified, see parseFromID)
	// trusted devices (B3b): required for mode "device", optional on password
	// and interactive; remember asks a password sign-in to trust the device
	Dpub     string `json:"dpub"`
	Dsig     string `json:"dsig"`
	Remember bool   `json:"remember"`
	Code     string `json:"code"` // password mode with two-step codes on (B3c)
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
	ai := s.helloAuth(cfg)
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

	// Device proof (B3b), checked before anything else. Not a lockout
	// strike either way: device keys can't be guessed.
	var dev *deviceKey // verified device key of this viewer, if any
	if ai.Device && (am.Mode == "device" || ((am.Mode == "password" || am.Mode == "interactive") && (am.Dpub != "" || am.Dsig != ""))) {
		d, err := verifyDeviceProof(am.Dpub, am.Dsig, th)
		if err != nil {
			if s.devFail.allow(ip) {
				s.logf("device proof FAILED from %s (%s)", name, ip)
			}
			fail("bad_device", 0)
			return
		}
		dev = d
	}
	// Trust granted during this auth must not outlive a security change
	// (password set/changed, interactive switched) that happened meanwhile.
	sameEpoch := func(*Config) error {
		if s.resume.currentEpoch() != epoch {
			return errors.New("security settings changed during sign-in")
		}
		return nil
	}

	var granted perms
	var gr *grant        // the approval this session (and any resume of it) lives under
	var resumed *session // old session a resume replaces, if it still runs
	histMode := am.Mode
	pwLineage, deviceAuth := false, false // how this approval was obtained (see grant)
	var pwTag [32]byte                    // with pwLineage: the password in force at that sign-in
	switch am.Mode {
	case "password":
		proof, derr := b64.DecodeString(am.Proof)
		if !ai.Password || derr != nil {
			fail("unavailable", 0)
			return
		}
		if am.Code == "" && s.auth.config().totp != nil {
			fail("code_required", 0) // a viewer from before two-step codes, or they were just switched on
			return
		}
		backup := "" // the backup code this sign-in used up
		wait, ok := s.auth.attempt(ip, func(c *Config) bool {
			if !checkPasswordProof(c.PassHash, th, proof) {
				return false
			}
			if c.totp != nil {
				var ok bool
				if backup, ok = s.auth.checkSecondStep(c.totp, am.Code); !ok {
					return false // same answer as a wrong password: it must not tell a guesser which one was right
				}
			}
			pwTag = passwordTag(c) // the password this proof matched, read under the same lock
			return true
		})
		if ok && backup != "" {
			if err := s.auth.dropBackup(backup); err != nil {
				s.logf("backup code: %v", err)
				fail("unavailable", 0) // a code that can't be crossed off must not work
				return
			}
			s.logf("%s (%s) used a two-step backup code", name, ip)
		}
		if !ok {
			reason := "wrong_password"
			if wait > 0 {
				reason = "locked"
				s.guessNotice(ip)
			}
			s.logf("password FAILED from %s (%s)", name, ip)
			fail(reason, wait)
			return
		}
		granted, pwLineage = s.unattendedPerms(), true
		if dev != nil {
			dev.ensureID() // only now: the password was right
			if am.Remember {
				s.rememberDevice(dev, name, sameEpoch)
			}
		}
	case "support":
		proof, derr := b64.DecodeString(am.Proof)
		if ai.Support == nil || derr != nil {
			fail("unavailable", 0)
			return
		}
		wait, ok := s.auth.attempt(ip, func(*Config) bool { return s.support.redeem(th, proof, s.auth.now()) })
		if !ok {
			reason := "wrong_code"
			if wait > 0 {
				reason = "locked"
				s.guessNotice(ip)
			}
			s.logf("support code FAILED from %s (%s)", name, ip)
			fail(reason, wait)
			return
		}
		granted = fullPerms // the PC user made the code for this; it says nothing about administrator access
		if dev != nil {
			dev.ensureID()
		}
	case "interactive":
		if !ai.Interactive {
			fail("unavailable", 0)
			return
		}
		var ans askAnswer
		if s.askHook != nil {
			ans = s.askHook(ctx, name, ip, dev) // service: validated there (svclink.go)
		} else {
			ans = s.askUserDevice(ctx, name, ip, dev)
		}
		switch ans.action {
		case "accept":
			granted = fullPerms
			granted.Admin = ans.admin && s.adminPC
		case "view":
			granted = viewPerms
		default:
			s.logf("request from %s (%s) rejected", name, ip)
			fail("rejected", 0)
			return
		}
		if dev != nil {
			dev.ensureID() // no-op unless the ask went through askHook
		}
		if dev != nil && ans.trustDays != 0 {
			until, err := trustUntil(ans.trustDays, s.auth.now())
			if err == nil {
				err = s.grantTrust(dev, name, granted, until, viaInteractive, sameEpoch)
			}
			if err != nil {
				s.logf("trust for %s (%s) not granted: %v", name, dev.id, err)
			}
		}
	case "device":
		if !ai.Device || dev == nil {
			fail("unavailable", 0)
			return
		}
		s.auth.refresh() // a revoke by `mydesk -machine -untrust` must count now, not in 3 s
		cur := s.auth.config()
		tag := passwordTag(&cur) // before the lookup: a rotation after it then shows as a change
		td, ok := s.lookupTrusted(dev)
		if !ok { // unknown, expired, revoked, or the feature is off
			if s.devFail.allow(ip) {
				s.logf("trusted-device sign-in REFUSED from %s (%s), key %s", name, ip, trustKey(dev.pub))
			}
			fail("not_trusted", 0)
			return
		}
		if dev.id = td.ID; dev.id == "" { // the stored ID: no KDF for a device sign-in
			dev.ensureID()
		}
		granted = s.trustedPerms(&cur, td)
		if name == cleanName("") {
			name = td.Name
		}
		pwLineage, deviceAuth = td.Via == viaPassword, true
		if pwLineage {
			pwTag = tag
		}
		histMode = "trusted"
		s.touchTrusted(dev, name) // its key says who it is: it may have been given a new name since
		s.logf("trusted device %s (%s) signed in from %s", name, dev.id, ip)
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
			name = gr.name  // the name the host user approved, not the one in this hello
			dev = gr.device // the device identity verified when the grant was made
			pwLineage, deviceAuth, pwTag = gr.password, gr.deviceAuth, gr.pwTag
			// A trusted-device lineage lives only as long as that trust
			// (trustChangedHook revokes it too; this closes any race).
			if _, ok := s.trustState(dev); deviceAuth && !ok {
				s.logf("resume from %s (%s) refused: the device is no longer trusted", name, ip)
				fail("resume_failed", 0)
				return
			}
		}
		s.logf("resume from %s (%s)", name, ip)
	default:
		fail("unavailable", 0)
		return
	}

	granted = s.hostLimits(granted) // so that the viewer isn't told of rights it doesn't get

	if gr == nil && ai.Resume {
		gr = s.resume.newLineageGrant(name, dev, pwLineage, deviceAuth, pwTag)
	}
	if a, ok := ch.pipe.(interface{ authed() }); ok {
		a.authed() // authenticated: large records (uploads) allowed from now on
	}
	s.support.clear() // service mode keeps the code here, the session in the helper (addSession)
	sctx, c := context.WithTimeout(ctx, 10*time.Second)
	okMsg := map[string]any{"t": "auth_ok", "perm": granted, "id": deviceID, "host": s.deviceName()}
	trustSent := int64(-1) // what the viewer was told about its trust (-1 = not trusted)
	if until, ok := s.trustState(dev); ok {
		okMsg["trusted"] = map[string]int64{"until": until}
		trustSent = until
	}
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
	s.recordHistory(am.From, name, histMode, !granted.Input)
	info := sessionInfo{Name: name, IP: ip, Relay: ip != "p2p", Perm: granted, Mode: histMode, Video: ch.video != nil, High: ch.video != nil && ch.video.high, Audio: ch.audio != nil, link: link, // P2P sessions run over a direct WebRTC link
		device: dev, trustSent: trustSent, pwLineage: pwLineage, pwTag: pwTag}
	if s.forwardSession != nil {
		s.forwardSession(ctx, ch, info)
		return
	}
	s.runSession(ctx, mdpTransport{ch: ch}, info)
}
