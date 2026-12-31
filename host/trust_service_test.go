package main

// Trusted devices in Windows service mode (B3b): the service does device
// auth and every trust write; the desktop helper shows the prompt, runs the
// sessions and may only reduce access, through the service.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ---------- dialog ----------

func TestTrustDialogAnswer(t *testing.T) {
	yes := func() bool { return true }
	no := func() bool { return false }
	asked := 0
	counting := func() bool { asked++; return true }
	cases := []struct {
		name          string
		button, radio int
		confirm       func() bool
		want          askAnswer
	}{
		{"allow, don't trust", tpAllow, tpDontTrust, nil, askAnswer{action: "accept"}},
		{"view, don't trust", tpView, tpDontTrust, nil, askAnswer{action: "view"}},
		{"allow 1 day", tpAllow, tpTrust1, nil, askAnswer{action: "accept", trustDays: 1}},
		{"view 7 days", tpView, tpTrust7, nil, askAnswer{action: "view", trustDays: 7}},
		{"allow 30 days", tpAllow, tpTrust30, nil, askAnswer{action: "accept", trustDays: 30}},
		{"always, confirmed", tpAllow, tpTrustAlways, yes, askAnswer{action: "accept", trustDays: -1}},
		{"always, not confirmed: action stays, untrusted", tpView, tpTrustAlways, no, askAnswer{action: "view"}},
		{"always without a confirmation box", tpAllow, tpTrustAlways, nil, askAnswer{action: "accept"}},
		{"reject ignores trust", tpReject, tpTrust30, yes, askAnswer{action: "reject"}},
		{"closed (IDCANCEL)", 2, tpTrust7, yes, askAnswer{action: "reject"}},
		{"nothing pressed", 0, tpTrust7, yes, askAnswer{action: "reject"}},
		{"unknown radio", tpAllow, 12345, yes, askAnswer{action: "accept"}},
	}
	for _, c := range cases {
		if got := trustDialogAnswer(c.button, c.radio, c.confirm); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
	trustDialogAnswer(tpReject, tpTrustAlways, counting)
	trustDialogAnswer(tpAllow, tpTrust7, counting)
	if asked != 0 {
		t.Fatalf("the Always confirmation was shown %d times without Always + Allow/View", asked)
	}
	if trustDialogAnswer(tpView, tpTrustAlways, counting); asked != 1 {
		t.Fatal("Always + View must ask for confirmation")
	}

	// the dialog's choices: Don't trust first, Reject among the buttons
	if trustPromptRadios[0].id != tpDontTrust || len(trustPromptRadios) != 5 || len(trustPromptButtons) != 3 {
		t.Fatalf("choices: %+v %+v", trustPromptRadios, trustPromptButtons)
	}
}

func TestTrustPromptTexts(t *testing.T) {
	ins, content := trustPromptTexts("Ali's phone", "203.0.113.5", "1300016715", 30*time.Second)
	if ins != "Ali's phone wants to connect to this PC" {
		t.Fatalf("instruction %q", ins)
	}
	for _, want := range []string{"203.0.113.5", "Device ID 1 300 016 715", "Rejecting automatically in 30 s."} {
		if !strings.Contains(content, want) {
			t.Errorf("content %q lacks %q", content, want)
		}
	}
	if _, c := trustPromptTexts("X", "p2p", "1300016715", 1500*time.Millisecond); strings.Contains(c, "p2p") || !strings.Contains(c, "in 2 s.") {
		t.Fatalf("p2p content %q", c)
	}
	if _, c := trustPromptTexts("X", "", "1300016715", -time.Second); !strings.Contains(c, "in 0 s.") {
		t.Fatalf("expired content %q", c)
	}
}

// ---------- svcLink ask ----------

func resetAskLimits(s *server) {
	s.asks.mu.Lock()
	s.asks.global, s.asks.recent = nil, map[string][]time.Time{}
	s.asks.mu.Unlock()
}

// fakeHelper answers every ask with the given action and trust_days and
// reports what it was asked.
func fakeHelper(t *testing.T, link *svcLink, action string, days int) (seen chan ctrlMsg, detach func()) {
	svcSide, helperSide := pipePair(t, nil)
	seen = make(chan ctrlMsg, 16)
	helperSide.onCtrl = func(b []byte) {
		var m ctrlMsg
		if json.Unmarshal(b, &m) == nil && m.T == "ask" {
			seen <- m
			go helperSide.sendCtrl(ctrlMsg{T: "answer", Rid: m.Rid, Action: action, TrustDays: days})
		}
	}
	link.attach(svcSide)
	return seen, func() { link.detach(svcSide) }
}

func TestSvcLinkAskTrust(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTrustServer(t, options{})
	link := newSvcLink(svc, nil)
	dev := newDevice(t)
	wantID := deriveID(dev.spki)
	cases := []struct {
		name      string
		device    bool
		trustOff  bool
		action    string
		days      int
		wantOffer bool
		want      askAnswer
	}{
		{"accept, 7 days", true, false, "accept", 7, true, askAnswer{action: "accept", trustDays: 7}},
		{"view, always", true, false, "view", -1, true, askAnswer{action: "view", trustDays: -1}},
		{"accept, don't trust", true, false, "accept", 0, true, askAnswer{action: "accept"}},
		{"invalid days dropped", true, false, "accept", 5, true, askAnswer{action: "accept"}},
		{"reject never trusts", true, false, "reject", 30, true, askAnswer{action: "reject"}},
		{"bogus action rejects", true, false, "allow", 30, true, askAnswer{action: "reject"}},
		{"trust off: not offered, days dropped", true, true, "accept", 30, false, askAnswer{action: "accept"}},
		{"no device: not offered, days dropped", false, false, "view", 7, false, askAnswer{action: "view"}},
	}
	for _, c := range cases {
		resetAskLimits(svc)
		svc.auth.update(func(cfg *Config) error { cfg.TrustOff = c.trustOff; return nil })
		seen, detach := fakeHelper(t, link, c.action, c.days)
		var d *deviceKey
		if c.device {
			d = &deviceKey{pub: b64.EncodeToString(dev.spki), spki: dev.spki} // no ID yet
		}
		if got := link.ask(ctx, "Bob", "198.51.100.7", d); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
		m := <-seen
		if wantDev := map[bool]string{true: wantID, false: ""}[c.device]; m.DeviceID != wantDev || m.Trust != c.wantOffer ||
			m.Name != "Bob" || m.IP != "198.51.100.7" {
			t.Errorf("%s: helper was asked %+v", c.name, m)
		}
		detach()
	}
	if svc.asks.reserved != 0 {
		t.Fatalf("ask slots leaked: reserved = %d", svc.asks.reserved)
	}
}

// The service applies its ask limits before it derives the device ID (a
// slow KDF), and a refused ask never reaches the helper.
func TestSvcLinkAskLimitsBeforeDeviceID(t *testing.T) {
	var n atomic.Int32
	orig := deriveDeviceID
	deriveDeviceID = func(b []byte) string { n.Add(1); return orig(b) }
	defer func() { deriveDeviceID = orig }()

	svc, _ := newTrustServer(t, options{})
	link := newSvcLink(svc, nil)
	seen, _ := fakeHelper(t, link, "accept", 0)
	dev := newDevice(t)
	ask := func() askAnswer {
		return link.ask(context.Background(), "Spam", "192.0.2.1", &deviceKey{pub: b64.EncodeToString(dev.spki), spki: dev.spki})
	}
	for i := 0; i < askLimitPerMinute; i++ {
		if a := ask(); a.action != "accept" {
			t.Fatalf("ask %d: %+v", i, a)
		}
		<-seen
	}
	n.Store(0)
	if a := ask(); a.action != "reject" {
		t.Fatalf("over the limit: %+v", a)
	}
	if got := n.Load(); got != 0 {
		t.Fatalf("device ID derived %d times for a refused ask", got)
	}
	select {
	case m := <-seen:
		t.Fatalf("refused ask reached the helper: %+v", m)
	case <-time.After(100 * time.Millisecond):
	}
	if svc.asks.reserved != 0 {
		t.Fatalf("reserved = %d", svc.asks.reserved)
	}
}

// ---------- session info over the pipe ----------

func TestSessionInfoCarriesDevice(t *testing.T) {
	infos := make(chan sessionInfo, 4)
	svcSide, _ := pipePair(t, func(st *pipeStream, info sessionInfo) { infos <- info; st.Close() })
	dev := newDevice(t)
	key := keyOf(dev)
	key.spki = dev.spki
	for _, ts := range []int64{-1, 0, 1_800_604_800} {
		in := sessionInfo{Name: "Phone", IP: "p2p", Perm: viewPerms, device: key, trustSent: ts}
		if _, err := svcSide.open(in.toWire()); err != nil {
			t.Fatal(err)
		}
		got := (<-infos).fromWire()
		if got.device == nil || got.device.pub != key.pub || got.device.id != key.id || !bytes.Equal(got.device.spki, dev.spki) {
			t.Fatalf("device over the pipe: %+v", got.device)
		}
		if got.trustSent != ts || got.Name != "Phone" || got.Perm != viewPerms {
			t.Fatalf("trustSent %d: got %+v", ts, got)
		}
	}
	// without a device nothing is sent and the helper sees "not trusted"
	if _, err := svcSide.open(sessionInfo{Name: "Web"}.toWire()); err != nil {
		t.Fatal(err)
	}
	if got := (<-infos).fromWire(); got.device != nil || got.trustSent != -1 || got.DevicePub != "" || got.TrustSent != nil {
		t.Fatalf("no device: %+v", got)
	}
	// a broken key is dropped, not trusted
	bad := sessionInfo{DeviceID: "1", DevicePub: "!!!"}
	if got := bad.fromWire(); got.device != nil {
		t.Fatalf("bad key accepted: %+v", got.device)
	}
}

// ---------- service + helper ----------

type servicePair struct {
	svc, helper *server
	helperUI    http.Handler
	cfgFile     string
	svcSide     *pipeConn
}

// newServicePair is a service and a desktop helper sharing one machine
// config, joined over net.Pipe as in Windows service mode.
func newServicePair(t *testing.T) *servicePair {
	t.Helper()
	svc, _ := newTrustServer(t, options{})
	svc.managed = true
	link := newSvcLink(svc, nil)
	svc.forwardSession = link.forward
	svc.askHook = link.ask

	cfgFile := svc.auth.cfgPath
	svc.auth.update(func(c *Config) error { c.DeviceName = "PC"; return nil }) // the file exists
	hcfg, err := loadConfig(filepath.Dir(cfgFile))
	if err != nil {
		t.Fatal(err)
	}
	hauth := newAuthManager(hcfg)
	hauth.readOnly = true
	hauth.now = svc.auth.now
	helper := newServer(hauth, options{noPrompt: true}, log.New(io.Discard, "", 0))
	helper.managed = true

	a, b := net.Pipe()
	svcSide, helperSide := newPipeConn(a, true), newPipeConn(b, false)
	link.attach(svcSide)
	go svcSide.run()
	ctx, cancel := context.WithCancel(context.Background())
	go serveHelperConn(ctx, helper, helperSide)
	t.Cleanup(func() { cancel(); svcSide.Close() })
	for i := 0; helper.getServiceOp() == nil; i++ {
		if i > 200 {
			t.Fatal("helper did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return &servicePair{svc: svc, helper: helper, helperUI: trustUI(helper), cfgFile: cfgFile, svcSide: svcSide}
}

// answerInHelper waits for the helper's prompt and answers it as the SYSTEM
// prompt would; it yields the pending request.
func answerInHelper(t *testing.T, s *server, action string, days int) <-chan pendingAsk {
	got := make(chan pendingAsk, 1)
	go func() {
		defer close(got)
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if l := s.asks.list(); len(l) > 0 {
				s.asks.resolveTrust(l[0].rid, action, days)
				got <- pendingAsk{rid: l[0].rid, deviceID: l[0].deviceID, offer: l[0].offer}
				return
			}
		}
		t.Error("no access request reached the helper")
	}()
	return got
}

func helperSessionCard(t *testing.T, p *servicePair) map[string]any {
	t.Helper()
	code, st := uiCall(t, p.helperUI, http.MethodGet, "/ui/api/state", "")
	if code != http.StatusOK {
		t.Fatalf("state: %d", code)
	}
	l, _ := st["sessions"].([]any)
	if len(l) != 1 {
		t.Fatalf("helper sessions: %v", st["sessions"])
	}
	return l[0].(map[string]any)
}

func TestServiceTrustE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p := newServicePair(t)
	svc, helper := p.svc, p.helper
	now := svc.auth.now().Unix()
	dev := newDevice(t)
	wantID := deriveID(dev.spki)

	// hello: device auth offered, remember only when an admin allowed it, no resume
	if ai := svc.helloAuth(svc.auth.config()); !ai.Device || ai.Remember || ai.Resume {
		t.Fatalf("service hello: %+v", ai)
	}
	svc.auth.update(func(c *Config) error { c.TrustRemember = true; return nil })
	if ai := svc.helloAuth(svc.auth.config()); !ai.Device || !ai.Remember || ai.Resume {
		t.Fatalf("service hello with remember: %+v", ai)
	}

	// way 1: the helper's prompt, granted by the service
	asked := answerInHelper(t, helper, "accept", 7)
	r, _, cp := dialAuth(ctx, t, svc, "Ali's phone", authMsgFor(t, "interactive", dev, nil))
	if pa := <-asked; pa.deviceID != wantID || !pa.offer {
		t.Fatalf("helper prompt: %+v", pa)
	}
	if r.T != "auth_ok" || r.Trusted == nil || r.Trusted.Until != now+7*day || r.Resume != "" {
		t.Fatalf("interactive in service mode: %+v", r)
	}
	if l := trustedList(svc); len(l) != 1 || l[0].Via != viaInteractive || l[0].ID != wantID || l[0].Name != "Ali's phone" {
		t.Fatalf("service store: %+v", l)
	}
	ss := waitSession(t, helper)
	if len(svc.listSessions()) != 0 {
		t.Fatal("the session must run in the helper")
	}
	if ss.info.device == nil || ss.info.device.id != wantID || ss.info.trustSent != now+7*day {
		t.Fatalf("helper session info: %+v", ss.info)
	}
	helper.auth.reloadNow() // its config watch, in the real helper
	if card := helperSessionCard(t, p); card["device_id"] != wantID || card["trusted_until"] != float64(now+7*day) {
		t.Fatalf("helper session card: %v", card)
	}
	cp.Close()
	waitNoSessions(t, helper)

	// device auth runs in the service; the session in the helper
	r, ch, cp := dialAuth(ctx, t, svc, "Ali's new phone", authMsgFor(t, "device", dev, nil))
	defer cp.Close()
	if r.T != "auth_ok" || r.Trusted == nil || r.Trusted.Until != now+7*day {
		t.Fatalf("device auth in service mode: %+v", r)
	}
	ss = waitSession(t, helper) // history is written after auth_ok, before the hand-over
	if h := svc.auth.config().History; len(h) == 0 || h[0].Mode != "trusted" || h[0].Name != "Ali's new phone" {
		t.Fatalf("history: %+v", h)
	}
	if ss.info.Name != "Ali's new phone" || ss.info.device == nil {
		t.Fatalf("helper session: %+v", ss.info)
	}

	// no session-card trust, no trust settings from the control window
	if c, _ := uiCall(t, p.helperUI, http.MethodPost, "/ui/api/sessions/"+ss.sid+"/trust", `{"days":7}`); c != http.StatusForbidden {
		t.Fatalf("card trust in service mode: %d", c)
	}
	if c, _ := uiCall(t, p.helperUI, http.MethodPost, "/ui/api/settings", `{"trust_enabled":false}`); c != http.StatusForbidden {
		t.Fatalf("trust settings in service mode: %d", c)
	}

	// Remove from the control window: done by the service, the viewer is told
	key := trustKey(b64.EncodeToString(dev.spki))
	if c, m := uiCall(t, p.helperUI, http.MethodPost, "/ui/api/trusted/"+key+"/remove", ""); c != http.StatusOK {
		t.Fatalf("remove via helper: %d %v", c, m)
	}
	if l := trustedList(svc); len(l) != 0 {
		t.Fatalf("service store after remove: %+v", l)
	}
	if l := trustedList(helper); len(l) != 0 {
		t.Fatalf("helper did not reload: %+v", l)
	}
	if m := nextMsg(t, ch, "trusted"); m["until"] != float64(-1) {
		t.Fatalf("viewer told %v", m)
	}
	if c, _ := uiCall(t, p.helperUI, http.MethodPost, "/ui/api/trusted/"+key+"/remove", ""); c != http.StatusNotFound {
		t.Fatalf("second remove: %d", c)
	}

	// Disconnect and remove trust from the control window untrusts through the service
	if err := svc.grantTrust(keyOf(dev), "Ali's phone", fullPerms, 0, viaInteractive, nil); err != nil {
		t.Fatal(err)
	}
	helper.auth.reloadNow()
	c, m := uiCall(t, p.helperUI, http.MethodPost, "/ui/api/sessions/"+ss.sid+"/disconnect", `{"untrust":true}`)
	if c != http.StatusOK || m["untrusted"] != true {
		t.Fatalf("disconnect: %d %v", c, m)
	}
	if l := trustedList(svc); len(l) != 0 {
		t.Fatalf("service store after disconnect: %+v", l)
	}

	// Remove all and Clear history go through the service too
	svc.grantTrust(keyOf(dev), "Ali's phone", fullPerms, 0, viaInteractive, nil)
	if c, _ := uiCall(t, p.helperUI, http.MethodPost, "/ui/api/trusted/clear", ""); c != http.StatusOK || len(trustedList(svc)) != 0 {
		t.Fatalf("clear via helper: %d %+v", c, trustedList(svc))
	}
	if c, _ := uiCall(t, p.helperUI, http.MethodPost, "/ui/api/history/clear", ""); c != http.StatusOK || len(svc.auth.config().History) != 0 {
		t.Fatalf("history clear via helper: %d %+v", c, svc.auth.config().History)
	}
}

// The helper never writes the machine config: not directly, and not as a
// fallback when the service can't be reached.
func TestServiceHelperNeverWritesConfig(t *testing.T) {
	p := newServicePair(t)
	dev := newDevice(t)
	if err := p.svc.grantTrust(keyOf(dev), "Phone", fullPerms, 0, viaInteractive, nil); err != nil {
		t.Fatal(err)
	}
	p.helper.auth.reloadNow()
	before, err := os.ReadFile(p.cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.helper.auth.update(func(c *Config) error { c.Trusted = nil; return nil }); !errors.Is(err, errReadOnlyConfig) {
		t.Fatalf("helper update: %v", err)
	}
	if err := p.helper.clearTrusted(); err != nil { // via the service: fine
		t.Fatal(err)
	}
	if len(trustedList(p.svc)) != 0 {
		t.Fatal("service did not clear")
	}
	p.svc.grantTrust(keyOf(dev), "Phone", fullPerms, 0, viaInteractive, nil)
	before, _ = os.ReadFile(p.cfgFile)

	p.svcSide.Close() // the service went away
	time.Sleep(50 * time.Millisecond)
	key := trustKey(b64.EncodeToString(dev.spki))
	for _, path := range []string{"/ui/api/trusted/" + key + "/remove", "/ui/api/trusted/clear", "/ui/api/history/clear"} {
		if c, m := uiCall(t, p.helperUI, http.MethodPost, path, ""); c != http.StatusInternalServerError {
			t.Errorf("%s without the service: %d %v", path, c, m)
		}
	}
	after, _ := os.ReadFile(p.cfgFile)
	if !bytes.Equal(before, after) {
		t.Fatal("the helper wrote the machine config")
	}
	if len(trustedList(p.helper)) != 1 {
		t.Fatal("the helper changed its own copy of the trust store")
	}
}

// Device auth through the forwardSession path with an unknown device, and
// trust switched off by an administrator.
func TestServiceDeviceAuthRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p := newServicePair(t)
	dev, stranger := newDevice(t), newDevice(t)
	p.svc.grantTrust(keyOf(dev), "Phone", fullPerms, 0, viaInteractive, nil)
	r, _, cp := dialAuth(ctx, t, p.svc, "X", authMsgFor(t, "device", stranger, nil))
	cp.Close()
	if r.T != "auth_fail" || r.Reason != "not_trusted" {
		t.Fatalf("stranger: %+v", r)
	}
	p.svc.auth.update(func(c *Config) error { c.TrustOff = true; return nil })
	r, _, cp = dialAuth(ctx, t, p.svc, "Phone", authMsgFor(t, "device", dev, nil))
	cp.Close()
	if r.T != "auth_fail" || r.Reason != "not_trusted" {
		t.Fatalf("trust off: %+v", r)
	}
	// with trust off the prompt offers no trust, and a duration is ignored
	asked := answerInHelper(t, p.helper, "view", 30)
	r, _, cp = dialAuth(ctx, t, p.svc, "Phone", authMsgFor(t, "interactive", dev, nil))
	cp.Close()
	if pa := <-asked; pa.offer {
		t.Fatal("trust offered while switched off")
	}
	if r.T != "auth_ok" || r.Trusted != nil || r.Perm != viewPerms {
		t.Fatalf("interactive with trust off: %+v", r)
	}
	if l := trustedList(p.svc); len(l) != 1 || l[0].Pub != b64.EncodeToString(dev.spki) {
		t.Fatalf("store: %+v", l)
	}
	if len(p.svc.listSessions()) != 0 {
		t.Fatal("sessions must run in the helper")
	}
}

// ---------- admin CLI ----------

func TestTrustCLI(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	a, b := newDevice(t), newDevice(t)
	idA := deriveID(a.spki)
	base := func() *Config {
		return &Config{Trusted: []trustedDevice{
			{Pub: b64.EncodeToString(a.spki), ID: idA, Name: "Phone", Perm: fullPerms, Added: now.Unix() - 99, Until: 0, Via: viaInteractive},
			{Pub: b64.EncodeToString(b.spki), ID: deriveID(b.spki), Name: "Laptop", Perm: viewPerms, Until: now.Unix() + 7*day, LastUsed: now.Unix() - 60, Via: viaPassword},
			{Pub: "old", ID: "1111111111", Name: "Expired", Until: now.Unix() - 1, Via: viaInteractive},
		}}
	}

	// list
	c := base()
	out, changed, err := applyTrustCLI(c, trustCLI{list: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Trusted devices: on", "Remember at password sign-in: off", "KEY", "LAST USED",
		trustKey(b64.EncodeToString(a.spki)), formatID(idA), "Phone", "no expiry", "never", "Laptop", "password", "interactive"} {
		if !strings.Contains(out, want) {
			t.Errorf("list lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Expired") || !changed { // expired entries are purged
		t.Errorf("expired entry: changed=%v\n%s", changed, out)
	}

	// untrust by key, by spaced device ID; not found; bad argument
	c = base()
	if _, changed, err = applyTrustCLI(c, trustCLI{untrust: trustKey(b64.EncodeToString(a.spki))}, now); err != nil || !changed || len(c.Trusted) != 1 || c.Trusted[0].Name != "Laptop" {
		t.Fatalf("untrust by key: %v %v %+v", err, changed, c.Trusted)
	}
	c = base()
	if _, _, err = applyTrustCLI(c, trustCLI{untrust: formatID(idA)}, now); err != nil || len(c.Trusted) != 1 || c.Trusted[0].Name != "Laptop" {
		t.Fatalf("untrust by ID: %v %+v", err, c.Trusted)
	}
	c = base()
	if _, _, err = applyTrustCLI(c, trustCLI{untrust: "9999999999"}, now); err == nil || len(c.Trusted) != 3 {
		t.Fatalf("untrust unknown: %v %+v", err, c.Trusted)
	}
	for _, bad := range []string{"abc", "123", "0123456789abcdeg", "12345678901"} {
		if _, _, err = applyTrustCLI(base(), trustCLI{untrust: bad}, now); err == nil {
			t.Errorf("-untrust %q accepted", bad)
		}
	}

	// untrust-all, switches
	c = base()
	if _, changed, err = applyTrustCLI(c, trustCLI{untrustAll: true}, now); err != nil || !changed || len(c.Trusted) != 0 {
		t.Fatalf("untrust-all: %v %+v", err, c.Trusted)
	}
	c = base()
	out, changed, err = applyTrustCLI(c, trustCLI{trust: "off", remember: "ON", rememberDays: "90", list: true}, now)
	if err != nil || !changed || !c.TrustOff || !c.TrustRemember || c.rememberDays() != 90 || !strings.Contains(out, "Remember at password sign-in: on, 90 days") {
		t.Fatalf("switches: %v %+v\n%s", err, c, out)
	}
	if _, _, err = applyTrustCLI(c, trustCLI{trust: "on", rememberDays: "0"}, now); err != nil || c.TrustOff || c.rememberDays() != 0 {
		t.Fatalf("trust on, no expiry: %v %+v", err, c)
	}

	// invalid values change nothing
	for _, o := range []trustCLI{{trust: "yes"}, {remember: "1"}, {rememberDays: "14"}, {rememberDays: "x"},
		{untrust: trustKey(b64.EncodeToString(a.spki)), untrustAll: true}, {trust: "off", rememberDays: "5"}} {
		c = base()
		if _, _, err := applyTrustCLI(c, o, now); err == nil || c.TrustOff || len(c.Trusted) != 3 {
			t.Errorf("%+v: err=%v cfg=%+v", o, err, c)
		}
	}

	// a plain list of a clean store changes nothing
	c = &Config{}
	if out, changed, err = applyTrustCLI(c, trustCLI{list: true}, now); err != nil || changed || !strings.Contains(out, "No trusted devices.") {
		t.Fatalf("empty list: %v %v %q", err, changed, out)
	}
	if (trustCLI{}).any() || !(trustCLI{rememberDays: "7"}).any() {
		t.Fatal("any()")
	}
}
