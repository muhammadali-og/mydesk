package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	maxInFlight    = 2
	ackTimeout     = 3 * time.Second
	secureCheckGap = time.Second
	deskCheckGap   = 200 * time.Millisecond
)

type streamSettings struct {
	Monitor int
	Quality int
	FPS     int
	Scale   float64
}

// perms is what the remote side may do. Enforced here, on the host.
type perms struct {
	Input     bool `json:"input"`
	Clipboard bool `json:"clipboard"`
	Files     bool `json:"files"`
}

var (
	fullPerms = perms{Input: true, Clipboard: true, Files: true}
	viewPerms = perms{}
)

type clientMsg struct {
	T       string          `json:"t"`
	X       float64         `json:"x"`
	Y       float64         `json:"y"`
	B       int             `json:"b"`
	N       int             `json:"n"`
	Dx      float64         `json:"dx"`
	Dy      float64         `json:"dy"`
	S       string          `json:"s"`
	K       json.RawMessage `json:"k"`
	I       int             `json:"i"`
	Seq     uint32          `json:"seq"`
	Quality *int            `json:"quality"`
	FPS     *int            `json:"fps"`
	Scale   *float64        `json:"scale"`
	Text    string          `json:"text"`
	A       string          `json:"a"`
	On      bool            `json:"on"` // privacy
	// file transfer
	Rid  uint32 `json:"rid"`
	Path string `json:"path"`
	Dir  string `json:"dir"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	More bool   `json:"more"` // clipboard: more files of the same group follow
	// pointer strokes, wake
	P     [][2]float64 `json:"p"`
	C     int          `json:"c"`
	New   bool         `json:"new"`
	Clear bool         `json:"clear"`
	MAC   string       `json:"mac"`
	// switch sides: the viewer's own ID and a support code for it
	ID   string `json:"id"`
	Code string `json:"code"`
}

// ---------- transports ----------

// transport carries session messages: the v1 LAN WebSocket (JSON as text,
// frames as binary) or the end-to-end encrypted MDP relay channel.
type transport interface {
	Recv(ctx context.Context) (inner byte, data []byte, err error)
	SendJSON(ctx context.Context, v any) error
	SendFrame(ctx context.Context, frame []byte) error
	SendChunk(ctx context.Context, rid uint32, data []byte) error
	// SendVideo sends one H.264 access unit on the WebRTC video track (video.go).
	SendVideo(ctx context.Context, au []byte) error
	// VideoFeedback: did the receiver ask for a key frame since the last
	// call, and its estimated bandwidth in bits/s (0 = not known yet).
	VideoFeedback() (key bool, bitrate int)
	// SendAudio sends one 20 ms Opus packet on the WebRTC audio track (audio.go).
	SendAudio(ctx context.Context, ts uint32, pkt []byte) error
	Close()
}

type wsTransport struct{ ws *websocket.Conn }

func (t wsTransport) Recv(ctx context.Context) (byte, []byte, error) {
	for {
		typ, data, err := t.ws.Read(ctx)
		if err != nil {
			return 0, nil, err
		}
		if typ == websocket.MessageText {
			return innerJSON, data, nil
		}
	}
}

func (t wsTransport) SendJSON(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return t.ws.Write(ctx, websocket.MessageText, b)
}

func (t wsTransport) SendFrame(ctx context.Context, f []byte) error {
	return t.ws.Write(ctx, websocket.MessageBinary, f)
}

func (t wsTransport) SendVideo(context.Context, []byte) error { return errNoVideo }
func (t wsTransport) VideoFeedback() (bool, int)              { return false, 0 }
func (t wsTransport) SendAudio(context.Context, uint32, []byte) error {
	return errNoAudio
}
func (t wsTransport) SendChunk(context.Context, uint32, []byte) error {
	return errors.New("file chunks are not supported on the LAN transport")
}

func (t wsTransport) Close() { t.ws.CloseNow() }

type mdpTransport struct {
	ch *secureChannel
}

func (t mdpTransport) Recv(ctx context.Context) (byte, []byte, error) { return t.ch.Recv(ctx) }
func (t mdpTransport) SendJSON(ctx context.Context, v any) error      { return t.ch.SendJSON(ctx, v) }
func (t mdpTransport) SendFrame(ctx context.Context, f []byte) error {
	return t.ch.Send(ctx, innerFrame, f)
}
func (t mdpTransport) SendChunk(ctx context.Context, rid uint32, data []byte) error {
	b := make([]byte, 4+len(data))
	b[0], b[1], b[2], b[3] = byte(rid), byte(rid>>8), byte(rid>>16), byte(rid>>24)
	copy(b[4:], data)
	return t.ch.Send(ctx, innerChunk, b)
}
func (t mdpTransport) SendVideo(_ context.Context, au []byte) error {
	if t.ch.video == nil {
		return errNoVideo
	}
	return t.ch.video.write(au)
}
func (t mdpTransport) VideoFeedback() (bool, int) {
	if t.ch.video == nil {
		return false, 0
	}
	return t.ch.video.feedback()
}
func (t mdpTransport) SendAudio(_ context.Context, ts uint32, pkt []byte) error {
	if t.ch.audio == nil {
		return errNoAudio
	}
	return t.ch.audio.writeAudio(ts, pkt)
}
func (t mdpTransport) Close() { t.ch.pipe.Close() }

// ---------- session ----------

type sessionInfo struct {
	Name  string
	IP    string
	Relay bool
	Perm  perms
	Mode  string      `json:"mode,omitempty"`  // how it signed in: password, interactive, trusted, resume ("" on the LAN page)
	Video bool        `json:"video,omitempty"` // the connection carries a WebRTC video track for the screen
	Audio bool        `json:"audio,omitempty"` // ... and one for its sound
	link  *resumeLink // resume ticket issued for this session; nil when not offered

	// Service mode: the verified device as the pipe's session-open message
	// carries it to the desktop helper (toWire/fromWire in svclink.go).
	DeviceID  string `json:"device_id,omitempty"`
	DevicePub string `json:"device_pub,omitempty"` // base64 SPKI DER
	TrustSent *int64 `json:"trust_sent,omitempty"` // trust in auth_ok; nil = not trusted

	// trusted devices (trust.go); unexported, so sent to the helper only as above
	device    *deviceKey // verified device key of the viewer; nil if none
	trustSent int64      // trust the viewer was told in auth_ok (-1 = not trusted)
	pwLineage bool       // approved through the password (see grant.password): card trust is via "password"
	pwTag     [32]byte   // with pwLineage: passwordTag at that sign-in (see grant.pwTag)
}

type session struct {
	srv   *server
	tr    transport
	sid   string
	info  sessionInfo
	since time.Time
	ctx   context.Context
	stop  context.CancelFunc

	mu       sync.Mutex
	settings streamSettings
	mon      Monitor // monitor currently streamed (used for input mapping)
	perm     perms
	frozen   bool // superseded by a resume: setPerm no longer changes anything

	inFlight atomic.Int32
	ackCh    chan struct{}
	reconfig chan struct{}
	forceKey atomic.Bool
	noVideo  atomic.Bool  // the viewer can't show the video track, or the encoder failed: JPEG frames
	normal   atomic.Bool  // ended on purpose (bye, host user): the resume ticket dies with it
	byHost   atomic.Bool  // ended by the person at the PC
	active   atomic.Int64 // unix time of the viewer's last activity (idle timeout)

	audioMu   sync.Mutex
	audioStop context.CancelFunc // sound is being sent
	audioDone chan struct{}      // closed when the last sender finished

	trustMu   sync.Mutex // serializes trust updates to the viewer (pushTrust)
	pvMu      sync.Mutex // orders privacy on/off against permission changes and the session's end
	pvEnded   bool       // the session is over: privacy may not be turned on any more
	trustSent int64      // last trust state the viewer was told; -1 = not trusted

	fs       fsState
	clip     clipState
	lastWake time.Time // read loop only
	offer    atomic.Pointer[switchOffer]
	fsMu     sync.Mutex
	fsw      fsWorker // service mode: impersonates the signed-in user
	fsClosed bool     // closeFS ran: no file operation may run any more

	heldMu sync.Mutex
	held   map[any]bool // keys (keyCode) and mouse buttons (int) the viewer pressed and hasn't released
}

var errFSClosed = errors.New("session is closing")

// fsDo runs a file operation. In service mode the helper is SYSTEM, so file
// operations run on a thread impersonating the signed-in user: remote file
// access never gets more rights than that user has.
func (ss *session) fsDo(fn func()) error {
	if ss.srv.userFS == nil {
		fn()
		return nil
	}
	ss.fsMu.Lock()
	if ss.fsClosed {
		ss.fsMu.Unlock()
		return errFSClosed
	}
	if ss.fsw == nil {
		w, err := ss.srv.userFS()
		if err != nil {
			ss.fsMu.Unlock()
			return err
		}
		ss.fsw = w
	}
	w := ss.fsw
	ss.fsMu.Unlock()
	w.do(fn)
	return nil
}

// fsExisting runs fn on the worker if there is one. Without a worker nothing
// was created on disk: in user mode fn runs directly (it has nothing to
// touch); in service mode it is dropped, because running file code without
// impersonation would run it as SYSTEM.
func (ss *session) fsExisting(fn func()) {
	ss.fsMu.Lock()
	w := ss.fsw
	ss.fsMu.Unlock()
	if w != nil {
		w.do(fn)
	} else if ss.srv.userFS == nil {
		fn()
	}
}

// closeFS stops transfers, deletes partial uploads and ends the worker. The
// worker stays set until cleanup has run, and fsClosed keeps a racing
// readLoop from starting a new one.
func (ss *session) closeFS() {
	ss.fsMu.Lock()
	ss.fsClosed = true
	w := ss.fsw
	ss.fsMu.Unlock()
	if w == nil {
		if ss.srv.userFS == nil {
			ss.fs.cleanup()
		}
		return
	}
	w.do(ss.fs.cleanup)
	w.stop() // do() after stop() is a no-op, so late messages are dropped
}

func newSID() string {
	b := make([]byte, 9)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// runSession streams the screen and handles input until ctx ends or the
// transport fails. It registers the session for the local control window.
func (s *server) runSession(ctx context.Context, tr transport, info sessionInfo) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ss := &session{
		srv: s, tr: tr, sid: newSID(), info: info, since: time.Now(), ctx: ctx, stop: cancel,
		settings:  streamSettings{Quality: 60, FPS: 15, Scale: 1},
		perm:      info.Perm,
		ackCh:     make(chan struct{}, 1),
		reconfig:  make(chan struct{}, 1),
		trustSent: -1,
	}
	if info.device != nil {
		ss.trustSent = info.trustSent
	}
	defer ss.endPrivacy() // never outlive the session
	defer ss.releaseHeld()
	if info.Video {
		ss.settings.FPS = 30 // a video frame costs little; unchanged screens are skipped anyway
	}
	if !s.resume.attach(info.link, ss) {
		s.logf("resume: session for %s (%s) not started (ticket used or grant revoked)", info.Name, info.IP)
		return
	}
	defer s.lockOnEnd(ss) // after removeSession: another session keeps the PC unlocked
	s.addSession(ss)
	defer s.removeSession(ss)
	if info.Mode == "support" {
		s.support.clear() // used: the helper's window stops showing it too
	}
	go ss.idleLoop()
	if f := s.onConnect.Load(); f != nil {
		if title, text, ok := connectNotice(info); ok {
			go (*f)(title, text)
		}
	}
	if info.device != nil {
		s.pushTrust(ss) // a change between auth_ok and now reached no session list yet
	}
	// Any end that was not a bye or a host-user disconnect (transport error,
	// timeout, resume takeover) leaves the ticket usable for a while.
	defer func() { s.resume.ended(info.link, ss.normal.Load(), ss.permissions()) }()
	defer ss.closeFS()
	defer drawExpire(ss)
	s.logf("session start: %s (%s) perm=%+v", info.Name, info.IP, info.Perm)
	defer s.logf("session end: %s (%s)", info.Name, info.IP)
	go ss.readLoop()
	ss.captureLoop()
}

// revokeGrant marks the session as ended on purpose and kills its whole
// resume lineage at once, so a viewer that said goodbye (or was disconnected
// by the host user) can't come back, however fast it resumes.
func (ss *session) revokeGrant() {
	ss.normal.Store(true)
	ss.srv.resume.revokeGrant(ss.info.link)
}

// disconnectByHost is the PC user's Disconnect. The grant is revoked before
// the bye goes out: a slow or dead link must not leave a window for a resume.
func (ss *session) disconnectByHost() {
	ss.byHost.Store(true)
	ss.end("disconnected by the PC user")
}

// end closes the session for good, telling the viewer why.
func (ss *session) end(reason string) {
	ss.revokeGrant()
	wctx, cancel := context.WithTimeout(ss.ctx, 2*time.Second)
	ss.tr.SendJSON(wctx, map[string]string{"t": "bye", "reason": reason})
	cancel()
	ss.stop()
}

// freeze supersedes the session for a resume: it returns the permissions as
// they are right now and makes setPerm a no-op, so the resumed session can
// never hold more than the host user last allowed.
func (ss *session) freeze() perms {
	ss.mu.Lock()
	ss.frozen = true
	ss.mu.Unlock()
	return ss.permissions()
}

func (ss *session) sendJSON(v any) {
	wctx, cancel := context.WithTimeout(ss.ctx, 10*time.Second)
	defer cancel()
	if err := ss.tr.SendJSON(wctx, v); err != nil {
		ss.stop()
	}
}

func (ss *session) currentMon() Monitor {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	return ss.mon
}

func (ss *session) permissions() perms {
	ss.mu.Lock()
	p := ss.perm
	ss.mu.Unlock()
	return ss.srv.hostLimits(p)
}

// hostLimits applies the host-wide restrictions (-viewonly, -no-files).
func (s *server) hostLimits(p perms) perms {
	if s.opts.viewOnly {
		p.Input = false
	}
	if s.opts.noFiles {
		p.Files = false
	}
	return p
}

// covers reports whether p grants nothing beyond a.
func (a perms) covers(p perms) bool {
	return (a.Input || !p.Input) && (a.Clipboard || !p.Clipboard) && (a.Files || !p.Files)
}

// setPerm is called from the local control window. With onlyReduce it
// refuses (false) to grant anything not granted already.
func (ss *session) setPerm(p perms, onlyReduce bool) bool {
	ss.mu.Lock()
	if ss.frozen || (onlyReduce && !ss.perm.covers(p)) {
		ss.mu.Unlock()
		return false
	}
	lostClip := ss.perm.Clipboard && !p.Clipboard
	ss.perm = p
	ss.mu.Unlock()
	if !p.Input {
		ss.releaseHeld()
		ss.pvMu.Lock()
		_ = setPrivacy(ss, false)
		ss.pvMu.Unlock()
		ss.sendJSON(map[string]any{"t": "privacy", "on": false})
	}
	if !p.Files || lostClip { // a clipboard transfer may be running
		ss.fsExisting(ss.fs.cleanup) // stop running downloads, delete partial uploads
	}
	ss.sendJSON(map[string]any{"t": "perm", "perm": ss.permissions()})
	return true
}

// toScreen maps normalized (0..1) coordinates on the current monitor to
// absolute virtual-desktop pixels.
func toScreen(m Monitor, x, y float64) (int, int) {
	x, y = clampF(x, 0, 1), clampF(y, 0, 1)
	return m.X + int(math.Round(x*float64(m.W-1))), m.Y + int(math.Round(y*float64(m.H-1)))
}

func (ss *session) readLoop() {
	defer ss.stop()
	for ss.ctx.Err() == nil { // stop on bye/disconnect even if messages are queued
		inner, data, err := ss.tr.Recv(ss.ctx)
		if err != nil || ss.ctx.Err() != nil {
			return
		}
		if inner == innerChunk {
			ss.touch()
		}
		switch inner {
		case innerJSON:
			var m clientMsg
			if json.Unmarshal(data, &m) == nil {
				ss.handle(&m)
			}
		case innerChunk:
			ss.fsExisting(func() { ss.handleUploadChunk(data) })
		}
	}
}

var inputMsgs = map[string]bool{
	"mm": true, "md": true, "mu": true, "click": true, "wh": true, "text": true,
	"key": true, "kd": true, "ku": true, "combo": true, "action": true, "privacy": true,
	"draw": true, "wake": true,
}

func (ss *session) handle(m *clientMsg) {
	if m.T != "ack" && m.T != "refresh" && m.T != "novideo" && m.T != "audio" { // those come from the viewer app, not its user
		ss.touch()
	}
	switch m.T {
	case "ack":
		if ss.inFlight.Add(-1) < 0 {
			ss.inFlight.Store(0)
		}
		select {
		case ss.ackCh <- struct{}{}:
		default:
		}
		return
	case "mon", "cfg":
		ss.mu.Lock()
		if m.T == "mon" {
			ss.settings.Monitor = m.I
		} else {
			if m.Quality != nil {
				ss.settings.Quality = clampInt(*m.Quality, 10, 95)
			}
			if m.FPS != nil {
				ss.settings.FPS = clampInt(*m.FPS, 1, 30)
			}
			if m.Scale != nil {
				ss.settings.Scale = clampF(*m.Scale, 0.25, 1)
			}
		}
		ss.mu.Unlock()
		select {
		case ss.reconfig <- struct{}{}:
		default:
		}
		return
	case "refresh":
		ss.forceKey.Store(true)
		return
	case "novideo": // the viewer got no picture from the video track
		ss.videoOff()
		return
	case "audio":
		ss.setAudio(m.On)
		return
	case "sysinfo":
		ss.sendJSON(map[string]any{"t": "sysinfo", "items": sysInfo()})
		return
	case "bye":
		ss.revokeGrant()
		ss.stop()
		return
	case "chat":
		text := []rune(m.Text)
		if len(text) > 0 {
			if len(text) > 4000 {
				text = text[:4000]
			}
			ss.srv.chat.add(ss.sid, ss.info.Name, "remote", string(text))
		}
		return
	case "switch":
		if fromIDRe.MatchString(m.ID) && supportCodeRe.MatchString(m.Code) {
			ss.offer.Store(&switchOffer{ID: m.ID, Code: m.Code})
		}
		return
	}

	p := ss.permissions()
	switch {
	case inputMsgs[m.T]:
		if p.Input {
			ss.handleInput(m)
		}
	case m.T == "clipget" || m.T == "clipset":
		if !p.Clipboard {
			ss.sendJSON(map[string]string{"t": "error", "msg": "clipboard access is not permitted"})
			return
		}
		ss.handleClipboard(m)
	case len(m.T) > 3 && m.T[:3] == "fs_":
		if !p.Files {
			ss.sendJSON(map[string]any{"t": "fs_err", "rid": m.Rid, "error": "file access is not permitted"})
			return
		}
		if err := ss.fsDo(func() { ss.handleFS(m) }); err != nil {
			ss.sendJSON(map[string]any{"t": "fs_err", "rid": m.Rid, "error": "file access is unavailable: " + err.Error()})
		}
	}
}

func (ss *session) handleClipboard(m *clientMsg) {
	if m.T == "clipget" {
		text, err := getClipboardText()
		if err != nil {
			ss.sendJSON(map[string]string{"t": "error", "msg": err.Error()})
			return
		}
		out := map[string]any{"t": "clip", "text": text}
		if text == "" && ss.permissions().Files {
			_ = ss.fsDo(func() { // the files are read as the signed-in user
				if items := ss.clipItems(); len(items) > 0 {
					out["files"] = items
				}
			})
		}
		ss.sendJSON(out)
		return
	}
	if err := setClipboardText(m.Text); err != nil {
		ss.sendJSON(map[string]string{"t": "error", "msg": err.Error()})
	}
}

func (ss *session) handleInput(m *clientMsg) {
	if promptDesktopActive() {
		return // the PC user is answering a MyDesk prompt: no remote input, no Ctrl+Alt+Del
	}
	if m.T == "action" && m.A == "cad" {
		ss.ctrlAltDel()
		return
	}
	if m.T == "action" && slices.Contains(powerKinds, m.A) {
		ss.powerPC(m.A)
		return
	}
	switch m.T {
	case "draw":
		ss.draw(m)
		return
	case "wake":
		ss.wake(m.MAC)
		return
	}
	if m.T == "privacy" {
		ss.setPrivacy(m.On)
		return
	}
	if m.T == "combo" {
		var ks []string
		if json.Unmarshal(m.K, &ks) == nil && isCtrlAltDel(ks) {
			ss.ctrlAltDel()
			return
		}
	}
	// In service mode injection must happen on a thread attached to the
	// current input desktop (sign-in screen, UAC prompt ...).
	onInputDesktop(func() { ss.injectInput(m) })
}

// isCtrlAltDel reports the Ctrl+Alt+Del combination, which SendInput cannot
// produce (Windows only accepts it as a secure attention sequence).
func isCtrlAltDel(keys []string) bool {
	if len(keys) != 3 {
		return false
	}
	seen := map[string]bool{}
	for _, k := range keys {
		seen[strings.ToLower(k)] = true
	}
	return seen["control"] && seen["alt"] && seen["delete"]
}

func (ss *session) ctrlAltDel() {
	if ss.srv.sas == nil {
		ss.sendJSON(map[string]string{"t": "error",
			"msg": "Ctrl+Alt+Del needs MyDesk installed as a service on this PC (mydesk.exe -service install)"})
		return
	}
	if err := ss.srv.sas(); err != nil {
		ss.sendJSON(map[string]string{"t": "error", "msg": "Ctrl+Alt+Del failed: " + err.Error()})
	}
}

func (ss *session) endPrivacy() {
	ss.pvMu.Lock()
	ss.pvEnded = true
	_ = setPrivacy(ss, false)
	ss.pvMu.Unlock()
}

// setPrivacy blacks out the PC's own screen and input for this session
// (privacy_windows.go). It ends with the session or with its input permission.
func (ss *session) setPrivacy(on bool) {
	ss.pvMu.Lock()
	defer ss.pvMu.Unlock()
	// Checked under pvMu: a message read just before the session ended, or
	// before the PC's user took input away, must not turn it back on.
	if on && (ss.pvEnded || !ss.permissions().Input) {
		ss.sendJSON(map[string]any{"t": "privacy", "on": false})
		return
	}
	if err := setPrivacy(ss, on); err != nil {
		ss.sendJSON(map[string]string{"t": "error", "msg": "Privacy mode: " + err.Error()})
		on = false
	} else {
		ss.srv.logf("privacy mode %s by %s", map[bool]string{true: "on", false: "off"}[on], ss.info.Name)
	}
	ss.sendJSON(map[string]any{"t": "privacy", "on": on})
}

var powerKinds = []string{"restart", "signout", "shutdown"}

// powerPC needs service mode: only the service is still there after a restart
// or sign-out, before anyone signs in. The hello offers it only then.
func (ss *session) powerPC(kind string) {
	if ss.srv.power == nil {
		ss.sendJSON(map[string]string{"t": "error", "msg": "This needs MyDesk's service mode on the PC"})
		return
	}
	ss.srv.logf("%s requested by %s (%s)", kind, ss.info.Name, ss.info.IP)
	if err := ss.srv.power(kind); err != nil {
		ss.sendJSON(map[string]string{"t": "error", "msg": "That failed: " + err.Error()})
	}
}

// draw puts a viewer's pointer strokes on this PC's screen.
func (ss *session) draw(m *clientMsg) {
	if m.Clear {
		drawExpire(ss)
		return
	}
	if len(m.P) == 0 || len(m.P) > 64 || m.C < 0 || m.C >= len(drawColors) {
		return
	}
	mon := ss.currentMon()
	pts := make([][2]int32, len(m.P))
	for i, p := range m.P {
		x, y := toScreen(mon, p[0], p[1])
		pts[i] = [2]int32{int32(x), int32(y)}
	}
	drawPoints(ss, m.C, m.New, pts)
}

func (ss *session) trackHeld(k any, down bool) {
	ss.heldMu.Lock()
	defer ss.heldMu.Unlock()
	if !down {
		delete(ss.held, k)
		return
	}
	if ss.held == nil {
		ss.held = map[any]bool{}
	}
	ss.held[k] = true
}

// releaseHeld lifts every key and mouse button the viewer left pressed, so a
// dropped session or removed Input permission can't leave Win or Ctrl stuck
// down for the person at the PC.
func (ss *session) releaseHeld() {
	ss.heldMu.Lock()
	held := ss.held
	ss.held = nil
	ss.heldMu.Unlock()
	if len(held) == 0 {
		return
	}
	onInputDesktop(func() {
		for k := range held {
			switch k := k.(type) {
			case keyCode:
				keyEvent(k, false)
			case int:
				mouseButton(k, false)
			}
		}
	})
}

func (ss *session) injectInput(m *clientMsg) {
	switch m.T {
	case "mm":
		mouseMoveTo(toScreen(ss.currentMon(), m.X, m.Y))
	case "md", "mu":
		ss.trackHeld(m.B, m.T == "md")
		mouseButton(m.B, m.T == "md")
	case "click":
		mouseMoveTo(toScreen(ss.currentMon(), m.X, m.Y))
		mouseClick(m.B, m.N)
	case "wh":
		mouseScroll(int(m.Dx), int(m.Dy))
	case "text":
		if len(m.S) <= 64<<10 {
			typeText(m.S)
		}
	case "key", "kd", "ku":
		var k string
		if json.Unmarshal(m.K, &k) != nil || k == "" {
			return
		}
		if m.T == "key" {
			pressKey(k)
		} else if kc, ok := resolveKey(k); ok {
			ss.trackHeld(kc, m.T == "kd")
			keyEvent(kc, m.T == "kd")
		}
	case "combo":
		var ks []string
		if json.Unmarshal(m.K, &ks) == nil && len(ks) > 0 && len(ks) <= 6 {
			keyCombo(ks)
		}
	case "action":
		switch m.A {
		case "lock":
			lockWorkstation()
		case "taskmgr":
			keyCombo([]string{"Control", "Shift", "Escape"})
		case "desktop":
			keyCombo([]string{"Meta", "d"})
		}
	}
}

// waitForSlot blocks until fewer than maxInFlight frames are unacknowledged.
// A lost ack must not stall the stream forever, so it gives up after a while.
func (ss *session) waitForSlot() bool {
	deadline := time.NewTimer(ackTimeout)
	defer deadline.Stop()
	for ss.inFlight.Load() >= maxInFlight {
		select {
		case <-ss.ctx.Done():
			return false
		case <-ss.ackCh:
		case <-deadline.C:
			ss.inFlight.Store(0)
			ss.forceKey.Store(true)
			return true
		}
	}
	return true
}

func (ss *session) captureLoop() {
	var (
		capt      *capturer
		enc       *encoder
		seq       uint32
		secure    bool
		prompting bool
		lastSec   time.Time
		failures  int

		vid videoState // WebRTC video track (video.go): H.264 instead of JPEG tiles
	)
	// Service mode: capture from whichever desktop has the input. The thread
	// stays locked so the desktop it is attached to stays with this loop.
	var desk *deskFollower
	if followInputDesktop {
		runtime.LockOSThread()
		desk = newDeskFollower()
		desk.sync()
		defer func() {
			if desk.release() {
				runtime.UnlockOSThread()
			} // else: the goroutine ends locked and Go discards the thread
		}()
	}
	defer func() {
		if capt != nil {
			capt.close()
		}
		if vid.enc != nil {
			vid.enc.Close()
		}
	}()

	// setup (re)creates the capturer. The viewer is told (hello) when asked
	// to or when the picture geometry changed.
	setup := func(announce bool) error {
		prevW, prevH := -1, -1
		if capt != nil {
			prevW, prevH = capt.outW, capt.outH
			capt.close()
			capt = nil
		}
		mons := listMonitors()
		if len(mons) == 0 {
			return errors.New("no monitors found")
		}
		ss.mu.Lock()
		if ss.settings.Monitor < 0 || ss.settings.Monitor >= len(mons) {
			ss.settings.Monitor = 0
		}
		st := ss.settings
		mon := mons[st.Monitor]
		ss.mon = mon
		ss.mu.Unlock()

		c, err := newCapturer(mon, st.Scale)
		if err != nil {
			return err
		}
		if capt == nil || c.method() != capt.method() {
			ss.srv.logf("capture: %s, %dx%d", c.method(), c.outW, c.outH)
		}
		capt = c
		if !announce && enc != nil && c.outW == prevW && c.outH == prevH {
			return nil // same picture size: keep the encoder, a key frame follows
		}
		enc = newEncoder(c.outW, c.outH)
		if vid.enc != nil {
			vid.enc.Close()
			vid.enc = nil
		}
		if ss.info.Video && !ss.noVideo.Load() {
			ve, err := newH264Encoder(c.outW, c.outH, st.FPS, videoStartBitrate)
			if err != nil {
				ss.srv.logf("video: %v; sending JPEG frames instead", err)
				ss.noVideo.Store(true)
			} else {
				vid = videoState{enc: ve, key: true, est: vid.est}
			}
		}
		p := ss.permissions()
		power := []string{}
		if ss.srv.power != nil {
			power = powerKinds
		}
		ss.sendJSON(map[string]any{
			"t": "hello", "host": ss.srv.deviceName(), "monitors": mons, "monitor": st.Monitor,
			"w": c.outW, "h": c.outH, "quality": st.Quality, "fps": st.FPS, "scale": st.Scale,
			"viewOnly": !p.Input, "perm": p, "video": vid.enc != nil, "clipfiles": true, "downloads": true, "switch": true, "audio": ss.info.Audio && !ss.srv.auth.config().NoAudio, "restart": ss.srv.power != nil, "power": power,
			"draw": true, "sysinfo": true, "wake": true, "macs": ownMACs(), "privacy": privacySupported(),
		})
		return nil
	}

	if err := setup(true); err != nil {
		ss.sendJSON(map[string]string{"t": "error", "msg": err.Error()})
		return
	}
	for ss.ctx.Err() == nil {
		select {
		case <-ss.reconfig:
			if err := setup(true); err != nil {
				ss.sendJSON(map[string]string{"t": "error", "msg": err.Error()})
				return
			}
		default:
		}
		ss.mu.Lock()
		st := ss.settings
		ss.mu.Unlock()
		frameGap := time.Second / time.Duration(st.FPS)
		start := time.Now()

		// The trust prompt's private desktop is never captured (nor followed).
		if p := promptDesktopActive(); p != prompting {
			prompting = p
			msg := ""
			if p {
				msg = promptPausedMsg
			}
			ss.sendJSON(map[string]string{"t": "status", "msg": msg})
			ss.forceKey.Store(true)
		}
		if prompting {
			sleepCtx(ss.ctx, 300*time.Millisecond)
			continue
		}

		if desk != nil {
			// follow the input desktop (Default <-> Winlogon) instead of pausing
			if start.Sub(lastSec) >= deskCheckGap {
				lastSec = start
				if name, changed := desk.sync(); changed {
					ss.srv.logf("input desktop is now %q", name)
					ss.forceKey.Store(true)
					if err := setup(false); err != nil {
						ss.srv.logf("capture on %q: %v", name, err)
					}
				}
			}
		} else if start.Sub(lastSec) >= secureCheckGap {
			lastSec = start
			now := secureDesktopActive()
			if now != secure {
				secure = now
				msg := ""
				if secure {
					msg = "Secure desktop (UAC / lock screen) is active - screen unavailable"
				}
				ss.sendJSON(map[string]string{"t": "status", "msg": msg})
				ss.forceKey.Store(true)
			}
		}
		if secure {
			sleepCtx(ss.ctx, 300*time.Millisecond)
			continue
		}
		if vid.enc == nil && !ss.waitForSlot() { // video has no acks: RTP is paced by the network estimate
			return
		}

		if capt == nil { // a previous re-setup failed; keep retrying
			if setup(true) != nil {
				sleepCtx(ss.ctx, time.Second)
				continue
			}
		}
		pix, err := capt.grab()
		if err != nil {
			failures++
			if failures%10 == 1 {
				ss.srv.logf("capture: %v", err)
			}
			sleepCtx(ss.ctx, 300*time.Millisecond)
			if failures%5 == 0 { // display mode may have changed
				_ = setup(true)
			}
			continue
		}
		failures = 0
		if vid.enc != nil {
			if !ss.sendVideo(enc, &vid, pix, capt.outW, capt.outH, st) {
				return
			}
			if d := frameGap - time.Since(start); d > 0 {
				sleepCtx(ss.ctx, d)
			}
			continue
		}
		rects, key := enc.diff(pix, ss.forceKey.Swap(false))
		if len(rects) > 0 {
			jpegs, err := encodeRects(pix, enc.w, rects, st.Quality)
			if err != nil {
				ss.srv.logf("encode: %v", err)
				continue
			}
			seq++
			frame := packFrame(seq, key, enc.w, enc.h, rects, jpegs)
			ss.inFlight.Add(1)
			wctx, cancel := context.WithTimeout(ss.ctx, 15*time.Second)
			err = ss.tr.SendFrame(wctx, frame)
			cancel()
			if err != nil {
				return
			}
		}
		if d := frameGap - time.Since(start); d > 0 {
			sleepCtx(ss.ctx, d)
		}
	}
}

// videoState is the capture loop's side of the video track.
type videoState struct {
	enc      *h264Encoder
	key      bool      // a key frame is due
	est      int       // bandwidth estimate, bits/s (0 = unknown)
	lastSent time.Time // last access unit sent
	fails    int       // encoder errors in a row
}

// sendVideo encodes and sends the screen when it changed, when a key frame
// is due, or as a heartbeat. False means the connection is gone.
func (ss *session) sendVideo(enc *encoder, v *videoState, pix []byte, w, h int, st streamSettings) bool {
	key, br := ss.tr.VideoFeedback()
	if br > 0 {
		v.est = br
	}
	v.key = v.key || key || ss.forceKey.Swap(false)
	rects, _ := enc.diff(pix, false) // only to see whether anything changed
	if len(rects) == 0 && !v.key && time.Since(v.lastSent) < videoHeartbeat {
		return true
	}
	target := videoTarget(videoBitrateCap(st.Quality, v.enc.W, v.enc.H, st.FPS), v.est)
	au, err := v.enc.Encode(pix, w, h, v.key, target)
	if err != nil {
		if v.fails++; v.fails == videoMaxFails {
			ss.srv.logf("video encode: %v; sending JPEG frames instead", err)
			ss.videoOff()
		}
		return true
	}
	v.fails = 0
	if len(au) == 0 {
		return true // the key frame, if due, stays due
	}
	if err := ss.tr.SendVideo(ss.ctx, au); err != nil {
		return false
	}
	v.key, v.lastSent = false, time.Now()
	return true
}

// videoOff switches the session to JPEG frames; the capture loop re-announces
// the stream (hello without video) on its next round.
func (ss *session) videoOff() {
	ss.noVideo.Store(true)
	select {
	case ss.reconfig <- struct{}{}:
	default:
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
