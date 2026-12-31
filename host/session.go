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
	"strconv"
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
	Admin     bool `json:"admin"` // Windows' administrator prompts and programs run as administrator (admin_windows.go)
}

var (
	// fullPerms leaves Admin out: that takes a yes of its own (unattendedPerms, grantAdmin).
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
	Ch      string          `json:"ch"` // kd: the character typed, if it isn't k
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
	Sub  string `json:"sub"`  // folder below dir: "Photos/2026"
	More bool   `json:"more"` // clipboard: more files of the same group follow
	// pointer strokes, wake
	P     [][2]float64 `json:"p"`
	C     int          `json:"c"`
	New   bool         `json:"new"`
	W     int          `json:"w"` // res
	H     int          `json:"h"`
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
	High  bool        `json:"high,omitempty"`  // ... whose viewer decodes H.264 High profile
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

	adminWait atomic.Bool  // the PC user is being asked for it: nothing else is said about it
	adminSaid atomic.Int64 // when the viewer was last told that something needs it, Unix ms

	inFlight atomic.Int32
	ackCh    chan struct{}
	reconfig chan struct{}
	forceKey atomic.Bool
	stat     atomic.Bool          // the viewer wants linkStat
	fine     atomic.Pointer[bool] // extra-sharp text on or off (fine.go); each message starts it afresh
	cursor   atomic.Int32         // the viewer shows the pointer itself; goes up each time it asks for the shape
	movedTo  atomic.Int64         // where the viewer last put the pointer: x<<32 | y
	movedAt  atomic.Int64         // ... and when, Unix ms
	pressed  mousePress           // the last one; only for the goroutine that reads the messages
	noVideo  atomic.Bool          // the viewer can't show the video track, or the encoder failed: JPEG frames
	normal   atomic.Bool          // ended on purpose (bye, host user): the resume ticket dies with it
	byHost   atomic.Bool          // ended by the person at the PC
	active   atomic.Int64         // unix time of the viewer's last activity (idle timeout)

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
	ss.fsMu.Lock()
	if ss.fsClosed {
		ss.fsMu.Unlock()
		return errFSClosed
	}
	if ss.srv.userFS == nil {
		ss.fsMu.Unlock()
		fn()
		return nil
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
			ss.dropFiles()
		}
		return
	}
	w.do(ss.dropFiles)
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
		ss.settings.FPS = 60 // a video frame costs little; unchanged screens are skipped anyway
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
	go ss.watchClip()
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
	read := make(chan struct{})
	go func() {
		defer close(read)
		ss.readLoop()
	}()
	ss.captureLoop()
	cancel()
	select { // what is cleaned up next must not be used again by a late message
	case <-read:
	case <-time.After(5 * time.Second):
	}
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
	p.Admin = p.Admin && p.Input && s.adminPC
	return p
}

// unattendedPerms is what a sign-in with nobody at the PC gets.
func (s *server) unattendedPerms() perms {
	p := fullPerms
	p.Admin = s.adminPC && !s.auth.config().NoUnattendedAdmin
	return p
}

// covers reports whether p grants nothing beyond a.
func (a perms) covers(p perms) bool {
	return (a.Input || !p.Input) && (a.Clipboard || !p.Clipboard) && (a.Files || !p.Files) && (a.Admin || !p.Admin)
}

// setPerm is called from the local control window. With onlyReduce it
// refuses (false) to grant anything not granted already. Administrator
// access it only ever takes away: a viewer could click that window (grantAdmin).
func (ss *session) setPerm(p perms, onlyReduce bool) bool {
	ss.mu.Lock()
	p.Admin = p.Admin && ss.perm.Admin && p.Input
	if ss.frozen || (onlyReduce && !ss.perm.covers(p)) {
		ss.mu.Unlock()
		return false
	}
	lostClip, lostAdmin := ss.perm.Clipboard && !p.Clipboard, ss.perm.Admin && !p.Admin
	ss.perm = p
	ss.mu.Unlock()
	if !p.Input || lostAdmin {
		ss.releaseHeld()
	}
	if !p.Input {
		ss.pvMu.Lock()
		_ = setPrivacy(ss, false)
		unfitScreen(ss)
		ss.pvMu.Unlock()
		ss.sendJSON(map[string]any{"t": "privacy", "on": false})
		ss.sendJSON(map[string]any{"t": "res", "on": false})
	}
	if !p.Files || lostClip { // a clipboard transfer may be running
		ss.fsExisting(ss.dropFiles) // stop running downloads, delete partial uploads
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
	"draw": true, "wake": true, "res": true,
}

func (ss *session) handle(m *clientMsg) {
	if m.T != "ack" && m.T != "refresh" && m.T != "novideo" && m.T != "audio" && m.T != "cursor" && m.T != "stat" && m.T != "fine" && m.T != "cfg" && m.T != "res" { // those come from the viewer app, not its user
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
				ss.settings.FPS = clampInt(*m.FPS, 1, 60)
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
	case "cursor": // the viewer shows the pointer itself (cursor_windows.go)
		ss.cursor.Add(1)
		return
	case "fine":
		ss.fine.Store(&m.On)
		return
	case "stat":
		ss.stat.Store(true)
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
	case m.T == "askadmin":
		if err := ss.askAdmin(); err != nil {
			ss.adminSay(err.Error())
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
		if clipConcealed() {
			ss.sendJSON(map[string]any{"t": "clip", "text": "", "hidden": true})
			return
		}
		ss.answerClip()
		return
	}
	if err := ss.ownClip(func() error { return setClipboardText(m.Text) }); err != nil {
		ss.sendJSON(map[string]string{"t": "error", "msg": err.Error()})
	}
}

func (ss *session) handleInput(m *clientMsg) {
	if promptDesktopActive() {
		if m.T == "res" {
			ss.fitScreen(0, 0) // the viewer's button must show what is true
		}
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
	case "res":
		ss.fitScreen(m.W, m.H)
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
	refused := false
	isPress := m.T == "md" || m.T == "click"
	if isPress {
		ss.keepApart(m)
		if ss.ctx.Err() != nil || !ss.permissions().Input { // ended or taken away while it waited
			return
		}
	}
	onInputDesktop(func() { refused = ss.injectInput(m) })
	if isPress {
		ss.pressed.at = time.Now()
	}
	if refused { // told from here: every session's input waits for that thread
		ss.adminRefused()
	}
}

type mousePress struct {
	at      time.Time
	b, x, y int
}

// keepApart waits until Windows can't take a click of its own (m.New) for the
// second half of a double-click: it goes by when presses arrive, and after a
// stall of the connection several clicks arrive at once.
func (ss *session) keepApart(m *clientMsg) {
	to := ss.movedTo.Load()
	p := mousePress{b: m.B, x: int(int32(to >> 32)), y: int(int32(to))}
	if m.T == "click" {
		p.x, p.y = toScreen(ss.currentMon(), m.X, m.Y)
	}
	last := ss.pressed
	ss.pressed = p
	limit, w, h := doubleClick()
	if !m.New || last.b != p.b || 2*max(p.x-last.x, last.x-p.x) > w || 2*max(p.y-last.y, last.y-p.y) > h {
		return
	}
	select {
	case <-ss.ctx.Done():
	case <-time.After(time.Until(last.at.Add(limit + 20*time.Millisecond))): // Windows' clock steps by 16 ms
	}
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
	if p := ss.permissions(); ss.srv.adminPC && !p.Admin && !signInScreen() {
		ss.adminRefused() // while someone is signed in it opens a screen this viewer could not leave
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
	unfitScreen(ss)
	ss.pvMu.Unlock()
}

// fitScreen changes the resolution of the monitor being looked at to suit a
// window of w x h pixels (screenfit_windows.go); 0 undoes it. Like privacy, it
// ends with the session or with its input permission.
func (ss *session) fitScreen(w, h int) {
	ss.pvMu.Lock()
	defer ss.pvMu.Unlock()
	if w <= 0 || h <= 0 || ss.pvEnded || !ss.permissions().Input {
		unfitScreen(ss)
		ss.sendJSON(map[string]any{"t": "res", "on": false})
		return
	}
	rw, rh, err := fitScreen(ss, ss.currentMon(), w, h)
	if err != nil {
		unfitScreen(ss)
		ss.sendJSON(map[string]string{"t": "error", "msg": "Match my window: " + err.Error()})
		ss.sendJSON(map[string]any{"t": "res", "on": false})
		return
	}
	ss.srv.logf("screen set to %dx%d for %s", rw, rh, ss.info.Name)
	ss.sendJSON(map[string]any{"t": "res", "on": true, "w": rw, "h": rh})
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
		ss.sendJSON(map[string]string{"t": "error", "msg": "For this, the PC needs Administrator chosen in MyDesk's Settings"})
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

func (ss *session) isHeld(k any) bool {
	ss.heldMu.Lock()
	defer ss.heldMu.Unlock()
	return ss.held[k]
}

// typedAs is the character to type instead of pressing its key, because the key
// would give another one here: on the numpad nobody holds Shift for *, Caps Lock
// may differ, or this keyboard doesn't have the character. Empty: press the key.
func (ss *session) typedAs(k, ch string) string {
	if ch == "" {
		ch = k
	}
	r := []rune(ch)
	if len(r) != 1 || r[0] == ' ' || pressGives(r[0], ss.isHeld(namedKeys["shift"])) {
		return ""
	}
	for _, mod := range []string{"control", "alt", "altgraph", "meta"} {
		if ss.isHeld(namedKeys[mod]) {
			return "" // a shortcut
		}
	}
	return ch
}

func (ss *session) movePointer(fx, fy float64) {
	x, y := toScreen(ss.currentMon(), fx, fy)
	ss.movedTo.Store(int64(x)<<32 | int64(uint32(int32(y))))
	ss.movedAt.Store(time.Now().UnixMilli())
	moveMouse(x, y)
}

// injectInput does what the message says; refused: something in it needs
// administrator access. That is looked at again before each press, as windows
// come and go. A release is let through only for what was pressed.
func (ss *session) injectInput(m *clientMsg) (refused bool) {
	guarded := func() bool { return ss.srv.adminPC && !ss.permissions().Admin }
	ok := func(at pressAt) bool {
		if ss.permissions().Admin || !adminBlocked(at) && (ss.srv.adminPC || at != atMouse || !adminBlocked(atKeys)) {
			return true // without service mode Windows also stops clicks elsewhere while such a window is in front
		}
		refused = true
		return !ss.srv.adminPC // Windows refuses it by itself: the viewer is only told why
	}
	looked := false
	typing := func() bool {
		if looked && !ss.srv.adminPC {
			return true // one look per message is enough to tell why
		}
		looked = true
		return ok(atKeys)
	}
	switch m.T {
	case "mm":
		if !guarded() || !adminBlocked(atMove) {
			ss.movePointer(m.X, m.Y)
		}
	case "md":
		if ok(atMouse) {
			ss.trackHeld(m.B, true)
			mouseButton(m.B, true)
		}
	case "mu":
		if !guarded() || ss.isHeld(m.B) {
			ss.trackHeld(m.B, false)
			mouseButton(m.B, false)
		}
	case "click":
		if ok(atMove) {
			ss.movePointer(m.X, m.Y)
			mouseClick(m.B, m.N, func() bool { return ok(atMouse) })
		}
	case "wh":
		if ok(atWheel) {
			mouseScroll(int(m.Dx), int(m.Dy))
		}
	case "text":
		if len(m.S) <= 64<<10 {
			typeText(m.S, typing)
		}
	case "key", "kd", "ku":
		var k string
		if json.Unmarshal(m.K, &k) != nil || k == "" {
			return false
		}
		if m.T == "key" {
			pressKey(k, typing) // a viewer can put a whole text in k
		} else if s := ss.typedAs(k, m.Ch); m.T == "kd" && s != "" {
			typeText(s, typing)
		} else if kc, known := resolveKey(k); known {
			down := m.T == "kd"
			if down && ok(atKeys) || !down && (!guarded() || ss.isHeld(kc)) {
				ss.trackHeld(kc, down)
				keyEvent(kc, down)
			}
		}
	case "combo":
		var ks []string
		if json.Unmarshal(m.K, &ks) == nil && len(ks) > 0 && len(ks) <= 6 && ok(atKeys) {
			keyCombo(ks)
		}
	case "action":
		switch m.A {
		case "lock":
			lockWorkstation()
		case "taskmgr", "desktop": // Windows takes these, not the window in front; Win+D is the way out from behind one
			if !ok(atMove) {
				return refused
			}
			if m.A == "desktop" {
				keyCombo([]string{"Meta", "d"})
			} else {
				keyCombo([]string{"Control", "Shift", "Escape"})
			}
		}
	}
	return refused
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

const noScreenMsg = "This PC has no active screen, so there is no picture. Open its lid, or switch on or plug in a monitor."

func (ss *session) captureLoop() {
	var (
		capt      *capturer
		enc       *encoder
		seq       uint32
		secure    bool
		prompting bool
		lastSec   time.Time
		failures  int

		feed      cursorFeed
		feedAsked int32

		fine      *fineLayer
		fineAsked *bool

		vid videoState // WebRTC video track (video.go): H.264 instead of JPEG tiles

		pace        pacer
		lastPresent time.Duration
		lastMethod  string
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

	if ss.info.Video { // Windows otherwise wakes sleepers only every 15.6 ms: too coarse for 60 fps
		pTimeBeginPeriod.Call(1)
		defer pTimeEndPeriod.Call(1)
		raisePriority()
	}

	var screens []Monitor // as announced to the viewer
	lastScreens := time.Now()

	// setup (re)creates the capturer. The viewer is told (hello) when asked
	// to or when the picture geometry changed.
	setup := func(announce bool) error {
		prevW, prevH := -1, -1
		var prevMon Monitor
		if capt != nil {
			prevW, prevH, prevMon = capt.outW, capt.outH, capt.mon
			capt.close()
			capt = nil
		}
		mons := listMonitors()
		if len(mons) == 0 {
			return errors.New(noScreenMsg)
		}
		announce = announce || !slices.Equal(mons, screens)
		screens = mons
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
		capt = c
		if !announce && enc != nil && c.outW == prevW && c.outH == prevH {
			return nil // same picture size: keep the encoder, a key frame follows
		}
		enc = newEncoder(c.outW, c.outH)
		// Another quality, or the same request again: a new encoder would stop
		// the picture for half a second.
		same := vid.enc != nil && !ss.noVideo.Load() && (vid.fps == st.FPS || vid.enc.QP) && c.outW == prevW && c.outH == prevH && mon == prevMon
		if vid.enc != nil && !same {
			vid.enc.Close()
			vid.enc = nil
			vid.stat.heldFrom = time.Time{} // nothing waits for the link any more
		}
		if same { // the next picture is taken as a whole anyway; what is finer now is sharpened at rest
			vid.fps = st.FPS
			if vid.enc.QP {
				vid.qp.rough = float64(c.outW * c.outH)
			} else {
				vid.settle = videoSettle
			}
		} else if ss.info.Video && !ss.noVideo.Load() {
			var g *gpuDev
			if c.dd != nil {
				g = c.dd.g
			}
			ve, err := newH264Encoder(c.outW, c.outH, st.FPS, videoStartBitrate, ss.info.High, g)
			if err != nil {
				ss.srv.logf("video: %v; sending JPEG frames instead", err)
				ss.noVideo.Store(true)
			} else {
				via := "Windows' software encoder"
				if ve.HW {
					via = "graphics chip"
				}
				if ve.gpu != nil {
					via = ve.gpu.g.name
				}
				if ve.QP {
					via += ", constant quality"
				} else {
					via += ", constant bitrate"
				}
				if ve.gpu != nil { // while the viewer draws the pointer itself
					via += ", no copies"
				}
				ss.srv.logf("video: H.264 %dx%d, %s", ve.W, ve.H, via)
				vid = videoState{enc: ve, via: via, fps: st.FPS, key: true, est: vid.est, stat: vid.stat, results: make(chan videoResult, 4)}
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
			"viewOnly": !p.Input, "perm": p, "video": vid.enc != nil, "clipfiles": true, "clipfolders": true, "clipnews": true, "downloads": true, "sidebuttons": true, "switch": true, "audio": ss.info.Audio && !ss.srv.auth.config().NoAudio, "restart": ss.srv.power != nil, "power": power,
			"cursor": true, "draw": true, "sysinfo": true, "wake": true, "macs": ownMACs(), "privacy": privacySupported(),
			"fit": true, "res": canFitScreen(mon), "stat": true, "fine": vid.enc != nil,
			"admin": ss.srv.adminPC, "elevate": ss.srv.elevator() != nil,
		})
		return nil
	}

	blank := false // no screen at all: lid closed, monitor unplugged or, for some, switched off
	noScreen := func(on bool) {
		if on != blank {
			blank = on
			msg := ""
			if on {
				msg = noScreenMsg
			}
			ss.sendJSON(map[string]string{"t": "status", "msg": msg})
		}
	}
	for len(listMonitors()) == 0 {
		noScreen(true)
		if sleepCtx(ss.ctx, time.Second); ss.ctx.Err() != nil {
			return
		}
	}
	noScreen(false)
	if err := setup(true); err != nil {
		ss.sendJSON(map[string]string{"t": "error", "msg": err.Error()})
		return
	}
	for ss.ctx.Err() == nil {
		select {
		case <-ss.reconfig:
			if err := setup(true); err != nil {
				ss.srv.logf("capture: %v", err) // tried again below
			}
		default:
		}
		ss.mu.Lock()
		st := ss.settings
		ss.mu.Unlock()
		if ss.stat.Load() {
			fps := st.FPS
			if !vid.fastEnough(fps) {
				fps = videoSoftFPS
			}
			if m := vid.stat.report(time.Now(), vid.est, fps, vid.enc != nil && vid.enc.HW, vid.via); m != nil {
				ss.sendJSON(m)
			}
		}
		frameGap := time.Second / time.Duration(st.FPS)
		start := time.Now()

		// The trust prompt's private desktop is never captured (nor followed).
		if p := promptDesktopActive(); p != prompting {
			prompting, blank = p, false // this text takes the place of noScreen's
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
				secure, blank = now, false
				msg := ""
				if secure {
					msg = "Secure desktop (UAC / lock screen) is active - screen unavailable"
				}
				ss.sendJSON(map[string]string{"t": "status", "msg": msg})
				if secure && !ss.adminWait.Load() && ss.srv.elevator() != nil && ss.permissions().Input {
					ss.adminSay("The lock screen or one of Windows' own prompts is open there. MyDesk can only show and control those with administrator access.")
				}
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

		if start.Sub(lastScreens) >= time.Second { // another resolution, a screen added or removed
			lastScreens = start
			now := listMonitors()
			noScreen(len(now) == 0)
			if len(now) > 0 && !slices.Equal(now, screens) {
				ss.srv.logf("the screens changed: %+v", now)
				ss.forceKey.Store(true)
				_ = setup(true)
			}
		}
		if capt == nil { // a previous re-setup failed; keep retrying
			if setup(true) != nil {
				sleepCtx(ss.ctx, time.Second)
				continue
			}
		}
		wait := time.Duration(0)
		if vid.enc != nil {
			wait = vid.wait()
			if fine != nil && len(fine.due(start, 1)) > 0 {
				wait = min(wait, 10*time.Millisecond) // more text to sharpen, as soon as the last tiles have arrived
			}
		}
		asked := ss.cursor.Load()
		if asked != feedAsked {
			feedAsked, feed = asked, cursorFeed{shapes: map[uint32]bool{}}
		}
		capt.hideCursor(asked > 0)
		capt.gpu = nil
		if vid.enc != nil && vid.enc.gpu != nil {
			capt.gpu = vid.enc.gpu.g
		}
		pix, changed, err := capt.next(wait)
		if asked > 0 {
			feed.send(ss, capt.mon, capt.pointerDrawn())
		}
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
		if m := capt.method() + ", " + strconv.Itoa(capt.outW) + "x" + strconv.Itoa(capt.outH); m != lastMethod {
			ss.srv.logf("capture: %s", m)
			lastMethod = m
		}
		if capt.dd != nil {
			vid.stat.want += capt.dd.shown
			capt.dd.shown = 0
		}
		if vid.enc != nil {
			var rects []rect
			switch {
			case !changed:
			case capt.onGPU:
				rects = capt.rects()
				enc.prev = nil // the CPU has no picture to compare the next one with
			default:
				rects, _ = enc.diff(pix, false)
			}
			if !ss.sendVideo(&vid, capt, pix, rects, st) {
				return
			}
			if p := ss.fine.Load(); p != fineAsked || (fine != nil && (fine.w != capt.outW || fine.h != capt.outH)) {
				if fine != nil { // a tile may still be on its way
					ss.sendJSON(map[string]any{"t": "fine", "clear": [][4]int{{0, 0, fine.w, fine.h}}})
				}
				fineAsked, fine = p, nil
				if p != nil && *p {
					fine = newFineLayer(capt.outW, capt.outH, time.Now())
					ss.inFlight.Store(0)
				}
			}
			if fine != nil && !ss.sendFine(fine, &vid, capt, rects) {
				return
			}
			gap := frameGap
			if !vid.fastEnough(st.FPS) {
				gap = time.Second / videoSoftFPS
			}
			if d := capt.dd; changed && d != nil && d.tick > 0 && d.present != lastPresent {
				lastPresent = d.present
				if d := pace.next(d.present, d.tick, gap) - screenClock(); d > 0 {
					sleepCtx(ss.ctx, min(d, gap))
				}
			} else if d := gap*8/10 - time.Since(start); changed && capt.dd != nil && d > 0 {
				sleepCtx(ss.ctx, d)
			} else if d := gap - time.Since(start); capt.dd == nil && d > 0 {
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
			vid.stat.fresh++
			if capt.dd == nil {
				vid.stat.want++
			}
			vid.stat.sent++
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
	fps      int       // it was opened for
	via      string    // what it is, for the log and the viewer
	key      bool      // a key frame is due
	dirty    bool      // the screen changed since the last frame went to the encoder
	area     float64   // ... by this many pixels
	qp       qpControl // encoders that take a QP
	settle   int       // the others: frames still to send of a screen that stopped moving, they sharpen it
	est      int       // bandwidth estimate, bits/s (0 = unknown)
	lastSent time.Time
	lastKey  time.Time
	calm     time.Time // few frames until then
	fails    int       // encoder errors in a row
	queue    backlog
	stat     linkStat
	results  chan videoResult // from the encoder's goroutine
}

type videoResult struct {
	size    int
	key     bool
	took    time.Duration // encoding
	area    float64       // pixels that had changed
	qp      int
	err     error // encoding
	sendErr error // the connection is gone
}

const (
	videoSettle    = 10
	videoSettleGap = 40 * time.Millisecond
	videoSoftFPS   = 30 // the software encoder would take a whole CPU core at 60
	videoKeyGap    = 300 * time.Millisecond

	// A busy viewer needs a moment to set its decoder up for a new picture size.
	// Browsers queue only 8 frames meanwhile, then throw them all away and ask
	// for another key frame: at 60 fps that went on for seconds.
	videoCalm    = 600 * time.Millisecond
	videoCalmGap = 100 * time.Millisecond
)

// wait is how long the capture may wait for the screen to change.
func (v *videoState) wait() time.Duration {
	if v.dirty || v.key { // held back by the link
		return 5 * time.Millisecond
	}
	if v.settle > 0 {
		return videoSettleGap
	}
	if v.qp.rough > 0 {
		return qpRest / 4
	}
	return 100 * time.Millisecond
}

func (v *videoState) fastEnough(fps int) bool { return fps <= videoSoftFPS || v.enc == nil || v.enc.HW }

// sendVideo encodes and sends the screen when it changed (rects), when a key frame
// is due, a few more times once it stopped changing, or as a heartbeat; but
// only when the link has room. False means the connection is gone.
func (ss *session) sendVideo(v *videoState, capt *capturer, pix []byte, rects []rect, st streamSettings) bool {
	now := time.Now()
	w, h := capt.outW, capt.outH
	for more := true; more; {
		select {
		case r := <-v.results:
			switch {
			case r.sendErr != nil:
				return false
			case r.err != nil:
				if !ss.videoFailed(v, r.err, w, h, st) {
					return true
				}
			default:
				v.fails = 0
				v.queue.add(r.size)
				v.stat.took += r.took
				if r.size > 0 {
					v.stat.sent++
					v.qp.sent(float64(r.size*8), r.area, r.qp)
				}
				v.key = v.key || (r.key && r.size == 0) // the encoder still needed input: the key frame stays due
			}
		default:
			more = false
		}
	}
	if capt.onGPU && v.enc.gpu == nil { // the encoder was just replaced: the next picture is on the CPU
		return true
	}
	key, br := ss.tr.VideoFeedback()
	if br > 0 {
		v.est = br
	}
	// The viewer repeats its request until the key frame has arrived.
	v.key = v.key || ss.forceKey.Swap(false) || (key && now.Sub(v.lastKey) > videoKeyGap)
	if len(rects) > 0 {
		v.dirty = true
		v.stat.fresh++
		if capt.dd == nil {
			v.stat.want++
		}
	}
	for _, r := range rects {
		v.area += float64(r.W * r.H)
	}
	still := now.Sub(v.lastSent)
	sharpen := v.qp.rough > 0 && now.Sub(v.qp.moved) > qpRest
	if !v.dirty && !v.key && !sharpen && still < videoHeartbeat && (v.settle == 0 || still < videoSettleGap*8/10) {
		return true
	}
	if !v.key && still < videoCalmGap && now.Before(v.calm) {
		return true
	}
	ready := v.queue.ready(now, v.est)
	v.stat.hold(now, !ready)
	if !ready {
		return true
	}
	whole := float64(w * h)
	area := min(v.area, whole)
	if v.key { // everything is coded anew: past changes say nothing about its size
		area = whole
		v.qp.density, v.qp.rough, v.qp.moved = 0, 0, time.Time{} // it may take its time, or it blurs everything
	}
	link := v.est
	if link <= 0 {
		link = videoStartBitrate
	}
	var qp int
	switch {
	case !v.enc.QP:
	case v.dirty || v.key:
		qp = v.qp.move(now, st.Quality, link, st.FPS, area)
	default:
		qp, _ = v.qp.sharpen(st.Quality, link, whole)
	}
	again := !v.dirty && !v.key // the picture the encoder has
	var err error
	if again {
		pix = nil
	} else if capt.onGPU {
		tex, sw, sh := capt.dd.picture(w, h)
		err = v.enc.load(tex, sw, sh, w, h)
	}
	if err != nil {
		ss.videoFailed(v, err, w, h, st)
		return true
	}
	target := videoTarget(videoBitrateCap(st.Quality, v.enc.W, v.enc.H, st.FPS), v.est)
	isKey := v.key
	results := v.results
	err = v.enc.Start(pix, w, h, isKey, target, qp, func(au []byte, err error) {
		r := videoResult{size: len(au), key: isKey, took: time.Since(now), err: err, area: area, qp: qp}
		if again {
			r.area = 0 // says nothing about changes
		}
		if err == nil && len(au) > 0 {
			r.sendErr = ss.tr.SendVideo(ss.ctx, au)
		}
		select {
		case results <- r:
		default: // nobody reads any more
		}
	})
	if err != nil {
		ss.videoFailed(v, err, w, h, st)
		return true
	}
	if v.dirty && !v.enc.QP {
		v.settle = videoSettle
	} else if v.settle > 0 {
		v.settle--
	}
	if isKey {
		if now.Sub(v.lastKey) < 2*time.Second || v.lastKey.IsZero() { // asked again, or a new size
			v.calm = now.Add(videoCalm)
		}
		v.lastKey = now
	}
	v.key, v.dirty, v.area, v.lastSent = false, false, 0, now
	return true
}

// videoFailed handles an encoder error: a graphics chip that fails gets its
// pictures from the CPU, then it is replaced by the software encoder, which
// may fail a few times before the session goes back to JPEG frames. False
// means v is no longer usable in this round.
func (ss *session) videoFailed(v *videoState, err error, w, h int, st streamSettings) bool {
	v.key = true
	if v.enc.HW {
		if v.enc.gpu != nil {
			noGPUH264()
			ss.srv.logf("video encode without copies: %v; copying the pictures", err)
		} else {
			noHardwareH264()
			ss.srv.logf("video encode on the graphics chip: %v; using the software encoder", err)
		}
		v.enc.Close()
		if e, err2 := newH264Encoder(w, h, st.FPS, videoStartBitrate, ss.info.High, nil); err2 == nil {
			v.enc, v.results = e, make(chan videoResult, 4)
			return true
		} else {
			err = err2
			v.fails = videoMaxFails - 1
		}
	}
	if v.fails++; v.fails == videoMaxFails {
		ss.srv.logf("video encode: %v; sending JPEG frames instead", err)
		ss.videoOff()
		return false
	}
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
