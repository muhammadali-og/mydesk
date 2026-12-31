package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "mydesk_session"
	sessionIdle   = 12 * time.Hour
	maxFails      = 5
	failWindow    = 15 * time.Minute
	baseLockout   = 5 * time.Minute
	maxLockout    = time.Hour
	maxFailIPs    = 10000
	failPenalty   = time.Second // after a wrong password, while holding loginMu
)

type failRecord struct {
	count       int
	first       time.Time
	lockedUntil time.Time
	lockouts    int
}

// authManager owns the password check, sessions and brute-force limits.
//
// Logins are serialized (loginMu) and every failure costs failPenalty, so
// the whole server checks at most ~1 wrong password per second no matter how
// many IPs or parallel requests an attacker uses. On top of that each IP
// is locked out after maxFails failures. There's deliberately no global
// lockout, since that would let an attacker lock the owner out.
type authManager struct {
	loginMu   sync.Mutex
	mu        sync.Mutex
	cfg       *Config
	cfgPath   string // immutable copy of cfg.path
	cfgFile   os.FileInfo
	sessions  map[string]time.Time // token -> expiry
	fails     map[string]*failRecord
	now       func() time.Time
	failDelay time.Duration

	totpLast   int64           // last two-step time step used; each code works once (loginMu)
	backupUsed map[string]bool // backup codes used since the start (loginMu)

	// onSecurityChange runs when the password or the interactive setting
	// changed, so that resume tickets issued under the old rules die with them.
	onSecurityChange func()

	// onTrustChange runs, outside the config locks, after the trusted-device
	// list or switch changed, so live sessions learn their new trust.
	onTrustChange func()

	// readOnly: this process never writes the config (the Windows desktop
	// helper; the service is the only writer of the machine config).
	readOnly bool
}

// errReadOnlyConfig refuses a config write in the desktop helper.
var errReadOnlyConfig = errors.New("settings are changed by the MyDesk service on this PC")

func newAuthManager(cfg *Config) *authManager {
	a := &authManager{
		cfg:       cfg,
		cfgPath:   cfg.path,
		sessions:  map[string]time.Time{},
		fails:     map[string]*failRecord{},
		now:       time.Now,
		failDelay: failPenalty,
	}
	a.cfgFile = a.configFile()
	return a
}

// configFile says which file the settings are in now; nil: there is none.
func (a *authManager) configFile() os.FileInfo {
	if a.cfgPath == "" {
		return nil
	}
	st, err := os.Stat(a.cfgPath)
	if err != nil {
		return nil
	}
	os.SameFile(st, st) // Windows reads a file's identity only when it is asked for: ask before the next save
	return st
}

// fileLock takes the cross-process config lock (configlock_windows.go) for
// a load -> modify -> save. The desktop helper never writes, so it needs none.
func (a *authManager) fileLock() (unlock func(), err error) {
	if a.cfgPath == "" || a.readOnly {
		return func() {}, nil
	}
	return lockConfigDir(filepath.Dir(a.cfgPath))
}

// reloadIfChanged picks up a password changed by `mydesk -set-password`
// while the server is running, and ends all existing sessions if it did.
// Call with loginMu and the file lock held. A failed read is retried on the
// next call (the time stamp is only taken after a good load).
func (a *authManager) reloadIfChanged() error {
	st := a.configFile()
	// each save makes a new file; two within a tick of the clock have the same time
	if st == nil || a.cfgFile != nil && os.SameFile(st, a.cfgFile) && st.ModTime().Equal(a.cfgFile.ModTime()) {
		return nil
	}
	c, err := loadConfig(filepath.Dir(a.cfgPath))
	if err != nil {
		return err
	}
	a.cfgFile = st
	cur := a.config()
	if !c.hasPassword() { // a file without a password never removes the current one
		c.PassHash, c.Salt, c.Iter = cur.PassHash, cur.Salt, cur.Iter
	}
	if passwordChanged(cur, *c) {
		// `mydesk -set-password` already drops these; a hand-edited file may not.
		if kept := dropPasswordTrust(c.Trusted); len(kept) != len(c.Trusted) {
			c.Trusted = kept
			if !a.readOnly { // the desktop helper: the service drops them in the file
				if err := c.save(); err == nil {
					a.cfgFile = a.configFile()
				}
			}
		}
	}
	// Other settings (server, name, ID) are picked up too: in service mode
	// they are changed by `mydesk -machine ...` or by the other process.
	a.mu.Lock()
	a.cfg = c
	a.mu.Unlock()
	a.notifySecurityChange(cur, *c)
	if passwordChanged(cur, *c) || totpChanged(cur, *c) {
		a.revokeAll()
	}
	if a.onTrustChange != nil && trustChanged(cur, *c) {
		go a.onTrustChange() // callers hold loginMu; telling viewers may take a while
	}
	return nil
}

// refresh reloads the config now if another process changed it (the
// service, before it decides a trusted-device sign-in).
func (a *authManager) refresh() {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	unlock, err := a.fileLock()
	if err != nil {
		return
	}
	defer unlock()
	_ = a.reloadIfChanged()
}

// notifySecurityChange fires onSecurityChange if the password was set,
// changed or cleared, or interactive mode or two-step codes were switched.
func (a *authManager) notifySecurityChange(old, cur Config) {
	changed := !bytes.Equal(old.PassHash, cur.PassHash) || !bytes.Equal(old.Salt, cur.Salt) ||
		old.NoInteractive != cur.NoInteractive || totpChanged(old, cur)
	if changed && a.onSecurityChange != nil {
		a.onSecurityChange()
	}
}

// config returns a snapshot of the current configuration. Slices inside are
// never mutated in place, so a shallow copy is safe.
func (a *authManager) config() Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return *a.cfg
}

// update applies fn to a copy of the config, saves it and makes it current.
// Changing the password ends all LAN browser sessions and removes the
// devices that were remembered with it.
func (a *authManager) update(fn func(c *Config) error) error {
	old, cur, err := a.apply(fn)
	if err != nil {
		return err
	}
	if a.onTrustChange != nil && trustChanged(old, cur) {
		a.onTrustChange()
	}
	return nil
}

func (a *authManager) apply(fn func(c *Config) error) (old, cur Config, err error) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	if a.readOnly {
		old = a.config()
		return old, old, errReadOnlyConfig
	}
	// The file lock keeps other processes (`mydesk -machine ...`) out from
	// this reload until the time stamp of our own save is taken.
	unlock, err := a.fileLock()
	if err != nil {
		old = a.config()
		return old, old, err
	}
	defer unlock()
	// Pick up a change another process made (`mydesk -set-password`) before
	// saving over it; the 3 s watch could otherwise lose a password change
	// to a background write (history, last_used, an expiry purge).
	if err := a.reloadRetry(); err != nil {
		old = a.config()
		return old, old, err // never save over a file we could not read
	}
	old = a.config()
	c := old
	if err := fn(&c); err != nil {
		return old, old, err
	}
	if passwordChanged(old, c) {
		c.Trusted = dropPasswordTrust(c.Trusted)
	}
	if c.path != "" {
		if err := c.save(); err != nil {
			return old, old, err
		}
	}
	a.mu.Lock()
	a.cfg = &c
	a.mu.Unlock()
	a.cfgFile = a.configFile()
	a.notifySecurityChange(old, c)
	if !bytes.Equal(old.PassHash, c.PassHash) || totpChanged(old, c) {
		a.revokeAll()
	}
	return old, c, nil
}

// reloadNow re-reads the config file even if its time stamp looks unchanged
// (the desktop helper, right after the service changed it).
func (a *authManager) reloadNow() {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	unlock, err := a.fileLock()
	if err != nil {
		return // the 3 s watch tries again
	}
	defer unlock()
	a.cfgFile = nil
	_ = a.reloadRetry() // on failure the 3 s watch tries again
}

// reloadRetry is reloadIfChanged, tried a few times: a reader (antivirus)
// can briefly keep the file from being read.
func (a *authManager) reloadRetry() error {
	var err error
	for i := 0; i < 5; i++ {
		if err = a.reloadIfChanged(); err == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return err
}

// watchConfig applies password changes made while the server runs
// (`mydesk -set-password` in another window) within a few seconds.
func (a *authManager) watchConfig(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.refresh()
		}
	}
}

// ipKey groups IPv6 clients by /64 so rotating addresses can't dodge limits.
func ipKey(ip string) string {
	p := net.ParseIP(ip)
	if p == nil || p.To4() != nil {
		return ip
	}
	return p.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// attempt runs one password check under the brute-force limits shared by
// LAN logins and relay password proofs. check sees the current config.
func (a *authManager) attempt(ip string, check func(c *Config) bool) (retryAfter time.Duration, ok bool) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	key := ipKey(ip)
	now := a.now()

	a.mu.Lock()
	wait := a.lockedFor(key, now)
	a.mu.Unlock()
	if wait > 0 {
		return wait, false
	}

	a.reloadIfChanged()
	cfg := a.config()
	if !check(&cfg) {
		a.mu.Lock()
		a.recordFail(key, now)
		wait = a.lockedFor(key, now)
		a.mu.Unlock()
		time.Sleep(a.failDelay)
		return wait, false
	}
	a.mu.Lock()
	delete(a.fails, key)
	a.mu.Unlock()
	return 0, true
}

// login checks the LAN password and creates a browser session.
func (a *authManager) login(ip, password string) (token string, retryAfter time.Duration, ok bool) {
	wait, ok := a.attempt(ip, func(c *Config) bool { return c.checkPassword(password) })
	if !ok {
		return "", wait, false
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", 0, false
	}
	token = hex.EncodeToString(b)
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessions[token] = now.Add(sessionIdle)
	a.gc(now)
	return token, 0, true
}

func (a *authManager) lockedFor(key string, now time.Time) time.Duration {
	if r := a.fails[key]; r != nil && now.Before(r.lockedUntil) {
		return r.lockedUntil.Sub(now)
	}
	return 0
}

func (a *authManager) recordFail(key string, now time.Time) {
	if len(a.fails) >= maxFailIPs {
		a.gc(now)
	}
	r := a.fails[key]
	if r == nil || now.Sub(r.first) > failWindow {
		lockouts := 0
		if r != nil {
			lockouts = r.lockouts
		}
		r = &failRecord{first: now, lockouts: lockouts}
		a.fails[key] = r
	}
	r.count++
	if r.count >= maxFails {
		r.lockouts++
		d := baseLockout << (r.lockouts - 1)
		if d > maxLockout || d <= 0 {
			d = maxLockout
		}
		r.lockedUntil = now.Add(d)
		r.count = 0
		r.first = now
	}
}

// valid reports whether token is a live session and slides its expiry.
func (a *authManager) valid(token string) bool {
	if token == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	exp, ok := a.sessions[token]
	if !ok || now.After(exp) {
		delete(a.sessions, token)
		return false
	}
	a.sessions[token] = now.Add(sessionIdle)
	return true
}

func (a *authManager) logout(token string) {
	a.mu.Lock()
	delete(a.sessions, token)
	a.mu.Unlock()
}

// revokeAll ends every session (used when the password changes).
func (a *authManager) revokeAll() {
	a.mu.Lock()
	a.sessions = map[string]time.Time{}
	a.mu.Unlock()
}

func (a *authManager) gc(now time.Time) {
	for t, exp := range a.sessions {
		if now.After(exp) {
			delete(a.sessions, t)
		}
	}
	for k, r := range a.fails {
		if now.After(r.lockedUntil) && now.Sub(r.first) > failWindow &&
			(r.lockouts == 0 || now.Sub(r.lockedUntil) > 24*time.Hour) {
			delete(a.fails, k)
		}
	}
}

// sessionToken returns the request's session token if it is valid.
func (a *authManager) sessionToken(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || !a.valid(c.Value) {
		return "", false
	}
	return c.Value, true
}

func (a *authManager) requestAuthed(r *http.Request) bool {
	_, ok := a.sessionToken(r)
	return ok
}

// clientIP returns the caller's IP. Forwarding headers are trusted only when
// the TCP peer is loopback (i.e. a local tunnel such as cloudflared).
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if v := r.Header.Get("Cf-Connecting-Ip"); v != "" {
			return strings.TrimSpace(v)
		}
		if v := r.Header.Get("X-Forwarded-For"); v != "" {
			return strings.TrimSpace(strings.Split(v, ",")[0])
		}
	}
	return host
}

func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback() && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}
