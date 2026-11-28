package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const version = "2.0.0"

// Config is the server runtime configuration.
type Config struct {
	DataDir    string
	Key        string
	WebDir     string
	TrustProxy bool
}

// Server wires the registry, hub, limiters and HTTP handlers together.
type Server struct {
	cfg        Config
	reg        *Registry
	hub        *hub
	connLimit  *limiter
	presLimit  *limiter
	regLimit   *limiter
	relayLimit *limiter
	web        fs.FS
	stopSweep  context.CancelFunc
	wg         sync.WaitGroup
}

func newServer(cfg Config, embedded fs.FS) (*Server, error) {
	reg, err := openRegistry(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:        cfg,
		reg:        reg,
		hub:        newHub(),
		connLimit:  newLimiter(30, time.Minute),
		presLimit:  newLimiter(60, time.Minute),
		regLimit:   newLimiter(20, time.Minute),
		relayLimit: newLimiter(60, time.Minute),
	}
	if cfg.WebDir != "" {
		s.web = os.DirFS(cfg.WebDir)
	} else {
		s.web = embedded
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.stopSweep = cancel
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.hub.sweepPending()
			}
		}
	}()
	return s, nil
}

// Close stops background work and drops all live sockets.
func (s *Server) Close() {
	s.stopSweep()
	s.hub.closeAll()
	s.wg.Wait()
	if err := s.reg.Flush(); err != nil {
		log.Printf("registry flush: %v", err)
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/info", s.api(s.handleInfo))
	mux.HandleFunc("/api/connect", s.api(s.handleConnect))
	mux.HandleFunc("/api/presence", s.api(s.handlePresence))
	mux.HandleFunc("/host", s.handleHost)
	mux.HandleFunc("/relay", s.handleRelay)
	mux.HandleFunc("/", s.handleStatic)
	return mux
}

// clientIP returns the caller's IP. Forwarding headers are only consulted when
// the TCP peer is loopback (local tunnel/proxy) or -trust-proxy is set.
// Cf-Connecting-Ip is overwritten by Cloudflare's edge, so it is reliable in
// that case. Otherwise the rightmost X-Forwarded-For entry (appended by the
// nearest trusted proxy) is used; leftmost entries are client-controlled.
// Unparseable values fall back to the TCP peer.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	trusted := s.cfg.TrustProxy
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		trusted = true
	}
	if !trusted {
		return host
	}
	if v := strings.TrimSpace(r.Header.Get("Cf-Connecting-Ip")); v != "" {
		if ip := net.ParseIP(v); ip != nil {
			return ip.String()
		}
		return host
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		parts := strings.Split(v, ",")
		if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
			return ip.String()
		}
	}
	return host
}

// api adds CORS and no-cache headers and answers OPTIONS preflights.
func (s *Server) api(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Access-Control-Allow-Origin", "*")
		hd.Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
		hd.Set("Access-Control-Allow-Headers", "Content-Type")
		hd.Set("Cache-Control", "no-store")
		hd.Set("X-Content-Type-Options", "nosniff")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeRateLimited(w http.ResponseWriter, wait int) {
	w.Header().Set("Retry-After", itoa(wait))
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many requests", "retry_after": wait})
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return false
	}
	body := http.MaxBytesReader(w, r.Body, 16<<10)
	b, err := io.ReadAll(body)
	if err != nil || json.Unmarshal(b, v) != nil {
		writeErr(w, http.StatusBadRequest, "Invalid JSON body")
		return false
	}
	return true
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"name": "mydesk-server", "version": version, "needKey": s.cfg.Key != "",
	})
}

func newSID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if ok, wait := s.connLimit.allow(ipKey(ip)); !ok {
		writeRateLimited(w, wait)
		return
	}
	var req struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if !validID(req.ID) {
		writeErr(w, http.StatusBadRequest, "Invalid ID")
		return
	}
	name := sanitizeName(req.Name)
	if name == "" {
		name = "Unknown"
	}
	hc := s.hub.host(req.ID)
	dev, known := s.reg.Get(req.ID)
	if hc == nil || !known {
		log.Printf("connect from %s to %s: offline or unknown", ip, req.ID)
		writeErr(w, http.StatusNotFound, "Device is offline or unknown")
		return
	}
	sid, err := newSID()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Internal error")
		return
	}
	if !s.hub.hasRelayCapacity(ip) {
		writeErr(w, http.StatusServiceUnavailable, "Too many active relays")
		return
	}
	if _, err := s.hub.newPending(sid, req.ID, ip); err != nil {
		writeErr(w, http.StatusTooManyRequests, "Too many pending sessions")
		return
	}
	err = hc.sendJSON(map[string]any{
		"t": "incoming", "sid": sid,
		"from": map[string]string{"ip": ip, "name": name},
	})
	if err != nil {
		s.hub.dropPending(sid)
		writeErr(w, http.StatusNotFound, "Device is offline or unknown")
		return
	}
	log.Printf("connect request: ip=%s name=%q -> id=%s", ip, name, req.ID)
	writeJSON(w, http.StatusOK, map[string]string{"sid": sid, "pub": dev.Pub, "name": dev.Name})
}

func (s *Server) handlePresence(w http.ResponseWriter, r *http.Request) {
	if ok, wait := s.presLimit.allow(ipKey(s.clientIP(r))); !ok {
		writeRateLimited(w, wait)
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if len(req.IDs) > 200 {
		writeErr(w, http.StatusBadRequest, "Too many IDs (max 200)")
		return
	}
	out := make(map[string]bool, len(req.IDs))
	for _, id := range req.IDs {
		out[id] = validID(id) && s.hub.isOnline(id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"online": out})
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Set("Cache-Control", "no-cache")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("X-Frame-Options", "DENY")
	hd.Set("Referrer-Policy", "no-referrer")
	hd.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob: data:; media-src 'self' blob:; "+
		"connect-src 'self' ws: wss: https: http:; style-src 'self' 'unsafe-inline'; script-src 'self'; "+
		"worker-src 'self'; manifest-src 'self'; frame-ancestors 'none'")
	if s.web == nil {
		http.NotFound(w, r)
		return
	}
	http.FileServerFS(s.web).ServeHTTP(w, r)
}
