package main

// Trusted devices (PROTOCOL_V2 B3b): a viewer the host user trusted connects
// later with no Accept and no password, by proving that it holds the private
// half of a device key it showed earlier. The trust list lives in the config
// (config.json; ProgramData in service mode) and every change goes through
// authManager.update, which serializes, persists and announces it.

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

const (
	maxTrusted          = 20
	defaultRememberDays = 30
	trustTouchGap       = 60  // seconds: last_used is written at most this often per entry
	maxDevicePubLen     = 512 // a P-256 SPKI is 91 bytes
	deviceLogGap        = time.Minute
	deviceProofPrefix   = "MDP1 device"

	viaInteractive = "interactive"
	viaPassword    = "password"
	viaSession     = "session"
)

var (
	errBadDevice = errors.New("bad device proof")
	errTrustFull = errors.New("Remove a trusted device first")
	errTrustOff  = errors.New("Trusted devices are switched off in Settings")
	errTrustLong = errors.New("From here a device's access can only be made shorter. To give it more time, remove it and allow its next request.")
	errTrustDays = errors.New("days must be 1, 7, 30, 90 or -1 (no expiry)")
)

// trustedDevice is one entry of the host's trust store (persisted).
type trustedDevice struct {
	Pub      string `json:"pub"`  // std base64 SPKI DER of the device key
	ID       string `json:"id"`   // deriveID(SPKI), shown to the host user
	Name     string `json:"name"` // what it called itself last
	Perm     perms  `json:"perm"`
	Added    int64  `json:"added"`              // unix s
	Until    int64  `json:"until"`              // unix s; 0 = no expiry
	LastUsed int64  `json:"last_used"`          // unix s
	Via      string `json:"via"`                // interactive | password | session
	NoAdmin  bool   `json:"no_admin,omitempty"` // trusted without administrator access; the devices of 3.6 and before have it
}

func (d trustedDevice) expired(now int64) bool { return d.Until != 0 && now >= d.Until }

// deviceKey is a device key whose proof verified on this connection. The
// ID (a slow KDF) is filled in lazily by the auth that verified it, before
// the key is shared (grant, session, store); immutable from then on.
type deviceKey struct {
	pub  string // canonical std base64 SPKI DER
	spki []byte
	id   string // deriveID(SPKI); "" until ensureID or the store supplies it
}

// deriveDeviceID is deriveID; a variable so tests can count derivations.
var deriveDeviceID = deriveID

// ensureID derives the device ID if it is not known yet. Only the auth
// goroutine that verified the key may call it, before sharing the key: the
// KDF runs only once the request passed its own limits.
func (k *deviceKey) ensureID() {
	if k.id == "" {
		k.id = deriveDeviceID(k.spki)
	}
}

// verifyDeviceProof checks dsig = ECDSA-P256-SHA256(device key,
// "MDP1 device" || TH) with dpub a P-256 SPKI DER (both std base64, sig raw
// r||s). Anything malformed, another curve or key type, a non-canonical
// encoding or a wrong signature is errBadDevice.
func verifyDeviceProof(dpubB64, dsigB64 string, th []byte) (*deviceKey, error) {
	if dpubB64 == "" || dsigB64 == "" || len(dpubB64) > 2*maxDevicePubLen || len(dsigB64) > 256 {
		return nil, errBadDevice
	}
	der, err1 := b64.DecodeString(dpubB64)
	sig, err2 := b64.DecodeString(dsigB64)
	if err1 != nil || err2 != nil || len(der) == 0 || len(der) > maxDevicePubLen || len(sig) != 64 {
		return nil, errBadDevice
	}
	pk, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, errBadDevice
	}
	ek, ok := pk.(*ecdsa.PublicKey)
	if !ok || ek.Curve != elliptic.P256() {
		return nil, errBadDevice
	}
	// One key, one encoding: the store and device_id are keyed by these bytes.
	if canon, err := x509.MarshalPKIXPublicKey(ek); err != nil || !bytes.Equal(canon, der) {
		return nil, errBadDevice
	}
	msg := make([]byte, 0, len(deviceProofPrefix)+len(th))
	msg = append(append(msg, deviceProofPrefix...), th...)
	if !verifyRaw(der, msg, sig) {
		return nil, errBadDevice
	}
	return &deviceKey{pub: b64.EncodeToString(der), spki: der}, nil
}

// trustKey is the handle the control window removes an entry by: the first
// 16 hex characters of SHA-256(SPKI DER).
func trustKey(pub string) string {
	der, err := b64.DecodeString(pub)
	if err != nil {
		der = []byte(pub)
	}
	h := sha256.Sum256(der)
	return hex.EncodeToString(h[:8])
}

// trustUntil converts a control-window duration (1, 7, 30, 90 days, or -1
// for no expiry) to a stored `until` (0 = no expiry).
func trustUntil(days int, now time.Time) (int64, error) {
	switch days {
	case -1:
		return 0, nil
	case 1, 7, 30, 90:
		return now.Add(time.Duration(days) * 24 * time.Hour).Unix(), nil
	}
	return 0, errTrustDays
}

// validRememberDays: the "remember" duration setting (0 = no expiry).
func validRememberDays(d int) bool { return d == 0 || d == 7 || d == 30 || d == 90 }

func (c *Config) rememberDays() int {
	if c.TrustRememberDays == nil || !validRememberDays(*c.TrustRememberDays) {
		return defaultRememberDays // a hand-edited -1 must not mean "forever"
	}
	return *c.TrustRememberDays
}

// ---------- list operations (pure: the input slice is never modified) ----------

// liveTrusted returns list without expired entries (list itself if none).
func liveTrusted(list []trustedDevice, now int64) []trustedDevice {
	n := 0
	for _, d := range list {
		if !d.expired(now) {
			n++
		}
	}
	if n == len(list) {
		return list
	}
	out := make([]trustedDevice, 0, n)
	for _, d := range list {
		if !d.expired(now) {
			out = append(out, d)
		}
	}
	return out
}

func findTrusted(list []trustedDevice, pub string, now int64) (trustedDevice, bool) {
	for _, d := range list {
		if d.Pub == pub && !d.expired(now) {
			return d, true
		}
	}
	return trustedDevice{}, false
}

// withTrusted adds e, replacing an entry for the same key. Expired entries
// are dropped; a 21st live entry is errTrustFull.
func withTrusted(list []trustedDevice, e trustedDevice, now int64) ([]trustedDevice, error) {
	out := make([]trustedDevice, 0, len(list)+1)
	for _, d := range list {
		if d.Pub != e.Pub && !d.expired(now) {
			out = append(out, d)
		}
	}
	if len(out) >= maxTrusted {
		return nil, errTrustFull
	}
	return append(out, e), nil
}

// withoutTrusted returns the entries for which drop is false.
func withoutTrusted(list []trustedDevice, drop func(trustedDevice) bool) []trustedDevice {
	out := make([]trustedDevice, 0, len(list))
	for _, d := range list {
		if !drop(d) {
			out = append(out, d)
		}
	}
	return out
}

// dropPasswordTrust removes the entries a password sign-in created; the
// password they were minted with is gone.
func dropPasswordTrust(list []trustedDevice) []trustedDevice {
	return withoutTrusted(list, func(d trustedDevice) bool { return d.Via == viaPassword })
}

// passwordTag identifies the unattended password in force (its hash and
// salt), so a sign-in can later tell whether the password changed since.
func passwordTag(c *Config) [sha256.Size]byte {
	h := sha256.New()
	h.Write(c.PassHash)
	h.Write([]byte{0})
	h.Write(c.Salt)
	var t [sha256.Size]byte
	h.Sum(t[:0])
	return t
}

var errPasswordChanged = errors.New("The password changed since this viewer signed in")

func passwordChanged(old, cur Config) bool {
	return !bytes.Equal(old.PassHash, cur.PassHash) || !bytes.Equal(old.Salt, cur.Salt)
}

// trustChanged reports a change that viewers can see: the switch or any
// entry (last_used aside).
func trustChanged(a, b Config) bool {
	if a.TrustOff != b.TrustOff || len(a.Trusted) != len(b.Trusted) {
		return true
	}
	for i := range a.Trusted {
		x, y := a.Trusted[i], b.Trusted[i]
		x.LastUsed, y.LastUsed = 0, 0
		if x != y {
			return true
		}
	}
	return false
}

// ---------- server side ----------

// trustState is the effective trust of a device right now: its `until`
// when the feature is on and it has a live entry.
func (s *server) trustState(dev *deviceKey) (int64, bool) {
	if dev == nil {
		return 0, false
	}
	cfg := s.auth.config()
	if cfg.TrustOff {
		return 0, false
	}
	d, ok := findTrusted(cfg.Trusted, dev.pub, s.auth.now().Unix())
	return d.Until, ok
}

// lookupTrusted is the device-auth lookup. Expired entries found on the
// way are dropped from the store.
func (s *server) lookupTrusted(dev *deviceKey) (trustedDevice, bool) {
	now := s.auth.now().Unix()
	cfg := s.auth.config()
	if len(liveTrusted(cfg.Trusted, now)) != len(cfg.Trusted) {
		if err := s.auth.update(func(c *Config) error {
			c.Trusted = liveTrusted(c.Trusted, now)
			return nil
		}); err != nil {
			s.logf("trusted devices: %v", err)
		}
		cfg = s.auth.config()
	}
	if cfg.TrustOff {
		return trustedDevice{}, false
	}
	return findTrusted(cfg.Trusted, dev.pub, now)
}

// trustedPerms is what d gets when it signs in.
func (s *server) trustedPerms(cfg *Config, d trustedDevice) perms {
	p := d.Perm
	p.Admin = !d.NoAdmin && !cfg.NoUnattendedAdmin
	return s.hostLimits(p)
}

// grantTrust stores (or replaces) the trust of dev. guard, if set, runs
// under the config lock first and can veto the grant. A "session" re-trust
// of an entry that a password sign-in minted stays via:"password", so a
// password rotation still removes it.
func (s *server) grantTrust(dev *deviceKey, name string, perm perms, until int64, via string, guard func(c *Config) error) error {
	if dev == nil || dev.id == "" {
		return errBadDevice
	}
	now := s.auth.now().Unix()
	err := s.auth.update(func(c *Config) error {
		if guard != nil {
			if err := guard(c); err != nil {
				return err
			}
		}
		if c.TrustOff {
			return errTrustOff
		}
		e := trustedDevice{Pub: dev.pub, ID: dev.id, Name: name, Perm: perm, Added: now, Until: until, LastUsed: now, Via: via, NoAdmin: !perm.Admin}
		e.Perm.Admin = false // NoAdmin says it
		if old, ok := findTrusted(c.Trusted, dev.pub, now); ok && via == viaSession && old.Via == viaPassword {
			e.Via = viaPassword
		}
		list, err := withTrusted(c.Trusted, e, now)
		if err != nil {
			return err
		}
		c.Trusted = list
		return nil
	})
	if err == nil {
		s.logf("trusted device %s (%s) added (%s), until %d", name, dev.id, via, until)
	}
	return err
}

// sessionTrustVia is how "Trust this device" on a session card is stored:
// a session whose lineage began with the password (directly, through a
// device entry that a password minted, or a resume of either) mints
// password trust, which dies with the password.
func sessionTrustVia(ss *session) string {
	if ss.info.pwLineage {
		return viaPassword
	}
	return viaSession
}

// sessionTrustGuard refuses card trust for a password-lineage session when
// the password changed since that lineage signed in: a viewer still
// connected after a rotation must not mint trust that outlives it. Runs
// under the config lock (grantTrust guard).
func sessionTrustGuard(ss *session) func(c *Config) error {
	return func(c *Config) error {
		if ss.info.pwLineage && passwordTag(c) != ss.info.pwTag {
			return errPasswordChanged
		}
		return nil
	}
}

// untrustDevice removes the entry of dev (any via, expired or not).
func (s *server) untrustDevice(dev *deviceKey) (bool, error) {
	if dev == nil {
		return false, nil
	}
	return s.removeTrusted(trustKey(dev.pub))
}

// rememberDevice handles `remember` on a successful password sign-in with a
// verified device proof: honoured only while the host's remember setting is
// on, for remember_days, with full permissions.
func (s *server) rememberDevice(dev *deviceKey, name string, guard func(c *Config) error) {
	cfg := s.auth.config()
	if !cfg.TrustRemember || cfg.TrustOff {
		return
	}
	var until int64 // 0 = no expiry
	if days := cfg.rememberDays(); days > 0 {
		until = s.auth.now().Add(time.Duration(days) * 24 * time.Hour).Unix()
	}
	perm := fullPerms
	perm.Admin = true // as the password itself: the setting decides at each sign-in
	err := s.grantTrust(dev, name, perm, until, viaPassword, func(c *Config) error {
		if !c.TrustRemember {
			return errors.New("remembering devices was switched off")
		}
		return guard(c)
	})
	if err != nil {
		s.logf("device %s (%s) not remembered: %v", name, dev.id, err)
	}
}

// removeTrusted drops the entry with the given key; false if none. In the
// desktop helper the service does it (the only writer of the trust store).
func (s *server) removeTrusted(key string) (bool, error) {
	if op := s.getServiceOp(); op != nil {
		found, err := op("untrust", key, 0)
		s.auth.reloadNow() // learn the result now, not at the next config watch
		return found, err
	}
	found := false
	err := s.auth.update(func(c *Config) error {
		c.Trusted = withoutTrusted(c.Trusted, func(d trustedDevice) bool {
			if trustKey(d.Pub) == key {
				found = true
				return true
			}
			return false
		})
		return nil
	})
	if err == nil && found {
		s.logf("trusted device %s removed", key)
	}
	return found, err
}

// retimeTrusted lets a trusted device in for days from now (as trustUntil);
// false if there is none with that key. The control window runs with the
// user's rights, so for a service (shorten) it may only take time away, like
// removeTrusted; longer access needs the prompt on the secure desktop.
func (s *server) retimeTrusted(key string, days int, shorten bool) (bool, error) {
	if op := s.getServiceOp(); op != nil {
		found, err := op("trust_until", key, days)
		s.auth.reloadNow()
		return found, err
	}
	now := s.auth.now()
	until, err := trustUntil(days, now)
	if err != nil {
		return false, err
	}
	found := false
	err = s.auth.update(func(c *Config) error {
		list := liveTrusted(c.Trusted, now.Unix())
		for i, d := range list {
			if trustKey(d.Pub) != key {
				continue
			}
			if shorten && d.Until != 0 && (until == 0 || until > d.Until) {
				return errTrustLong
			}
			found = true
			list = append([]trustedDevice(nil), list...)
			list[i].Until = until
			break
		}
		c.Trusted = list
		return nil
	})
	if err == nil && found {
		s.logf("trusted device %s: now until %d", key, until)
	}
	return found, err
}

func (s *server) clearTrusted() error {
	if op := s.getServiceOp(); op != nil {
		_, err := op("untrust_all", "", 0)
		s.auth.reloadNow()
		return err
	}
	err := s.auth.update(func(c *Config) error {
		c.Trusted = nil
		return nil
	})
	if err == nil {
		s.logf("all trusted devices removed")
	}
	return err
}

// touchTrusted records a device sign-in. The file is written at most once a
// minute per entry, so last_used has minute precision.
func (s *server) touchTrusted(dev *deviceKey, name string) {
	now := s.auth.now().Unix()
	d, ok := findTrusted(s.auth.config().Trusted, dev.pub, now)
	if !ok || d.Name == name && now-d.LastUsed < trustTouchGap {
		return
	}
	if d.Name != name {
		s.logf("trusted device %s (%s) is called %s now", d.Name, d.ID, name)
	}
	err := s.auth.update(func(c *Config) error {
		out := make([]trustedDevice, len(c.Trusted))
		copy(out, c.Trusted)
		for i := range out {
			if out[i].Pub == dev.pub {
				out[i].LastUsed, out[i].Name = now, name
			}
		}
		c.Trusted = out
		return nil
	})
	if err != nil {
		s.logf("trusted devices: %v", err)
	}
}

// trustChangedHook runs after the trust list or switch changed (granted,
// removed, cleared, switched off, password rotated): sessions that came in
// as a trusted device whose trust is gone lose their resume tickets (they
// keep running), and every live device session is told its new state.
func (s *server) trustChangedHook() {
	cfg := s.auth.config()
	now := s.auth.now().Unix()
	s.resume.revokeWhere(func(g *grant) bool {
		if !g.deviceAuth || g.device == nil {
			return false
		}
		_, ok := findTrusted(cfg.Trusted, g.device.pub, now)
		return cfg.TrustOff || !ok
	})
	s.pushTrustAll()
}

// pushTrustAll tells every live session of a device whose trust changed
// (granted, re-granted, removed, feature switched) its new state.
func (s *server) pushTrustAll() {
	for _, ss := range s.listSessions() {
		if ss.info.device != nil {
			s.pushTrust(ss)
		}
	}
}

// pushTrust sends {"t":"trusted","until":N} (N = -1: not trusted) when the
// session's trust differs from what its viewer was last told. Reading the
// state and sending happen under one lock, so the last message a viewer
// gets always matches the store.
func (s *server) pushTrust(ss *session) {
	ss.trustMu.Lock()
	defer ss.trustMu.Unlock()
	v := int64(-1)
	if u, ok := s.trustState(ss.info.device); ok {
		v = u
	}
	if v == ss.trustSent {
		return
	}
	ss.trustSent = v
	ss.sendJSON(map[string]any{"t": "trusted", "until": v})
}

// failLogLimiter allows one log line per address per gap.
type failLogLimiter struct {
	mu   sync.Mutex
	gap  time.Duration
	now  func() time.Time
	last map[string]time.Time
}

func newFailLogLimiter(gap time.Duration) *failLogLimiter {
	return &failLogLimiter{gap: gap, now: time.Now, last: map[string]time.Time{}}
}

func (l *failLogLimiter) allow(addr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if t, ok := l.last[addr]; ok && now.Sub(t) < l.gap {
		return false
	}
	if len(l.last) > 1000 { // address strings are server-supplied: keep the map bounded
		l.last = map[string]time.Time{}
	}
	l.last[addr] = now
	return true
}
