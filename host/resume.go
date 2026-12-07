package main

import (
	"crypto/rand"
	"crypto/sha256"
	"sync"
	"time"
)

const (
	resumeTicketBytes = 32
	resumeGrace       = 120 * time.Second // how long a ticket outlives an abnormally ended session
	resumeMaxTickets  = 32
	resumeRateMax     = 3 // successful resumes per grant per resumeRateWindow
	resumeRateWindow  = time.Minute
	resumeLogGap      = time.Minute // at most one "resume FAILED" log line per address
)

// grant is the approval of one password/interactive auth. Every ticket and
// session resumed from it shares it, so the host user's Disconnect (which
// revokes the grant) ends the whole lineage however fast the viewer resumes.
// Fields are guarded by the owning resumeStore's mutex.
type grant struct {
	name   string     // what the host user approved; a resumed session shows this, not the new hello's name
	device *deviceKey // verified device key of the viewer (trusted devices), nil if none; immutable
	// Lineage (immutable): how the approval was obtained.
	password   bool              // via the password, directly or through a device entry a password minted
	deviceAuth bool              // a trusted-device sign-in: dies with that trust (trustChangedHook)
	pwTag      [sha256.Size]byte // with password: passwordTag when the lineage signed in
	revoked    bool
	resumes    []time.Time // recent successful resumes (rate limit)
}

// resumeLink ties one issued ticket to the session it was issued for. It
// exists before the session does (auth_ok, with the ticket, is sent first)
// and outlives it for resumeGrace after an abnormal end. All fields are
// guarded by the owning resumeStore's mutex.
type resumeLink struct {
	key      [sha256.Size]byte
	created  time.Time
	grant    *grant
	perm     perms // permissions until the session attaches, then at its end
	ss       *session
	ended    time.Time // zero while the session runs
	redeemed bool      // the ticket was used: this link may never start or keep a session
}

// resumeStore holds the resume tickets of session resume (PROTOCOL_V2 B3a).
// Only SHA-256(ticket) is kept, in memory: a leaked process dump yields
// nothing usable, and a map lookup of a digest leaks nothing about the ticket.
type resumeStore struct {
	mu      sync.Mutex
	now     func() time.Time
	m       map[[sha256.Size]byte]*resumeLink
	epoch   uint64               // bumped by clear(): auths that began earlier get no ticket
	failLog map[string]time.Time // address -> last logged failed resume
}

func newResumeStore() *resumeStore {
	return &resumeStore{now: time.Now, m: map[[sha256.Size]byte]*resumeLink{}, failLog: map[string]time.Time{}}
}

func (r *resumeStore) currentEpoch() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.epoch
}

func (r *resumeStore) newGrant(name string) *grant { return r.newGrantFor(name, nil, false, false) }

// newGrantFor is newGrant for a viewer with a verified device key, which
// every session resumed from the grant keeps, and with its lineage.
func (r *resumeStore) newGrantFor(name string, dev *deviceKey, password, deviceAuth bool) *grant {
	return &grant{name: name, device: dev, password: password, deviceAuth: deviceAuth}
}

// newLineageGrant is newGrantFor that also records the password in force
// at a password-lineage sign-in.
func (r *resumeStore) newLineageGrant(name string, dev *deviceKey, password, deviceAuth bool, pwTag [sha256.Size]byte) *grant {
	g := r.newGrantFor(name, dev, password, deviceAuth)
	g.pwTag = pwTag
	return g
}

// revokeWhere revokes every grant that has a ticket in the store and
// matches: none of its tickets can be redeemed and no session of it can
// start any more. Live sessions keep running (only attach checks the
// grant), they just can't be resumed after they drop.
func (r *resumeStore) revokeWhere(match func(g *grant) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, l := range r.m {
		if g := l.grant; g != nil && (g.revoked || match(g)) {
			g.revoked = true
			delete(r.m, k)
		}
	}
}

// issue creates a fresh ticket (std base64) for a session of grant g that
// starts with perm. epoch is the store epoch captured before the auth began;
// if clear() ran since, nothing is issued (empty ticket, nil link), so a
// ticket never outlives the change that was meant to kill it.
func (r *resumeStore) issue(perm perms, g *grant, epoch uint64) (string, *resumeLink) {
	raw := make([]byte, resumeTicketBytes)
	if _, err := rand.Read(raw); err != nil {
		panic(err) // the system CSPRNG failing is unrecoverable
	}
	l := &resumeLink{key: sha256.Sum256(raw), grant: g, perm: perm}
	r.mu.Lock()
	defer r.mu.Unlock()
	if epoch != r.epoch {
		return "", nil
	}
	l.created = r.now()
	r.pruneLocked()
	for len(r.m) >= resumeMaxTickets {
		r.evictOldestLocked()
	}
	r.m[l.key] = l
	return b64.EncodeToString(raw), l
}

// pruneLocked drops tickets whose grace period is over.
func (r *resumeStore) pruneLocked() {
	now := r.now()
	for k, l := range r.m {
		if r.expiredLocked(l, now) {
			delete(r.m, k)
		}
	}
}

func (r *resumeStore) expiredLocked(l *resumeLink, now time.Time) bool {
	return !l.ended.IsZero() && now.Sub(l.ended) > resumeGrace
}

func (r *resumeStore) evictOldestLocked() {
	var oldest *resumeLink
	for _, l := range r.m {
		if oldest == nil || l.created.Before(oldest.created) {
			oldest = l
		}
	}
	if oldest != nil {
		delete(r.m, oldest.key)
	}
}

// attach binds the session about to run to its link. It is the last check
// before a session starts and says false when the session must not run: the
// ticket was already redeemed (it would split into two live sessions), the
// link is gone (cleared, evicted) or the host user revoked the grant. A nil
// link (no ticket offered) always attaches.
func (r *resumeStore) attach(l *resumeLink, ss *session) bool {
	if l == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if l.redeemed || r.m[l.key] != l || (l.grant != nil && l.grant.revoked) {
		return false
	}
	l.ss = ss
	return true
}

// ended records the end of a session. A normal end (bye, host user
// disconnect) revokes the ticket; anything else keeps it for resumeGrace
// with the permissions the session had at that moment.
func (r *resumeStore) ended(l *resumeLink, normal bool, perm perms) {
	if l == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if normal {
		delete(r.m, l.key)
		return
	}
	l.ss, l.perm, l.ended = nil, perm, r.now()
}

// revokeGrant is what bye and the host user's Disconnect do: the whole
// lineage is dead at once, including tickets of resumes still in flight.
func (r *resumeStore) revokeGrant(l *resumeLink) {
	if l == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if l.grant != nil {
		l.grant.revoked = true
	}
	delete(r.m, l.key)
}

// clear drops every ticket (password or interactive mode changed, hosting
// stopped) and starts a new epoch.
func (r *resumeStore) clear() {
	r.mu.Lock()
	r.m = map[[sha256.Size]byte]*resumeLink{}
	r.epoch++
	r.mu.Unlock()
}

// resumeResult is the result of a successful redeem.
type resumeResult struct {
	perm  perms    // the old session's frozen permissions
	old   *session // still running: the caller must stop it before auth_ok
	grant *grant
}

// redeem consumes a ticket. Malformed, unknown, used, expired and revoked
// tickets, an exhausted rate limit and a changed epoch are all just !ok.
// The old session, if it still runs, is superseded under the lock: its
// permissions are frozen (setPerm fails from now on) and those are returned.
func (r *resumeStore) redeem(ticket string, epoch uint64) (resumeResult, bool) {
	raw, err := b64.DecodeString(ticket)
	if err != nil || len(raw) != resumeTicketBytes {
		return resumeResult{}, false
	}
	key := sha256.Sum256(raw)
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.m[key]
	if l == nil {
		return resumeResult{}, false
	}
	now := r.now()
	if r.expiredLocked(l, now) || r.epoch != epoch || l.redeemed || (l.grant != nil && l.grant.revoked) {
		delete(r.m, key)
		return resumeResult{}, false
	}
	if g := l.grant; g != nil {
		recent := g.resumes[:0]
		for _, t := range g.resumes {
			if now.Sub(t) < resumeRateWindow {
				recent = append(recent, t)
			}
		}
		if len(recent) >= resumeRateMax {
			g.resumes = recent
			return resumeResult{}, false
		}
		g.resumes = append(recent, now)
	}
	delete(r.m, key) // single use
	l.redeemed = true
	res := resumeResult{perm: l.perm, old: l.ss, grant: l.grant}
	if l.ss != nil {
		res.perm = l.ss.freeze()
	}
	return res, true
}

// shouldLogFail rate-limits the "resume FAILED" log line per address.
func (r *resumeStore) shouldLogFail(ip string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if t, ok := r.failLog[ip]; ok && now.Sub(t) < resumeLogGap {
		return false
	}
	if len(r.failLog) > 1000 { // address strings are server-supplied: keep the map bounded
		r.failLog = map[string]time.Time{}
	}
	r.failLog[ip] = now
	return true
}
