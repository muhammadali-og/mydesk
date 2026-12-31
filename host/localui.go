package main

// Local control window (like AnyDesk's main window): served on loopback only,
// protected by a random token and a Host-header check (DNS rebinding).

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The full web client (copied from ../clientweb by scripts/build.ps1), so
// this PC can connect to other devices with no website at all.
//
//go:embed all:webapp
var webappFS embed.FS

const appCSP = "default-src 'self'; connect-src 'self' wss: ws:; img-src 'self' blob: data:; media-src 'self' blob:; " +
	"style-src 'self' 'unsafe-inline'; worker-src 'self'; manifest-src 'self'; frame-ancestors 'none'; base-uri 'none'"

type localUI struct {
	srv      *server
	ln       net.Listener
	addr     string // 127.0.0.1:port
	token    string
	totpMu   sync.Mutex
	totpNew  []byte       // secret of a two-step setup in progress
	lastPoll atomic.Int64 // unix nanos of the last /state poll
	lastOpen atomic.Int64

	// desktop app: shows the window (and a notification) for a new request
	onIncoming atomic.Pointer[func(name, ip string)]
	// desktop app: quits once the service took over this PC (service mode on)
	onServiceOn atomic.Pointer[func()]
	svcSwitch   serviceSwitch
	upd         *updateChecker // nil in tests
	updating    atomic.Bool    // the installer is being downloaded

	svcMu      sync.Mutex
	svcAt      time.Time
	svcRunning bool

	// service mode: start programs as the signed-in user. nil = this process.
	launch func(name string, args ...string) error

	fronts    atomic.Int32 // service mode: front processes linked right now (front.go)
	frontQuit atomic.Bool  // the user closed the front on purpose
	stopService func() error // turnServiceOff (tests replace it)
}

func (u *localUI) start(name string, args ...string) error {
	if u.launch != nil {
		return u.launch(name, args...)
	}
	return exec.Command(name, args...).Start()
}

// localUIPort is fixed so the built-in web app keeps the same origin, and
// with it its address book and pinned device keys, across restarts.
const localUIPort = "47823"

func startLocalUI(s *server) (*localUI, error) {
	var ln net.Listener
	var err error
	if profileName == "" { // profiles always use a random port
		ln, err = net.Listen("tcp", "127.0.0.1:"+localUIPort)
		// The service helper waits a little: when service mode is turned on,
		// the desktop app frees the port just after the service starts, and
		// the same port keeps the web app's origin (address book, keys).
		for i := 0; ln == nil && s.managed && i < 20; i++ {
			time.Sleep(500 * time.Millisecond)
			ln, err = net.Listen("tcp", "127.0.0.1:"+localUIPort)
		}
	}
	if ln == nil { // taken (second instance?) or a profile: random port
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return nil, err
	}
	b := make([]byte, 24)
	rand.Read(b)
	u := &localUI{srv: s, ln: ln, addr: ln.Addr().String(), token: hex.EncodeToString(b)}
	u.stopService = turnServiceOff
	u.upd = newUpdateChecker()
	go u.updateLoop()
	hs := &http.Server{Handler: u.routes(), ReadHeaderTimeout: 10 * time.Second}
	go hs.Serve(ln)
	return u, nil
}

func (u *localUI) url() string { return "http://" + u.addr + "/ui/?t=" + u.token }

func (u *localUI) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ui/{$}", u.handleEntry) // a browser window's way in; the old control page is gone
	mux.Handle("GET /app/", appHandler())
	if u.srv.managed {
		mux.HandleFunc("GET /ui/api/front", u.api(u.handleFront))
		mux.HandleFunc("POST /ui/api/front/quit", u.api(u.handleFrontQuit))
	}
	if !u.srv.managed { // never with SYSTEM's rights (localclip.go)
		(&localClip{}).routes(mux, u.api)
	}
	mux.HandleFunc("GET /ui/api/state", u.api(u.handleState))
	mux.HandleFunc("GET /ui/api/chat", u.api(u.handleChatGet))
	mux.HandleFunc("POST /ui/api/chat", u.api(u.handleChatPost))
	mux.HandleFunc("POST /ui/api/password", u.api(u.handlePassword))
	mux.HandleFunc("POST /ui/api/settings", u.api(u.handleSettings))
	mux.HandleFunc("POST /ui/api/totp", u.api(u.handleTOTP))
	mux.HandleFunc("POST /ui/api/support", u.api(u.handleSupport))
	mux.HandleFunc("POST /ui/api/autostart", u.api(u.handleAutostart))
	mux.HandleFunc("POST /ui/api/keycapture", u.api(u.handleKeyCapture))
	mux.HandleFunc("POST /ui/api/service", u.api(u.handleServiceMode))
	mux.HandleFunc("POST /ui/api/wake", u.api(u.handleWake))
	mux.HandleFunc("POST /ui/api/update/open", u.api(u.handleUpdateOpen))
	mux.HandleFunc("POST /ui/api/update/install", u.api(u.handleUpdateInstall))
	mux.HandleFunc("POST /ui/api/update/check", u.api(u.handleUpdateCheck))
	mux.HandleFunc("POST /ui/api/update/auto", u.api(u.handleUpdateAuto))
	mux.HandleFunc("POST /ui/api/history/clear", u.api(u.handleHistoryClear))
	mux.HandleFunc("POST /ui/api/pending/{rid}", u.api(u.handlePending))
	mux.HandleFunc("POST /ui/api/sessions/{sid}/perm", u.api(u.handleSessionPerm))
	mux.HandleFunc("POST /ui/api/sessions/{sid}/disconnect", u.api(u.handleSessionDisconnect))
	mux.HandleFunc("POST /ui/api/sessions/{sid}/trust", u.api(u.handleSessionTrust))
	mux.HandleFunc("POST /ui/api/trusted/clear", u.api(u.handleTrustedClear))
	mux.HandleFunc("POST /ui/api/trusted/{key}/remove", u.api(u.handleTrustedRemove))
	mux.HandleFunc("POST /ui/api/trusted/{key}/until", u.api(u.handleTrustedUntil))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != u.addr { // blocks DNS-rebinding attacks from web pages
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")
		mux.ServeHTTP(w, r)
	})
}

// cookieName carries the port: browsers share cookies between the ports of
// one host, and two MyDesk windows (service, -profile) use different tokens.
func (u *localUI) cookieName() string {
	_, port, _ := net.SplitHostPort(u.addr)
	return "mydesk_ui_" + port
}

// handleEntry is the address a browser window opens (url()): it trades the
// token in the URL for a cookie and shows the full app under /app/. The
// desktop app's own window gets the token in a header instead (wailsHandler).
func (u *localUI) handleEntry(w http.ResponseWriter, r *http.Request) {
	tok := r.URL.Query().Get("t")
	if subtle.ConstantTimeCompare([]byte(tok), []byte(u.token)) != 1 {
		http.Error(w, "This MyDesk window has expired. Open MyDesk again from the Start menu.", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: u.cookieName(), Value: u.token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer") // the URL holds the token
	http.Redirect(w, r, "/app/", http.StatusSeeOther)
}

// uiToken is the caller's token: the header (desktop app) or, from the app's
// own pages only, the cookie. Browsers send Sec-Fetch-Site; a request that a
// page on another port of 127.0.0.1 makes (same site, so SameSite lets the
// cookie through) says "same-site", not "same-origin", and is refused.
func (u *localUI) uiToken(r *http.Request) string {
	if tok := r.Header.Get("X-MyDesk-UI"); tok != "" {
		return tok
	}
	if r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		return ""
	}
	if c, err := r.Cookie(u.cookieName()); err == nil {
		return c.Value
	}
	return ""
}

func (u *localUI) api(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := u.uiToken(r)
		if subtle.ConstantTimeCompare([]byte(tok), []byte(u.token)) != 1 {
			writeErr(w, http.StatusUnauthorized, "bad token")
			return
		}
		if r.Method == http.MethodPost && !strings.HasPrefix(r.URL.Path, "/ui/api/clip/") { // those set their own limit
			r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		}
		h(w, r)
	}
}

func decodeBody(r *http.Request, v any) error { return json.NewDecoder(r.Body).Decode(v) }

// ---------- window handling ----------

func findEdge() string {
	for _, base := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LocalAppData")} {
		if base == "" {
			continue
		}
		p := filepath.Join(base, "Microsoft", "Edge", "Application", "msedge.exe")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// open shows the control window of console mode (Edge app window, or the default browser).
func (u *localUI) open() error {
	u.lastOpen.Store(time.Now().UnixNano())
	dir, _ := configDir()
	if edge := findEdge(); edge != "" {
		return u.start(edge, "--app="+u.url(), "--window-size=500,780",
			"--user-data-dir="+filepath.Join(dir, "uiprofile"), "--no-first-run", "--no-default-browser-check")
	}
	return u.openBrowser(u.url())
}

// visible reports whether the window polled recently.
func (u *localUI) visible() bool {
	return time.Since(time.Unix(0, u.lastPoll.Load())) < 3*time.Second
}

// ensureVisible opens the window if needed and waits for it to poll.
func (u *localUI) ensureVisible(wait time.Duration) bool {
	if f := u.onIncoming.Load(); f != nil { // desktop app: bring its window up
		name, ip := "", ""
		var latest time.Time
		for _, p := range u.srv.asks.list() {
			if p.expires.After(latest) {
				latest, name, ip = p.expires, p.name, p.ip
			}
		}
		(*f)(name, ip)
		return true
	}
	if u.visible() {
		return true
	}
	if time.Since(time.Unix(0, u.lastOpen.Load())) > 10*time.Second {
		if err := u.open(); err != nil {
			return false
		}
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if u.visible() {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

func checkWebURL(target string) error {
	pu, err := url.Parse(target)
	if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") {
		return errors.New("refusing to open non-web URL")
	}
	return nil
}

// openBrowser opens a web page in the default browser (as the PC user).
func (u *localUI) openBrowser(target string) error {
	if err := checkWebURL(target); err != nil {
		return err
	}
	return u.start("rundll32", "url.dll,FileProtocolHandler", target)
}

// frontHeader marks calls that come through the window of service mode, which
// can change settings with an administrator's approval (machinepatch.go).
const (
	frontHeader     = "X-MyDesk-Front"
	autostartHeader = "X-MyDesk-Autostart" // the front: true or false
	frontPIDHeader  = "X-MyDesk-PID"       // the front's process
)

// errManaged rejects setting changes in service mode: the settings are
// machine-wide (ProgramData) and only administrators may change them.
const errManaged = "MyDesk runs as a Windows service on this PC. An administrator changes this setting with  mydesk.exe -machine ...  (see README)"

// ---------- API ----------

type uiPending struct {
	Rid       string `json:"rid"`
	Name      string `json:"name"`
	IP        string `json:"ip"`
	ExpiresIn int    `json:"expires_in"`
	DeviceID  string `json:"device_id"` // verified device key ("" if none)
}

type uiSession struct {
	Sid          string       `json:"sid"`
	Name         string       `json:"name"`
	IP           string       `json:"ip"`
	Since        int64        `json:"since"`
	Relay        bool         `json:"relay"`
	Perm         perms        `json:"perm"`
	DeviceID     string       `json:"device_id"`
	TrustedUntil *int64       `json:"trusted_until,omitempty"` // absent = not trusted, 0 = no expiry
	Offer        *switchOffer `json:"offer,omitempty"`         // it wants to show its own screen
}

type uiTrusted struct {
	Key      string `json:"key"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	Perm     perms  `json:"perm"`
	Added    int64  `json:"added"`
	Until    int64  `json:"until"`
	LastUsed int64  `json:"last_used"`
	Via      string `json:"via"`
}

func (u *localUI) handleState(w http.ResponseWriter, r *http.Request) {
	u.lastPoll.Store(time.Now().UnixNano())
	s := u.srv
	if s.managed && r.URL.Query().Has("fresh") { // the window just had a setting changed
		s.auth.refresh()
	}
	cfg := s.auth.config()
	connected, serr := false, ""
	if s.rv != nil {
		connected, serr = s.rv.status()
	}
	p2pOn, p2pTotal := 0, 0
	if s.p2p == nil && s.managed { // service-mode helper: the service runs P2P and reports its counts
		v := s.p2pMirror.Load()
		p2pOn, p2pTotal = int(v>>32), int(v&0xFFFFFFFF)
		if p2pOn > 0 {
			connected, serr = true, ""
		}
	}
	if s.p2p != nil {
		var perr string
		p2pOn, p2pTotal, perr = s.p2p.status()
		if p2pOn > 0 { // reachable by ID with no server at all
			connected, serr = true, ""
		} else if serr == "" {
			serr = perr
		}
	}
	pending := []uiPending{}
	for _, p := range s.asks.list() {
		pending = append(pending, uiPending{Rid: p.rid, Name: p.name, IP: p.ip, ExpiresIn: int(time.Until(p.expires).Seconds()),
			DeviceID: p.deviceID})
	}
	sessions := []uiSession{}
	for _, ss := range s.listSessions() {
		us := uiSession{Sid: ss.sid, Name: ss.info.Name, IP: ss.info.IP,
			Since: ss.since.Unix(), Relay: ss.info.Relay, Perm: ss.permissions(), Offer: ss.offer.Load()}
		if dev := ss.info.device; dev != nil {
			us.DeviceID = dev.id
			if until, ok := s.trustState(dev); ok {
				us.TrustedUntil = &until
			}
		}
		sessions = append(sessions, us)
	}
	trusted := []uiTrusted{}
	for _, d := range liveTrusted(cfg.Trusted, s.auth.now().Unix()) {
		trusted = append(trusted, uiTrusted{Key: trustKey(d.Pub), ID: d.ID, Name: d.Name, Perm: s.trustedPerms(&cfg, d),
			Added: d.Added, Until: d.Until, LastUsed: d.LastUsed, Via: d.Via})
	}
	swBusy, swErr := u.svcSwitch.state()
	history := cfg.History
	if history == nil {
		history = []historyEntry{}
	}
	autostart := autostartEnabled()
	if s.managed {
		autostart = r.Header.Get(autostartHeader) == "true"
	}
	st := map[string]any{
		"version": version, "id": s.p2pID, "server_id": cfg.DeviceID, "name": s.deviceName(), "fingerprint": fingerprint(s.ident.spki),
		"server":       map[string]any{"url": cfg.ServerURL, "connected": connected, "error": serr, "key_set": cfg.ServerKey != ""},
		"password_set": cfg.hasPassword(), "interactive": !cfg.NoInteractive, "managed": s.managed, "elevate": s.managed && r.Header.Get(frontHeader) != "",
		"lan":     map[string]any{"enabled": len(s.lanURLs) > 0, "urls": s.lanURLs},
		"pending": pending, "sessions": sessions, "chat_seq": s.chat.last(), "history": history,
		"trust":          map[string]any{"enabled": !cfg.TrustOff, "remember": cfg.TrustRemember, "remember_days": cfg.rememberDays()},
		"trusted":        trusted,
		"p2p":            map[string]int{"brokers": p2pOn, "total": p2pTotal},
		"platform":       map[string]bool{"autostart": autostart, "service": u.serviceActive() && profileName == ""}, // a -profile test instance is not the service
		"service_switch": map[string]any{"busy": swBusy, "error": swErr, "available": s.managed || u.onServiceOn.Load() != nil},
		"update_check":   cfg.updateCheckOn(),
		"idle_minutes":   cfg.IdleMin,
		"lock_on_end":    cfg.LockOnEnd,
		"audio":          !cfg.NoAudio,
		"totp":           map[string]any{"enabled": cfg.totp != nil, "backup_left": cfg.backupLeft()},
	}
	st["admin"] = s.adminPC
	if s.adminPC {
		st["unattended_admin"] = !cfg.NoUnattendedAdmin
	}
	code, left := s.support.current(s.auth.now())
	st["support"] = map[string]any{"code": code, "expires_in": int(left.Seconds())}
	if up := u.updateState(); up != nil {
		st["update"] = up
	}
	writeJSON(w, http.StatusOK, st)
}

// handleHistoryClear empties the incoming connection history.
func (u *localUI) handleHistoryClear(w http.ResponseWriter, r *http.Request) {
	if err := u.srv.clearHistory(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// serviceActive is serviceRunning() cached for a few seconds (state is polled often).
func (u *localUI) serviceActive() bool {
	u.svcMu.Lock()
	defer u.svcMu.Unlock()
	if time.Since(u.svcAt) > 5*time.Second {
		u.svcRunning, u.svcAt = serviceRunning(), time.Now()
	}
	return u.svcRunning
}

// releasePort stops serving the control window over TCP (the desktop app's
// own window does not use it), so the service's window can take the port.
func (u *localUI) releasePort() { u.ln.Close() }

// handleServiceMode turns service mode on (desktop app) or off (the
// service's control window). Either way Windows asks for administrator
// approval first (servicemode_windows.go): this only starts that prompt.
func (u *localUI) handleServiceMode(w http.ResponseWriter, r *http.Request) {
	var body struct{ On *bool }
	if decodeBody(r, &body) != nil || body.On == nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if !*body.On {
		if !u.srv.managed {
			writeErr(w, http.StatusConflict, "MyDesk already runs as Normal.")
			return
		}
		if !u.svcSwitch.claimOff() {
			writeErr(w, http.StatusConflict, "Already waiting for administrator approval.")
			return
		}
		exe, err := os.Executable()
		if err == nil {
			err = u.start(exe, "-service-switch", "off") // as the signed-in user, who gets the UAC prompt
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]bool{"ok": true})
		return
	}
	quit := u.onServiceOn.Load()
	switch {
	case u.srv.managed || u.serviceActive():
		writeErr(w, http.StatusConflict, "MyDesk already runs as Administrator.")
		return
	case quit == nil:
		writeErr(w, http.StatusConflict, "Only the desktop app can do this. Run  mydesk.exe -service install  as administrator.")
		return
	}
	if !u.svcSwitch.start(func() error { return u.switchToService("", *quit) }) {
		writeErr(w, http.StatusConflict, "Already waiting for administrator approval.")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"ok": true})
}

func (u *localUI) switchToService(keepID string, quit func()) error {
	if err := serviceModeOn(findAppWindow(), keepID, u.releasePort); err != nil {
		return err
	}
	quit() // the service hosts this PC's ID now
	return nil
}

// elevateFor is server.elevate of the desktop app: service mode for a viewer
// that asked, if this PC keeps its ID. leaving runs before the sessions end.
func (u *localUI) elevateFor(show, quit func()) func(leaving func()) error {
	return func(leaving func()) error {
		done := make(chan error, 1)
		if !u.svcSwitch.start(func() error {
			show() // Windows puts its prompt in front only for the program in front
			waitFor(5*time.Second, func() bool { return findAppWindow() != 0 })
			err := u.switchToService(u.srv.p2pID, func() { leaving(); quit() })
			done <- err
			return err
		}) {
			return errors.New("already waiting for administrator approval")
		}
		return <-done
	}
}

// handleAutostart turns "Start with Windows" on or off. In service
// mode the front does it, as the user (servicefront_windows.go).
func (u *localUI) handleAutostart(w http.ResponseWriter, r *http.Request) {
	if u.srv.managed {
		writeErr(w, http.StatusForbidden, "Not available here: change it in the MyDesk window.")
		return
	}
	serveAutostart(w, r)
}

func serveAutostart(w http.ResponseWriter, r *http.Request) {
	var body struct{ On *bool }
	if decodeBody(r, &body) != nil || body.On == nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if err := setAutostart(*body.On); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true, "autostart": autostartEnabled()})
}

// handleKeyCapture: the viewer's session has (or lost) the keyboard, so Win and
// Alt+Tab style shortcuts go to the remote PC (see keyhook_windows.go).
func (u *localUI) handleKeyCapture(w http.ResponseWriter, r *http.Request) {
	var body struct{ On *bool }
	if decodeBody(r, &body) != nil || body.On == nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	setKeyCapture(*body.On)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (u *localUI) handleChatGet(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	writeJSON(w, http.StatusOK, map[string]any{"messages": u.srv.chat.since(since)})
}

func (u *localUI) handleChatPost(w http.ResponseWriter, r *http.Request) {
	var body struct{ Sid, Text string }
	if decodeBody(r, &body) != nil || strings.TrimSpace(body.Text) == "" {
		writeErr(w, http.StatusBadRequest, "empty message")
		return
	}
	ss := u.srv.findSession(body.Sid)
	if ss == nil {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	text := body.Text
	if rs := []rune(text); len(rs) > 4000 {
		text = string(rs[:4000])
	}
	ss.sendJSON(map[string]string{"t": "chat", "text": text})
	u.srv.chat.add(ss.sid, ss.info.Name, "local", text)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (u *localUI) handlePassword(w http.ResponseWriter, r *http.Request) {
	if u.srv.managed {
		writeErr(w, http.StatusForbidden, errManaged)
		return
	}
	var body struct{ Password string }
	if decodeBody(r, &body) != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if err := u.srv.auth.update(func(c *Config) error { return c.setPassword(body.Password) }); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	u.srv.logf("unattended password changed from the control window")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleTOTP sets up two-step codes: begin (a new secret for the
// authenticator app), enable (with a code from it; answers the backup codes,
// shown once) and disable.
func (u *localUI) handleTOTP(w http.ResponseWriter, r *http.Request) {
	if u.srv.managed {
		writeErr(w, http.StatusForbidden, errManaged)
		return
	}
	var body struct{ Action, Code string }
	if decodeBody(r, &body) != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	u.totpMu.Lock()
	defer u.totpMu.Unlock()
	a := u.srv.auth
	switch body.Action {
	case "begin":
		if cfg := a.config(); !cfg.hasPassword() {
			writeErr(w, http.StatusConflict, errTOTPNeedsPassword.Error())
			return
		}
		u.totpNew = newTOTPSecret()
		writeJSON(w, http.StatusOK, map[string]string{
			"secret": base32NoPad.EncodeToString(u.totpNew), "uri": totpURI(u.totpNew, u.srv.deviceName())})
	case "enable":
		if u.totpNew == nil {
			writeErr(w, http.StatusConflict, "Start the setup again.")
			return
		}
		codes, err := a.enableTOTP(u.totpNew, body.Code)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		u.totpNew = nil
		u.srv.logf("two-step codes switched on")
		writeJSON(w, http.StatusOK, map[string]any{"backup": codes})
	case "disable":
		if err := a.disableTOTP(); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		u.srv.logf("two-step codes switched off")
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		writeErr(w, http.StatusBadRequest, "bad request")
	}
}

// handleSupport creates (on) or cancels a one-time support code; the code
// itself is part of the state.
func (u *localUI) handleSupport(w http.ResponseWriter, r *http.Request) {
	var body struct{ On bool }
	if decodeBody(r, &body) != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	do := u.srv.cancelSupportCode
	if body.On {
		do = u.srv.newSupportCode
	}
	if err := do(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// settingsPatch is what the window's Settings change; nil: leave it as it is.
type settingsPatch struct {
	Name            *string `json:"name"`
	Interactive     *bool   `json:"interactive"`
	UpdateCheck     *bool   `json:"update_check"`
	IdleMinutes     *int    `json:"idle_minutes"`
	LockOnEnd       *bool   `json:"lock_on_end"`
	Audio           *bool   `json:"audio"`
	UnattendedAdmin *bool   `json:"unattended_admin"`
	ServerURL       *string `json:"server_url"`
	ServerKey       *string `json:"server_key"`

	TrustEnabled      *bool `json:"trust_enabled"`
	TrustRemember     *bool `json:"trust_remember"`
	TrustRememberDays *int  `json:"trust_remember_days"`
}

func (p *settingsPatch) apply(c *Config) error {
	if p.TrustRememberDays != nil && !validRememberDays(*p.TrustRememberDays) {
		return errors.New("trust_remember_days must be 7, 30, 90 or 0 (no expiry)")
	}
	if p.IdleMinutes != nil && !idleChoices[*p.IdleMinutes] {
		return errors.New("idle_minutes must be 0 (never), 5, 15, 30, 60 or 240")
	}
	if p.TrustEnabled != nil {
		c.TrustOff = !*p.TrustEnabled
	}
	if p.TrustRemember != nil {
		c.TrustRemember = *p.TrustRemember
	}
	if p.TrustRememberDays != nil {
		d := *p.TrustRememberDays // a new pointer: configs are shared copies
		c.TrustRememberDays = &d
	}
	if p.Name != nil {
		c.DeviceName = cleanName(*p.Name)
	}
	if p.Interactive != nil {
		c.NoInteractive = !*p.Interactive
	}
	if p.IdleMinutes != nil {
		c.IdleMin = *p.IdleMinutes
	}
	if p.LockOnEnd != nil {
		c.LockOnEnd = *p.LockOnEnd
	}
	if p.Audio != nil {
		c.NoAudio = !*p.Audio
	}
	if p.UnattendedAdmin != nil {
		c.NoUnattendedAdmin = !*p.UnattendedAdmin
	}
	if p.UpdateCheck != nil {
		c.NoUpdateCheck = !*p.UpdateCheck
	}
	if p.ServerURL != nil {
		v := strings.TrimSpace(*p.ServerURL)
		if v != "" {
			if _, err := wsBase(v); err != nil {
				return err
			}
		}
		c.ServerURL = v
	}
	if p.ServerKey != nil {
		c.ServerKey = *p.ServerKey
	}
	return nil
}

// onlyName: just this device's name changes. It opens nothing to anybody, so
// it needs no administrator, unlike the other settings of service mode.
func (p settingsPatch) onlyName() bool {
	named := p.Name != nil
	p.Name = nil
	return named && p == settingsPatch{}
}

func (u *localUI) handleSettings(w http.ResponseWriter, r *http.Request) {
	body := &settingsPatch{}
	if decodeBody(r, body) != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if body.onlyName() {
		if err := u.saveOwn(body.apply); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if u.srv.managed {
		writeErr(w, http.StatusForbidden, errManaged)
		return
	}
	reconnect := false
	err := u.srv.auth.update(func(c *Config) error {
		url, key := c.ServerURL, c.ServerKey
		err := body.apply(c)
		reconnect = url != c.ServerURL || key != c.ServerKey
		return err
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if reconnect && u.srv.rv != nil {
		u.srv.rv.reconnect()
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (u *localUI) handlePending(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Action    string `json:"action"`
		TrustDays *int   `json:"trust_days"`
	}
	if decodeBody(r, &body) != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	switch body.Action {
	case "accept", "view", "reject":
	default:
		writeErr(w, http.StatusBadRequest, "unknown action")
		return
	}
	if u.srv.managed && body.Action != "reject" {
		writeErr(w, http.StatusForbidden, "Allow access in the MyDesk prompt window on this PC (this window can only reject).")
		return
	}
	rid := r.PathValue("rid")
	trustDays := 0
	if body.TrustDays != nil && body.Action != "reject" { // ignored for reject
		if *body.TrustDays != 0 {
			if _, err := trustUntil(*body.TrustDays, time.Now()); err != nil {
				writeErr(w, http.StatusBadRequest, "trust_days must be 0, 1, 7, 30, 90 or -1 (no expiry)")
				return
			}
		}
		if p := u.srv.asks.get(rid); p != nil && p.deviceID != "" { // ignored without a verified device
			trustDays = *body.TrustDays
		}
	}
	if trustDays != 0 {
		cfg := u.srv.auth.config()
		if cfg.TrustOff {
			writeErr(w, http.StatusConflict, errTrustOff.Error())
			return
		}
		// Say so now, while the PC user can still choose; the grant itself
		// happens when the connection continues.
		if len(liveTrusted(cfg.Trusted, u.srv.auth.now().Unix())) >= maxTrusted {
			writeErr(w, http.StatusConflict, errTrustFull.Error())
			return
		}
	}
	if !u.srv.asks.resolveTrust(rid, body.Action, trustDays) {
		writeErr(w, http.StatusNotFound, "request expired")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleSessionTrust is "Trust this device" on a running session: its
// verified device key is trusted with the session's current permissions.
func (u *localUI) handleSessionTrust(w http.ResponseWriter, r *http.Request) {
	if u.srv.managed {
		writeErr(w, http.StatusForbidden, errManaged)
		return
	}
	var body struct {
		Days *int `json:"days"`
	}
	if decodeBody(r, &body) != nil || body.Days == nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	until, err := trustUntil(*body.Days, u.srv.auth.now())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ss := u.srv.findSession(r.PathValue("sid"))
	if ss == nil {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	if ss.info.device == nil {
		writeErr(w, http.StatusBadRequest, "This viewer did not prove a device key, so it can't be trusted.")
		return
	}
	switch err := u.srv.grantTrust(ss.info.device, ss.info.Name, ss.permissions(), until, sessionTrustVia(ss), sessionTrustGuard(ss)); {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case errors.Is(err, errTrustFull), errors.Is(err, errTrustOff), errors.Is(err, errPasswordChanged):
		writeErr(w, http.StatusConflict, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

var trustKeyRe = regexp.MustCompile(`^[0-9a-f]{16}$`)

// handleTrustedRemove removes one trusted device. Its live sessions are
// told (trusted -1) but stay connected. Allowed in service mode too (it only
// reduces access); the service then does it (removeTrusted).
func (u *localUI) handleTrustedRemove(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if !trustKeyRe.MatchString(key) {
		writeErr(w, http.StatusBadRequest, "bad key")
		return
	}
	found, err := u.srv.removeTrusted(key)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, "trusted device not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleTrustedUntil changes how long one trusted device is let in.
func (u *localUI) handleTrustedUntil(w http.ResponseWriter, r *http.Request) {
	var body struct{ Days int }
	key := r.PathValue("key")
	if !trustKeyRe.MatchString(key) || decodeBody(r, &body) != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	found, err := u.srv.retimeTrusted(key, body.Days, u.srv.managed)
	switch {
	case err != nil:
		writeErr(w, http.StatusBadRequest, err.Error())
	case !found:
		writeErr(w, http.StatusNotFound, "trusted device not found")
	default:
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (u *localUI) handleTrustedClear(w http.ResponseWriter, r *http.Request) {
	if err := u.srv.clearTrusted(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (u *localUI) handleSessionPerm(w http.ResponseWriter, r *http.Request) {
	var p perms
	if decodeBody(r, &p) != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	ss := u.srv.findSession(r.PathValue("sid"))
	if ss == nil {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	// service mode: the user's own programs can reach this window, so it
	// may only take permissions away (see askUser)
	if !ss.setPerm(p, u.srv.managed) {
		writeErr(w, http.StatusForbidden, "In administrator mode permissions can only be reduced here.")
		return
	}
	if p.Admin && !ss.permissions().Admin { // granted in MyDesk's own prompt, not here
		if err := ss.askAdmin(); err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (u *localUI) handleSessionDisconnect(w http.ResponseWriter, r *http.Request) {
	ss := u.srv.findSession(r.PathValue("sid"))
	if ss == nil {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	// Disconnect ends this session; a trusted device stays trusted unless
	// the PC user also asks to remove the trust ({"untrust":true}), which
	// covers any via. The resume lineage always dies first, so the session
	// can't simply resume; then the trust (the viewer is told -1 before the
	// bye); then the bye. A viewer's own bye never untrusts.
	var body struct{ Untrust bool }
	_ = decodeBody(r, &body) // an empty body is a plain disconnect
	ss.revokeGrant()
	var untrusted bool
	var err error
	if body.Untrust {
		untrusted, err = u.srv.untrustDevice(ss.info.device)
		if err != nil {
			u.srv.logf("disconnect: removing trust: %v", err)
		} else if untrusted {
			u.srv.logf("trusted device %s (%s) removed: disconnected by the PC user", ss.info.Name, ss.info.device.id)
		}
	}
	ss.disconnectByHost()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Disconnected, but the device is still trusted: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true, "untrusted": untrusted})
}
