package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

var (
	pendingTTL   = 30 * time.Second
	relayPing    = 20 * time.Second
	relayWriteTO = 60 * time.Second
)

const (
	maxPendingTotal   = 1000
	maxPendingPerHost = 10
	maxRelaysTotal    = 500
	maxRelaysPerIP    = 20
)

var (
	errPendingFull = errors.New("too many pending sessions")
	errRelaysFull  = errors.New("relay capacity reached")
)

const (
	roleHost   = 0
	roleClient = 1
)

// pairing is a pending (and later active) relay session identified by sid.
type pairing struct {
	sid     string
	hostID  string
	ip      string // ipKey of the client that requested the session
	active  bool   // counted in hub.activeTotal/activeByIP; guarded by hub.mu
	expires time.Time
	conns   [2]*websocket.Conn // guarded by hub.mu until ready is closed
	ready   chan struct{}      // closed once both sides are paired
	failed  chan struct{}      // closed if pairing could not complete
	once    sync.Once
}

func (p *pairing) closeBoth(code websocket.StatusCode, reason string) {
	p.once.Do(func() {
		for _, c := range p.conns {
			if c != nil {
				go c.Close(code, reason)
			}
		}
	})
}

// newPending registers a sid awaiting both relay attachments.
// It fails when the global or per-host pending caps are reached.
func (h *hub) newPending(sid, hostID, ip string) (*pairing, error) {
	p := &pairing{
		sid: sid, hostID: hostID, ip: ipKey(ip),
		expires: time.Now().Add(pendingTTL),
		ready:   make(chan struct{}),
		failed:  make(chan struct{}),
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pending) >= maxPendingTotal {
		return nil, errPendingFull
	}
	perHost := 0
	for _, q := range h.pending {
		if q.hostID == hostID {
			perHost++
		}
	}
	if perHost >= maxPendingPerHost {
		return nil, errPendingFull
	}
	h.pending[sid] = p
	return p, nil
}

// relayCapacityLocked reports whether another paired relay may start for ipk. Caller holds h.mu.
func (h *hub) relayCapacityLocked(ipk string) bool {
	return h.activeTotal < maxRelaysTotal && h.activeByIP[ipk] < maxRelaysPerIP
}

func (h *hub) hasRelayCapacity(ip string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.relayCapacityLocked(ipKey(ip))
}

// releaseRelay frees the active-relay slot held by p (idempotent).
func (h *hub) releaseRelay(p *pairing) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !p.active {
		return
	}
	p.active = false
	h.activeTotal--
	if h.activeByIP[p.ip]--; h.activeByIP[p.ip] <= 0 {
		delete(h.activeByIP, p.ip)
	}
}

func (h *hub) dropPending(sid string) {
	h.mu.Lock()
	delete(h.pending, sid)
	h.mu.Unlock()
}

func (h *hub) sweepPending() {
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	for sid, p := range h.pending {
		if now.After(p.expires) {
			delete(h.pending, sid)
		}
	}
}

// attach registers conn for role. complete is true when this call paired both sides.
func (h *hub) attach(sid string, role int, conn *websocket.Conn) (p *pairing, complete bool, errMsg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p = h.pending[sid]
	if p == nil || time.Now().After(p.expires) {
		delete(h.pending, sid)
		return nil, false, "unknown or expired session"
	}
	if p.conns[role] != nil {
		return nil, false, "role already attached"
	}
	p.conns[role] = conn
	if p.conns[1-role] != nil {
		delete(h.pending, sid) // a sid is good for one pairing only
		if !h.relayCapacityLocked(p.ip) {
			p.conns[role] = nil
			close(p.failed)
			p.closeBoth(websocket.StatusTryAgainLater, "relay capacity reached")
			return nil, false, errRelaysFull.Error()
		}
		p.active = true
		h.activeTotal++
		h.activeByIP[p.ip]++
		return p, true, ""
	}
	return p, false, ""
}

func writeCtl(conn *websocket.Conn, v map[string]string) error {
	b, _ := json.Marshal(v)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, b)
}

// handleRelay serves GET /relay?sid=&role=host|client.
func (s *Server) handleRelay(w http.ResponseWriter, r *http.Request) {
	if ok, wait := s.relayLimit.allow(ipKey(s.clientIP(r))); !ok {
		writeRateLimited(w, wait)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns:  []string{"*"},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(8 << 20)
	sid := r.URL.Query().Get("sid")
	var role int
	switch r.URL.Query().Get("role") {
	case "host":
		role = roleHost
	case "client":
		role = roleClient
	default:
		sendErrorAndClose(conn, "invalid role")
		return
	}
	p, complete, msg := s.hub.attach(sid, role, conn)
	if msg != "" {
		sendErrorAndClose(conn, msg)
		return
	}
	ctx := r.Context()

	if complete {
		// We are the second side: announce, then release the first side's loop.
		e1 := writeCtl(p.conns[0], map[string]string{"t": "paired"})
		e2 := writeCtl(p.conns[1], map[string]string{"t": "paired"})
		if e1 != nil || e2 != nil {
			close(p.failed)
			p.closeBoth(websocket.StatusGoingAway, "pairing failed")
			s.hub.releaseRelay(p)
			return
		}
		log.Printf("relay paired: host=%s", p.hostID)
		close(p.ready)
	} else {
		timer := time.NewTimer(time.Until(p.expires))
		defer timer.Stop()
		select {
		case <-p.ready:
		case <-p.failed:
			_ = conn.CloseNow()
			return
		case <-ctx.Done():
			s.hub.dropPending(sid)
			_ = conn.CloseNow()
			return
		case <-timer.C:
			select {
			case <-p.ready: // raced with the peer: proceed
			default:
				s.hub.dropPending(sid)
				sendErrorAndClose(conn, "peer did not connect in time")
				log.Printf("relay timeout: host=%s", p.hostID)
				return
			}
		}
	}

	peer := p.conns[1-role]
	loopCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		t := time.NewTicker(relayPing)
		defer t.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-t.C:
				pc, pcancel := context.WithTimeout(loopCtx, 15*time.Second)
				err := conn.Ping(pc)
				pcancel()
				if err != nil {
					_ = conn.CloseNow()
					return
				}
			}
		}
	}()
	// This loop copies conn -> peer; the peer's handler copies the other way.
	for {
		typ, data, err := conn.Read(loopCtx)
		if err != nil {
			break
		}
		if typ != websocket.MessageBinary {
			continue // text on the relay is server control only: never forwarded
		}
		wctx, wcancel := context.WithTimeout(loopCtx, relayWriteTO)
		err = peer.Write(wctx, websocket.MessageBinary, data)
		wcancel()
		if err != nil {
			break
		}
	}
	p.closeBoth(websocket.StatusNormalClosure, "peer closed")
	s.hub.releaseRelay(p)
	_ = conn.CloseNow()
	log.Printf("relay closed: host=%s role=%d", p.hostID, role)
}
