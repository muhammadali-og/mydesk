package main

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/user"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

//go:embed web
var webFS embed.FS

type options struct {
	viewOnly bool
	noFiles  bool
	secureCk bool // force Secure cookie (TLS mode)
	noPrompt bool // tests: never show a message box for interactive requests
}

type server struct {
	auth     *authManager
	opts     options
	hostname string
	logger   *log.Logger
	active   atomic.Int32 // open LAN WebSocket sessions
	incoming atomic.Int32 // relay connections being handled
	// service-mode helper: the service's P2P broker counts (connected<<32 | total), for the control window
	p2pMirror atomic.Int64

	ident   *identity   // device key (ID is bound to it on the server)
	p2pID   string      // serverless 10-digit ID derived from ident
	p2p     *p2pService // nil when P2P mode is off
	chat    chatHub     // messages for the control window
	asks    approvals   // interactive requests waiting for the PC user
	rv      *rendezvous // nil when no server is configured
	ui      *localUI    // nil when the control window is disabled
	lanURLs []string

	// Service mode (service_windows.go, helper_windows.go). All nil/false in
	// the normal user-mode run.
	managed        bool                                                                 // settings change only via an elevated `mydesk -machine ...`
	forwardSession func(ctx context.Context, ch rawChannel, info sessionInfo)           // service: run sessions in the desktop helper
	onConnect      atomic.Pointer[func(title, text string)]                             // desktop app / helper: tell the person at the PC (notify.go)
	askHook        func(ctx context.Context, name, ip string, dev *deviceKey) askAnswer // service: the helper asks the PC user
	sas            func() error                                                         // helper: Ctrl+Alt+Del through the service
	power          func(kind string) error                                              // helper: powerKinds through the service (nil: not offered)
	userFS         func() (fsWorker, error)                                             // helper: file access as the signed-in user

	opMu      sync.Mutex
	serviceOp func(op, key string, days int) (found bool, err error) // helper: config changes go to the service (svclink.go)

	resume  *resumeStore    // session-resume tickets (resume.go)
	devFail *failLogLimiter // failed device auths are logged once a minute per address (trust.go)

	captureAudio func(ctx context.Context, push func(pcm []byte) error) error // this PC's sound (tests replace it)

	wakeDevice func(mac string) error // tests replace it

	lockPC   func()        // locks Windows (tests replace it)
	idleTick time.Duration // how often sessions check the idle timeout

	// administrator access (admin_windows.go)
	adminPC     bool                                              // sessions here could reach administrator windows: the helper and an elevated MyDesk
	elevate     atomic.Pointer[func(leaving func()) error]        // desktop app: switches to service mode (nil: not offered)
	adminPrompt func(context.Context, string, bool) (bool, error) // tests replace it
	adminAsking atomic.Bool
	adminMu     sync.Mutex
	adminNo     map[string]adminNo // by viewer (adminKey)

	support    supportCode              // one-time support code (support.go)
	noticeHook func(title, text string) // service: the helper shows notices to the PC user
	guessLog   *failLogLimiter          // password-guessing notices, one per address and guessNoticeGap

	sessMu   sync.Mutex
	sessions map[string]*session
}

func newServer(auth *authManager, opts options, logger *log.Logger) *server {
	h, _ := os.Hostname()
	id, err := newIdentity() // replaced by the persisted identity in main
	if err != nil {
		panic(err)
	}
	s := &server{auth: auth, opts: opts, hostname: h, logger: logger, ident: id, sessions: map[string]*session{},
		resume: newResumeStore(), devFail: newFailLogLimiter(deviceLogGap), guessLog: newFailLogLimiter(guessNoticeGap)}
	s.captureAudio, s.wakeDevice, s.adminPrompt = captureAudio, wakeDevice, adminPrompt
	s.idleTick, s.lockPC = 5*time.Second, func() { onInputDesktop(lockWorkstation) }
	auth.onSecurityChange = s.resume.clear
	auth.onTrustChange = s.trustChangedHook
	return s
}

// helloAuth is what the host hello advertises. Session resume is not offered
// where sessions are forwarded to the desktop helper (Windows service mode);
// trusted devices are, with the service doing device auth and every grant
// itself (B3b "Trusted devices in service mode").
func (s *server) helloAuth(cfg Config) authInfo {
	local := s.forwardSession == nil
	ai := authInfo{Password: cfg.hasPassword(), Interactive: !cfg.NoInteractive, Resume: local, Device: true}
	if ai.Password {
		ai.Salt, ai.Iter = b64.EncodeToString(cfg.Salt), cfg.Iter
	}
	ai.Remember = ai.Device && cfg.TrustRemember && !cfg.TrustOff
	ai.TOTP = ai.Password && cfg.totp != nil
	ai.Support = s.support.offer(s.auth.now())
	return ai
}

// setServiceOp makes config changes of the control window go through the
// service (desktop helper; the service is the only writer of the machine
// config).
func (s *server) setServiceOp(op func(op, key string, days int) (bool, error)) {
	s.opMu.Lock()
	s.serviceOp = op
	s.opMu.Unlock()
}

func (s *server) getServiceOp() func(op, key string, days int) (bool, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.serviceOp
}

func (s *server) deviceName() string {
	if n := s.auth.config().DeviceName; n != "" {
		return n
	}
	return s.hostname
}

func (s *server) addSession(ss *session) {
	s.sessMu.Lock()
	s.sessions[ss.sid] = ss
	s.support.clear() // it may be on the screen this session sees
	s.sessMu.Unlock()
}

func (s *server) removeSession(ss *session) {
	s.sessMu.Lock()
	delete(s.sessions, ss.sid)
	s.sessMu.Unlock()
}

func (s *server) findSession(sid string) *session {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	return s.sessions[sid]
}

func (s *server) listSessions() []*session {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	out := make([]*session, 0, len(s.sessions))
	for _, ss := range s.sessions {
		out = append(out, ss)
	}
	return out
}

func (s *server) logf(format string, args ...any) { s.logger.Printf(format, args...) }

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	static := http.FileServerFS(sub)
	mux.Handle("GET /", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		static.ServeHTTP(w, r)
	}))
	mux.HandleFunc("GET /api/me", s.handleMe)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.HandleFunc("GET /ws", s.handleWS)
	if !s.opts.noFiles {
		mux.HandleFunc("GET /api/files", s.requireAuth(s.handleFiles))
		mux.HandleFunc("GET /api/download", s.requireAuth(s.handleDownload))
		mux.HandleFunc("POST /api/upload", s.requireAuth(s.handleUpload))
	} else {
		disabled := func(w http.ResponseWriter, r *http.Request) {
			writeErr(w, http.StatusForbidden, "file transfer is disabled on this PC")
		}
		mux.HandleFunc("/api/files", disabled)
		mux.HandleFunc("/api/download", disabled)
		mux.HandleFunc("/api/upload", disabled)
	}
	return securityHeaders(csrfGuard(mux))
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob: data:; "+
			"connect-src 'self' ws: wss:; style-src 'self' 'unsafe-inline'; script-src 'self'; "+
			"worker-src 'self'; manifest-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

// csrfGuard requires a custom header on state-changing requests. Browsers
// cannot add it cross-origin without a CORS preflight, which we never allow.
func csrfGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-MyDesk") != "1" {
			writeErr(w, http.StatusForbidden, "missing X-MyDesk header")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) requireAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.auth.requestAuthed(r) {
			writeErr(w, http.StatusUnauthorized, "login required")
			return
		}
		h(w, r)
	}
}

func (s *server) handleMe(w http.ResponseWriter, r *http.Request) {
	if !s.auth.requestAuthed(r) {
		writeErr(w, http.StatusUnauthorized, "login required")
		return
	}
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "host": s.hostname, "user": name, "os": runtime.GOOS + "/" + runtime.GOARCH,
		"version": version, "viewOnly": s.opts.viewOnly, "files": !s.opts.noFiles,
	})
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if s.auth.config().totp != nil { // this page has no code field: it must not be a way around the second step
		writeErr(w, http.StatusForbidden, "Two-step codes are on. Connect with the device ID in the MyDesk app instead.")
		return
	}
	ip := clientIP(r)
	token, wait, ok := s.auth.login(ip, body.Password)
	if !ok {
		if wait > 0 {
			secs := int(wait.Seconds()) + 1
			s.logf("login blocked for %s (%ds)", ip, secs)
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": "Too many failed attempts. Try again later.", "retry_after": secs,
			})
			return
		}
		s.logf("login FAILED from %s", ip)
		writeErr(w, http.StatusUnauthorized, "Wrong password")
		return
	}
	s.logf("login OK from %s", ip)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", HttpOnly: true,
		Secure: s.opts.secureCk || isHTTPS(r), SameSite: http.SameSiteStrictMode,
		MaxAge: int(sessionIdle / time.Second),
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.auth.logout(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
		Secure: s.opts.secureCk || isHTTPS(r), SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

const maxSessions = 3

func (s *server) handleWS(w http.ResponseWriter, r *http.Request) {
	token, ok := s.auth.sessionToken(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "login required")
		return
	}
	if s.active.Add(1) > maxSessions {
		s.active.Add(-1)
		writeErr(w, http.StatusTooManyRequests, "too many open sessions")
		return
	}
	defer s.active.Add(-1)
	// websocket.Accept rejects cross-origin requests (Origin must match Host).
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(4 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	ip := clientIP(r)
	// End the stream when the browser session is logged out, expires or the
	// password changes - auth is otherwise only checked at upgrade.
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !s.auth.valid(token) { // an active stream keeps the session alive
					s.logf("LAN session from %s closed: logged out", ip)
					cancel()
					return
				}
			}
		}
	}()
	s.runSession(ctx, wsTransport{ws: ws}, sessionInfo{Name: "Browser (LAN)", IP: ip, Perm: s.unattendedPerms()})
	ws.Close(websocket.StatusNormalClosure, "")
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": strings.TrimSpace(msg)})
}
