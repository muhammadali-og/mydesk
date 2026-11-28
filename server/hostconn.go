package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Keepalive timings (variables so tests could shorten them).
var (
	hostPingEvery   = 25 * time.Second
	hostIdleTimeout = 70 * time.Second
	handshakeWait   = 15 * time.Second
)

type hostConn struct {
	id   string
	conn *websocket.Conn
}

func (h *hostConn) sendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return h.conn.Write(ctx, websocket.MessageText, b)
}

// hub tracks online hosts and pending relay pairings.
type hub struct {
	mu      sync.Mutex
	online  map[string]*hostConn
	pending map[string]*pairing

	activeTotal int            // paired relays currently running
	activeByIP  map[string]int // keyed by ipKey of the requesting client
}

func newHub() *hub {
	return &hub{
		online:     map[string]*hostConn{},
		pending:    map[string]*pairing{},
		activeByIP: map[string]int{},
	}
}

// setOnline makes hc the connection for its ID and returns the previous one.
func (h *hub) setOnline(hc *hostConn) *hostConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	old := h.online[hc.id]
	h.online[hc.id] = hc
	return old
}

func (h *hub) setOffline(hc *hostConn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.online[hc.id] == hc {
		delete(h.online, hc.id)
		return true
	}
	return false
}

func (h *hub) host(id string) *hostConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.online[id]
}

func (h *hub) isOnline(id string) bool { return h.host(id) != nil }

func (h *hub) closeAll() {
	h.mu.Lock()
	var conns []*websocket.Conn
	for _, hc := range h.online {
		conns = append(conns, hc.conn)
	}
	for _, p := range h.pending {
		for _, c := range p.conns {
			if c != nil {
				conns = append(conns, c)
			}
		}
	}
	h.mu.Unlock()
	for _, c := range conns {
		_ = c.CloseNow()
	}
}

func sendErrorAndClose(conn *websocket.Conn, msg string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b, _ := json.Marshal(map[string]string{"t": "error", "msg": msg})
	_ = conn.Write(ctx, websocket.MessageText, b)
	_ = conn.Close(websocket.StatusPolicyViolation, "error")
}

func keyEqual(a, b string) bool {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

type msgIn struct {
	T    string `json:"t"`
	Pub  string `json:"pub"`
	Name string `json:"name"`
	Key  string `json:"key"`
	Ver  string `json:"ver"`
	Sig  string `json:"sig"`
}

type strErr string

func (e strErr) Error() string { return string(e) }

const errBadMsg = strErr("malformed message")

func readJSON(ctx context.Context, conn *websocket.Conn, timeout time.Duration) (msgIn, error) {
	var m msgIn
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil {
		return m, err
	}
	if typ != websocket.MessageText {
		return m, errBadMsg
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, errBadMsg
	}
	return m, nil
}

// handleHost serves GET /host: registration, presence and incoming requests.
func (s *Server) handleHost(w http.ResponseWriter, r *http.Request) {
	s.wg.Add(1)
	defer s.wg.Done()
	ip := s.clientIP(r)
	if ok, wait := s.regLimit.allow(ipKey(ip)); !ok {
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
	conn.SetReadLimit(64 << 10)
	ctx := r.Context()

	reg, err := readJSON(ctx, conn, handshakeWait)
	if err != nil || reg.T != "register" {
		sendErrorAndClose(conn, "expected register")
		return
	}
	if s.cfg.Key != "" && !keyEqual(reg.Key, s.cfg.Key) {
		log.Printf("host register rejected from %s: invalid server key", ip)
		sendErrorAndClose(conn, "invalid server key")
		return
	}
	pub, canon, err := parseHostKey(reg.Pub)
	if err != nil {
		sendErrorAndClose(conn, err.Error())
		return
	}
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		sendErrorAndClose(conn, "internal error")
		return
	}
	hc := &hostConn{conn: conn}
	if err := hc.sendJSON(map[string]string{"t": "challenge", "nonce": base64.StdEncoding.EncodeToString(nonce)}); err != nil {
		_ = conn.CloseNow()
		return
	}
	prove, err := readJSON(ctx, conn, handshakeWait)
	if err != nil || prove.T != "prove" {
		sendErrorAndClose(conn, "expected prove")
		return
	}
	sig, err := base64.StdEncoding.DecodeString(prove.Sig)
	if err != nil || !verifyRegistration(pub, nonce, sig) {
		log.Printf("host register rejected from %s: bad signature", ip)
		sendErrorAndClose(conn, "invalid signature")
		return
	}
	dev, err := s.reg.Register(canon, sanitizeName(reg.Name))
	if errors.Is(err, errServerFull) {
		log.Printf("host register rejected from %s: server full", ip)
		sendErrorAndClose(conn, "server full")
		return
	}
	if err != nil {
		log.Printf("registry error: %v", err)
		sendErrorAndClose(conn, "internal error")
		return
	}
	hc.id = dev.ID
	if old := s.hub.setOnline(hc); old != nil {
		go old.conn.Close(websocket.StatusPolicyViolation, "replaced by newer connection")
	}
	if err := hc.sendJSON(map[string]string{"t": "registered", "id": dev.ID}); err != nil {
		s.hub.setOffline(hc)
		_ = conn.CloseNow()
		return
	}
	log.Printf("host online: id=%s name=%q ip=%s", dev.ID, dev.Name, ip)

	loopCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		t := time.NewTicker(hostPingEvery)
		defer t.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-t.C:
				if hc.sendJSON(map[string]string{"t": "ping"}) != nil {
					_ = conn.CloseNow()
					return
				}
			}
		}
	}()
	for {
		_, err := readJSON(loopCtx, conn, hostIdleTimeout)
		if err == errBadMsg {
			continue // anything received (pong included) proves liveness
		}
		if err != nil {
			break
		}
	}
	_ = conn.CloseNow()
	if s.hub.setOffline(hc) {
		s.reg.Touch(hc.id)
		log.Printf("host offline: id=%s", hc.id)
	}
}
