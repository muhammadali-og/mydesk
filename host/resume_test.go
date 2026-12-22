package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"sync"
	"testing"
	"time"
)

func newTestResume() (*resumeStore, func(time.Duration)) {
	var mu sync.Mutex
	t := time.Unix(1_700_000_000, 0)
	r := newResumeStore()
	r.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return t }
	return r, func(d time.Duration) { mu.Lock(); t = t.Add(d); mu.Unlock() }
}

// iss issues a ticket for a fresh grant in the current epoch.
func iss(r *resumeStore, perm perms) (string, *resumeLink) {
	return r.issue(perm, r.newGrant("Viewer"), r.currentEpoch())
}

// red redeems with the current epoch and unpacks the result.
func red(r *resumeStore, tk string) (perms, *session, bool) {
	res, ok := r.redeem(tk, r.currentEpoch())
	return res.perm, res.old, ok
}

func TestResumeIssueValidateSingleUse(t *testing.T) {
	r, _ := newTestResume()
	tk, l := iss(r, fullPerms)
	raw, err := b64.DecodeString(tk)
	if err != nil || len(raw) != 32 {
		t.Fatalf("ticket not 32 base64 bytes: %v %d", err, len(raw))
	}
	if tk2, _ := iss(r, fullPerms); tk2 == tk {
		t.Fatal("tickets must be unique")
	}
	r.ended(l, false, fullPerms)
	p, old, ok := red(r, tk)
	if !ok || old != nil || p != fullPerms {
		t.Fatalf("redeem = %+v %v %v", p, old, ok)
	}
	if _, _, ok := red(r, tk); ok {
		t.Fatal("ticket must be single use")
	}
}

func TestResumeRejectsMalformed(t *testing.T) {
	r, _ := newTestResume()
	for _, tk := range []string{"", "!!!", "AAAA", b64.EncodeToString(make([]byte, 31)), b64.EncodeToString(make([]byte, 32))} {
		if _, _, ok := red(r, tk); ok {
			t.Fatalf("accepted %q", tk)
		}
	}
}

func TestResumeExpiryAfterAbnormalEnd(t *testing.T) {
	r, adv := newTestResume()
	tk, l := iss(r, fullPerms)
	adv(10 * time.Minute) // a running session's ticket never expires
	r.attach(l, &session{srv: &server{}, perm: fullPerms})
	r.ended(l, false, fullPerms)
	adv(resumeGrace - time.Second)
	if _, _, ok := red(r, tk); !ok {
		t.Fatal("ticket must still be valid inside the grace period")
	}
	tk, l = iss(r, fullPerms)
	r.ended(l, false, fullPerms)
	adv(resumeGrace + time.Second)
	if _, _, ok := red(r, tk); ok {
		t.Fatal("ticket must expire after the grace period")
	}
}

func TestResumeValidWhileSessionRunsAndCarriesCurrentPerms(t *testing.T) {
	r, _ := newTestResume()
	tk, l := iss(r, fullPerms)
	ss := &session{srv: &server{}, perm: fullPerms}
	r.attach(l, ss)
	ss.mu.Lock()
	ss.perm = viewPerms // the host user reduced it
	ss.mu.Unlock()
	p, old, ok := red(r, tk)
	if !ok || old != ss || p != viewPerms {
		t.Fatalf("redeem = %+v %v %v", p, old, ok)
	}
}

func TestResumePermReductionKeptAfterAbnormalEnd(t *testing.T) {
	r, _ := newTestResume()
	tk, l := iss(r, fullPerms)
	r.ended(l, false, perms{Clipboard: true})
	p, _, ok := red(r, tk)
	if !ok || p != (perms{Clipboard: true}) {
		t.Fatalf("redeem = %+v %v", p, ok)
	}
}

func TestResumeRevokedOnNormalEnd(t *testing.T) {
	r, _ := newTestResume()
	tk, l := iss(r, fullPerms)
	r.ended(l, true, fullPerms)
	if _, _, ok := red(r, tk); ok {
		t.Fatal("ticket must die on a normal end")
	}
	tk, l = iss(r, fullPerms)
	r.revokeGrant(l) // bye while still running
	if _, _, ok := red(r, tk); ok {
		t.Fatal("ticket must die on revoke")
	}
}

func TestResumeByeRevokesViaSession(t *testing.T) {
	s := &server{resume: newResumeStore(), auth: newAuthManager(&Config{})}
	tk, l := iss(s.resume, fullPerms)
	ss := &session{srv: s, info: sessionInfo{link: l}, stop: func() {}}
	s.resume.attach(l, ss)
	ss.handle(&clientMsg{T: "bye"})
	if !ss.normal.Load() {
		t.Fatal("bye must mark a normal end")
	}
	if _, _, ok := red(s.resume, tk); ok {
		t.Fatal("bye must revoke the ticket")
	}
}

func TestResumeClearAll(t *testing.T) {
	r, _ := newTestResume()
	a, _ := iss(r, fullPerms)
	b, _ := iss(r, fullPerms)
	r.clear()
	for _, tk := range []string{a, b} {
		if _, _, ok := red(r, tk); ok {
			t.Fatal("clear must drop all tickets")
		}
	}
}

func TestResumeClearedOnSecurityChange(t *testing.T) {
	cfg, _ := loadConfig(t.TempDir())
	auth := newAuthManager(cfg)
	s := newServer(auth, options{}, log.New(io.Discard, "", 0))
	tk, _ := iss(s.resume, fullPerms)
	auth.update(func(c *Config) error { c.DeviceName = "x"; return nil })
	if _, _, ok := red(s.resume, tk); !ok {
		t.Fatal("unrelated config change must keep tickets")
	}
	changes := map[string]func(c *Config) error{
		"password":    func(c *Config) error { return c.setPassword("a-new-password") },
		"interactive": func(c *Config) error { c.NoInteractive = !c.NoInteractive; return nil },
	}
	for name, fn := range changes {
		tk, _ := iss(s.resume, fullPerms)
		if err := auth.update(fn); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := red(s.resume, tk); ok {
			t.Fatalf("%s change must clear tickets", name)
		}
	}
}

func TestResumeCapEvictsOldest(t *testing.T) {
	r, adv := newTestResume()
	first, _ := iss(r, fullPerms)
	var last string
	for i := 0; i < resumeMaxTickets; i++ {
		adv(time.Second)
		last, _ = iss(r, fullPerms)
	}
	if len(r.m) != resumeMaxTickets {
		t.Fatalf("store holds %d entries", len(r.m))
	}
	if _, _, ok := red(r, first); ok {
		t.Fatal("oldest ticket must be evicted")
	}
	if _, _, ok := red(r, last); !ok {
		t.Fatal("newest ticket must survive")
	}
}

// ---------- through authAndServe ----------

// duplexPipe is one end of an in-memory record pipe; Close ends both ends.
type duplexPipe struct {
	in, out chan []byte
	done    chan struct{}
	once    *sync.Once
}

func newDuplex() (*duplexPipe, *duplexPipe) {
	a, b := make(chan []byte, 512), make(chan []byte, 512)
	done, once := make(chan struct{}), &sync.Once{}
	return &duplexPipe{a, b, done, once}, &duplexPipe{b, a, done, once}
}

func (p *duplexPipe) ReadRecord(ctx context.Context) ([]byte, error) {
	select {
	case r := <-p.in:
		return r, nil
	case <-p.done:
		return nil, errors.New("closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *duplexPipe) WriteRecord(ctx context.Context, rec []byte) error {
	select {
	case p.out <- append([]byte(nil), rec...):
		return nil
	case <-p.done:
		return errors.New("closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *duplexPipe) Close() { p.once.Do(func() { close(p.done) }) }

type resumeReply struct {
	T      string `json:"t"`
	Reason string `json:"reason"`
	Perm   perms  `json:"perm"`
	Resume string `json:"resume"`
}

// dial connects a client to s.authAndServe through an in-memory channel,
// sends msg as the auth message and returns the host's answer.
func dial(ctx context.Context, t *testing.T, s *server, msg map[string]any, helloName ...string) (resumeReply, *duplexPipe) {
	t.Helper()
	cname := "Viewer"
	if len(helloName) > 0 {
		cname = helloName[0]
	}
	hp, cp := newDuplex()
	ai := authInfo{Interactive: true, Resume: s.forwardSession == nil}
	go func() {
		ch, th, _, err := hostHandshake(ctx, hp, s.ident, "1234567890", "PC", ai)
		if err == nil {
			s.authAndServe(ctx, ch, th, cname, "p2p", ai, "1234567890")
		}
	}()
	ch, hello, _, err := clientHandshake(ctx, cp, s.ident.spki, cname)
	if err != nil {
		t.Fatal(err)
	}
	if hello.Auth.Resume != ai.Resume {
		t.Fatalf("hello.auth.resume = %v", hello.Auth.Resume)
	}
	if err := ch.SendJSON(ctx, msg); err != nil {
		t.Fatal(err)
	}
	return recvReply(ctx, t, ch), cp
}

func recvReply(ctx context.Context, t *testing.T, ch *secureChannel) resumeReply {
	t.Helper()
	for {
		inner, data, err := ch.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var r resumeReply
		if inner == innerJSON && json.Unmarshal(data, &r) == nil && (r.T == "auth_ok" || r.T == "auth_fail") {
			return r
		}
	}
}

func newResumeServer(t *testing.T) *server {
	t.Helper()
	cfg, _ := loadConfig(t.TempDir())
	s := newServer(newAuthManager(cfg), options{noPrompt: true}, log.New(io.Discard, "", 0))
	s.askHook = func(context.Context, string, string, *deviceKey) askAnswer { return askAnswer{action: "accept"} }
	return s
}

func TestResumeE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s := newResumeServer(t)

	first, cp := dial(ctx, t, s, map[string]any{"t": "auth", "mode": "interactive"})
	if first.T != "auth_ok" || first.Resume == "" || first.Perm != fullPerms {
		t.Fatalf("first auth = %+v", first)
	}
	var live *session
	for i := 0; i < 100 && live == nil; i++ {
		if l := s.listSessions(); len(l) == 1 {
			live = l[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	if live == nil {
		t.Fatal("session did not start")
	}
	live.setPerm(perms{Clipboard: true}, true) // the PC user reduces it

	cp.Close() // network drop, no bye
	second, cp2 := dial(ctx, t, s, map[string]any{"t": "auth", "mode": "resume", "ticket": first.Resume})
	defer cp2.Close()
	if second.T != "auth_ok" || second.Perm != (perms{Clipboard: true}) {
		t.Fatalf("resume = %+v", second)
	}
	if second.Resume == "" || second.Resume == first.Resume {
		t.Fatal("resume must issue a new ticket")
	}

	again, _ := dial(ctx, t, s, map[string]any{"t": "auth", "mode": "resume", "ticket": first.Resume})
	if again.T != "auth_fail" || again.Reason != "resume_failed" {
		t.Fatalf("old ticket reuse = %+v", again)
	}
}

// ---------- security regressions ----------

func waitSession(t *testing.T, s *server) *session {
	t.Helper()
	for i := 0; i < 100; i++ {
		if l := s.listSessions(); len(l) == 1 {
			return l[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("session did not start")
	return nil
}

// H1: revoking the grant (host-user Disconnect) kills every ticket of the
// lineage, including one issued to a resume that is still in flight.
func TestResumeGrantRevokeKillsLineage(t *testing.T) {
	r, _ := newTestResume()
	g := r.newGrant("Viewer")
	tk1, l1 := r.issue(fullPerms, g, r.currentEpoch())
	tk2, l2 := r.issue(fullPerms, g, r.currentEpoch()) // a resumed session's ticket
	r.revokeGrant(l1)
	if _, _, ok := red(r, tk2); ok {
		t.Fatal("a revoked grant must not be redeemable")
	}
	if _, _, ok := red(r, tk1); ok {
		t.Fatal("revoked ticket redeemed")
	}
	if r.attach(l2, &session{srv: &server{}}) {
		t.Fatal("a session of a revoked grant must not start")
	}
}

// H1 end to end: after the host user's Disconnect no ticket of the lineage
// resumes, even the one the viewer got from its latest resume.
func TestResumeHostDisconnectBlocksResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s := newResumeServer(t)
	first, cp := dial(ctx, t, s, map[string]any{"t": "auth", "mode": "interactive"})
	waitSession(t, s)
	cp.Close()
	second, cp2 := dial(ctx, t, s, map[string]any{"t": "auth", "mode": "resume", "ticket": first.Resume})
	defer cp2.Close()
	if second.T != "auth_ok" {
		t.Fatalf("resume = %+v", second)
	}
	cur := waitSession(t, s) // the old one is stopped, so only the resumed one is left
	cur.disconnectByHost()
	r, _ := dial(ctx, t, s, map[string]any{"t": "auth", "mode": "resume", "ticket": second.Resume})
	if r.T != "auth_fail" || r.Reason != "resume_failed" {
		t.Fatalf("resume after host disconnect = %+v", r)
	}
}

// H1: at most 3 successful resumes per grant per minute.
func TestResumeRateLimit(t *testing.T) {
	r, adv := newTestResume()
	g := r.newGrant("Viewer")
	for i := 0; i < resumeRateMax; i++ {
		tk, l := r.issue(fullPerms, g, r.currentEpoch())
		r.ended(l, false, fullPerms)
		if _, _, ok := red(r, tk); !ok {
			t.Fatalf("resume %d refused", i)
		}
	}
	tk, l := r.issue(fullPerms, g, r.currentEpoch())
	r.ended(l, false, fullPerms)
	if _, _, ok := red(r, tk); ok {
		t.Fatal("4th resume within a minute must fail")
	}
	adv(resumeRateWindow + time.Second)
	tk, l = r.issue(fullPerms, g, r.currentEpoch())
	r.ended(l, false, fullPerms)
	if _, _, ok := red(r, tk); !ok {
		t.Fatal("resume must work again after the window")
	}
}

// M1: a ticket redeemed before its own session attached must not let that
// session start (one ticket, one live session).
func TestResumeTicketCannotSplitIntoTwoSessions(t *testing.T) {
	r, _ := newTestResume()
	tk, l := iss(r, fullPerms)
	if _, _, ok := red(r, tk); !ok { // redeemed while the first session is not attached yet
		t.Fatal("redeem failed")
	}
	if r.attach(l, &session{srv: &server{}}) {
		t.Fatal("the first session must not start after its ticket was redeemed")
	}
	if r.attach(&resumeLink{}, &session{srv: &server{}}) {
		t.Fatal("an unknown link must not attach")
	}
	if !r.attach(nil, &session{srv: &server{}}) {
		t.Fatal("no ticket offered: session must start")
	}
}

// M2: after a resume supersedes the old session the PC user can no longer
// change its permissions, and the resumed session gets the frozen ones.
func TestResumeSupersedeFreezesPerms(t *testing.T) {
	r, _ := newTestResume()
	tk, l := iss(r, fullPerms)
	ss := &session{srv: &server{}, perm: fullPerms, ctx: context.Background(), stop: func() {}}
	r.attach(l, ss)
	ss.mu.Lock()
	ss.perm = perms{Clipboard: true} // the PC user's last change
	ss.mu.Unlock()
	p, old, ok := red(r, tk)
	if !ok || old != ss || p != (perms{Clipboard: true}) {
		t.Fatalf("redeem = %+v %v %v", p, old, ok)
	}
	if ss.setPerm(fullPerms, false) {
		t.Fatal("setPerm on a superseded session must fail")
	}
	if got := ss.permissions(); got != (perms{Clipboard: true}) {
		t.Fatalf("perms changed after supersede: %+v", got)
	}
}

// L5: an auth that began before clear() gets no ticket, and cleared
// tickets are not redeemable.
func TestResumeEpoch(t *testing.T) {
	r, _ := newTestResume()
	g := r.newGrant("Viewer")
	e := r.currentEpoch()
	tk, _ := r.issue(fullPerms, g, e)
	r.clear()
	if tk2, l := r.issue(fullPerms, g, e); tk2 != "" || l != nil {
		t.Fatal("no ticket may be issued under an old epoch")
	}
	if _, _, ok := red(r, tk); ok {
		t.Fatal("cleared ticket redeemed")
	}
	if tk3, l := r.issue(fullPerms, g, r.currentEpoch()); tk3 == "" || l == nil {
		t.Fatal("new epoch must issue")
	}
}

// L2: the resumed session keeps the name the host user approved.
func TestResumeKeepsApprovedName(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s := newResumeServer(t)
	first, cp := dial(ctx, t, s, map[string]any{"t": "auth", "mode": "interactive"})
	waitSession(t, s)
	cp.Close()
	second, cp2 := dial(ctx, t, s, map[string]any{"t": "auth", "mode": "resume", "ticket": first.Resume}, "Evil Name")
	defer cp2.Close()
	if second.T != "auth_ok" {
		t.Fatalf("resume = %+v", second)
	}
	for i := 0; i < 50; i++ {
		for _, x := range s.listSessions() {
			if x.info.Name != "Viewer" {
				t.Fatalf("resumed session named %q", x.info.Name)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(s.listSessions()) == 0 {
		t.Fatal("resumed session not running")
	}
}

// L7: failed resumes are logged at most once a minute per address.
func TestResumeFailLogRateLimit(t *testing.T) {
	r, adv := newTestResume()
	if !r.shouldLogFail("1.2.3.4") || r.shouldLogFail("1.2.3.4") {
		t.Fatal("second log within a minute must be suppressed")
	}
	if !r.shouldLogFail("5.6.7.8") {
		t.Fatal("other address must log")
	}
	adv(resumeLogGap + time.Second)
	if !r.shouldLogFail("1.2.3.4") {
		t.Fatal("must log again after a minute")
	}
}

func TestResumeNotOfferedInForwardMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s := newResumeServer(t)
	s.forwardSession = func(context.Context, rawChannel, sessionInfo) {}
	tk, _ := iss(s.resume, fullPerms)
	r, _ := dial(ctx, t, s, map[string]any{"t": "auth", "mode": "resume", "ticket": tk})
	if r.T != "auth_fail" || r.Reason != "unavailable" {
		t.Fatalf("forward-mode resume = %+v", r)
	}
}
