package main

// The desktop app window: Wails v2 (WebView2) showing the embedded web app
// from the local control server, plus tray and close-to-tray behaviour.
//
// How the page gets its UI: Wails serves everything through an in-process
// http.Handler (no network port). That handler forwards to the loopback UI
// mux, rewriting the Host header to the UI address and adding the per-run
// X-MyDesk-UI token. Requests through Wails' asset server can only come from
// this window, never from web pages, so the token never reaches page code.
// Start page: http://wails.localhost/ -> /app/ (a secure context).

import (
	"context"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v2"
	wailsopts "github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
	"github.com/wailsapp/wails/v2/pkg/runtime"
	"golang.org/x/sys/windows/registry"
)

// guiMode reports whether this launch is the plain desktop app: no flags, or
// only --minimized. Any other flag keeps the classic console behaviour.
func guiMode(headless, background, minimized bool, nflag, narg int) bool {
	if headless || background || narg > 0 {
		return false
	}
	want := 0
	if minimized {
		want = 1
	}
	return nflag == want
}

// guiEntryHTML is what "/" returns: the app lives under /app/.
const guiEntryHTML = `<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=/app/"><title>MyDesk</title>` + waitStyle

// waitStyle: the colours of the app while its page is not there yet.
const waitStyle = `<style>body{background:#e1e6e3;color:#17201c}@media(prefers-color-scheme:dark){body{background:#101513;color:#eef2ef}}</style>`

// wailsHandler wraps the local UI for Wails' asset server (see file comment).
func wailsHandler(u *localUI) http.Handler {
	inner := u.routes()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(guiEntryHTML))
			return
		}
		r2 := r.Clone(r.Context())
		r2.Host = u.addr
		r2.Header.Set("X-MyDesk-UI", u.token) // replaces anything the page sent
		inner.ServeHTTP(w, r2)
	})
}

// appHandler serves the embedded web app under /app/.
func appHandler() http.Handler {
	sub, _ := fs.Sub(webappFS, "webapp")
	files := http.StripPrefix("/app/", http.FileServerFS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", appCSP)
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}

// windowAPI adds what only the window itself can do to the page's API.
func (a *guiApp) windowAPI(h http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", h)
	mux.HandleFunc("POST /ui/api/window/fullscreen", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ On bool }
		c := a.ctx.Load()
		if decodeBody(r, &body) != nil || c == nil {
			writeErr(w, http.StatusBadRequest, "bad request")
			return
		}
		if body.On { // the page's own full screen ends at the window's frame
			runtime.WindowFullscreen(*c)
		} else {
			runtime.WindowUnfullscreen(*c)
			if hwnd := findAppWindow(); hwnd != 0 { // a maximized window gets its frame back after its last WM_SIZE: the page kept the full screen's height
				pTrPostMessage.Call(hwnd, wmSize, 0, 0) // Wails measures the window itself
			}
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /ui/api/window/look", func(w http.ResponseWriter, r *http.Request) { // the title bar goes with the page
		var body struct{ Look string }
		c := a.ctx.Load()
		if decodeBody(r, &body) != nil || c == nil {
			writeErr(w, http.StatusBadRequest, "bad request")
			return
		}
		switch body.Look {
		case "day":
			runtime.WindowSetLightTheme(*c)
		case "night":
			runtime.WindowSetDarkTheme(*c)
		default:
			runtime.WindowSetSystemDefaultTheme(*c)
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /ui/api/window/exit", func(w http.ResponseWriter, r *http.Request) { // the page asked first
		if err := a.exit(); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	return mux
}

// guiConfig is what differs between the desktop app (which hosts this PC
// itself) and the front of service mode (servicefront_windows.go).
type guiConfig struct {
	Handler     http.Handler // the window's pages and API
	ID          string       // "1 234 567 890"; "" = not known yet
	StartHidden bool
	BeforeQuit  func()              // the user chose Exit; may be nil
	Exit        func() error        // service mode: stop the service for good; nil = quitting already ends everything
	EndSessions func(sids []string) // the session bar's Disconnect
	Watch       func(context.Context, func())
	Logger      *log.Logger
}

type guiApp struct {
	cfg      guiConfig
	ctx      atomic.Pointer[context.Context] // Wails context, set in OnStartup
	tray     *tray
	bar      *sessionBar
	hidden   atomic.Bool
	quitting atomic.Bool
	leaving  atomic.Bool   // exit has begun
	hinted   atomic.Bool   // told the user that X only hides the window
	sessions atomic.Int32  // connected devices
	wake     chan struct{} // open the window, or quit before it was ever opened
	lastTip  string
}

// openAgain: start MyDesk again once this process is done.
var openAgain atomic.Bool

// show brings the window to the front (from the tray, the bar, a second
// launch, or an incoming request).
func (a *guiApp) show() {
	a.hidden.Store(false)
	c := a.ctx.Load()
	if c == nil { // started in the tray: the window doesn't exist yet
		a.wakeUp()
		return
	}
	ctx := *c
	runtime.WindowShow(ctx)
	runtime.WindowUnminimise(ctx)
	if hwnd := findAppWindow(); hwnd != 0 {
		pTrSetForegroundWin.Call(hwnd)
	}
	// a request that arrives while another app has focus: flash to the front
	runtime.WindowSetAlwaysOnTop(ctx, true)
	runtime.WindowSetAlwaysOnTop(ctx, false)
}

func (a *guiApp) wakeUp() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *guiApp) quit() {
	a.quitting.Store(true)
	if c := a.ctx.Load(); c != nil {
		runtime.Quit(*c)
	} else {
		a.wakeUp()
	}
}

// exit ends MyDesk so that nobody can connect until a person opens it again.
func (a *guiApp) exit() error {
	a.leaving.Store(true)
	if a.cfg.BeforeQuit != nil {
		a.cfg.BeforeQuit()
	}
	if a.cfg.Exit != nil {
		if err := a.cfg.Exit(); err != nil {
			a.leaving.Store(false)
			if openAgain.Swap(false) {
				a.show()
			}
			return err
		}
	}
	a.quit()
	return nil
}

func (a *guiApp) exitFromTray() {
	asks := a.cfg.Exit != nil || a.sessions.Load() > 0 // else opening it again undoes everything
	if asks && confirmBox("Exit MyDesk?", a.exitText(), exitAskTime) != askYes {
		return
	}
	if err := a.exit(); err != nil {
		messageBox("MyDesk", err.Error())
	}
}

const exitAskTime = 2 * time.Minute

func (a *guiApp) exitText() string {
	s := "Nobody can connect to this PC, trusted devices neither, until MyDesk is opened here again."
	if autostartEnabled() {
		s += "\n\nStart with Windows is on, so MyDesk also starts the next time you sign in."
	}
	if a.sessions.Load() > 0 {
		s += "\n\nA device is connected right now. It is disconnected and can't come back by itself."
	}
	return s
}

// incoming is called by askUser (via localUI.ensureVisible) for each request.
func (a *guiApp) incoming(name, ip string) {
	if a.hidden.Load() {
		a.tray.Notify("MyDesk - incoming connection", name+" ("+ip+") wants to connect to this PC.")
	}
	a.show()
}

// setSessions updates the bar and the tray's hover text. One caller.
func (a *guiApp) setSessions(id string, list []frontSession) {
	a.bar.Set(list)
	a.sessions.Store(int32(len(list)))
	if tip := trayTooltip(id, len(list)); tip != a.lastTip {
		a.lastTip = tip
		a.tray.SetInfo(tip, id)
	}
}

var pFindWindow = user32TR.NewProc("FindWindowW")

// findAppWindow locates the Wails window ("wailsWindow" class, title MyDesk).
func findAppWindow() uintptr {
	c, _ := syscall.UTF16PtrFromString("wailsWindow")
	t, _ := syscall.UTF16PtrFromString(windowTitle())
	h, _, _ := pFindWindow.Call(uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(t)))
	return h
}

// newGUI creates the tray icon and the session bar; run then shows the window.
func newGUI(cfg guiConfig) *guiApp {
	a := &guiApp{cfg: cfg, wake: make(chan struct{}, 1)}
	a.tray = startTray(trayConfig{
		Tooltip: trayTooltip(cfg.ID, 0), ID: cfg.ID,
		Open: a.show, Exit: a.exitFromTray,
		AutostartGet: autostartEnabled, AutostartSet: setAutostart,
	})
	if a.tray == nil {
		cfg.Logger.Printf("tray icon could not be created")
		a.cfg.StartHidden = false // nothing would let the user reach the window
	}
	a.hidden.Store(a.cfg.StartHidden)
	if a.bar = startSessionBar(a.show, cfg.EndSessions); a.bar == nil {
		cfg.Logger.Printf("session bar could not be created")
	}
	return a
}

// run blocks until the user quits (tray menu).
func (a *guiApp) run(ctx context.Context) error {
	defer a.tray.Close()
	defer a.bar.Close()
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if a.cfg.Watch != nil {
		go a.cfg.Watch(wctx, func() {
			if a.leaving.Load() || a.quitting.Load() { // opened again while this one still says goodbye
				openAgain.Store(true)
				return
			}
			a.show()
		})
	}
	if a.cfg.StartHidden { // only the tray icon until the window is wanted: saves a whole browser engine
		select {
		case <-a.wake:
		case <-ctx.Done():
			return nil
		}
	}
	if a.quitting.Load() {
		return nil
	}
	dataDir, _ := configDir()
	return wails.Run(&wailsopts.App{
		// Testing only: with this env var set, Wails passes no browser args of
		// its own, so WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS (e.g. a DevTools
		// port for automated UI tests) takes effect.
		EnableFraudulentWebsiteDetection: os.Getenv("MYDESK_WEBVIEW_TEST") == "1",
		Title:                            windowTitle(),
		Width:                            1100,
		Height:                           720,
		MinWidth:                         800,
		MinHeight:                        560,
		BackgroundColour:                 windowColour(),
		AssetServer:                      &assetserver.Options{Handler: a.windowAPI(a.cfg.Handler)},
		OnStartup: func(c context.Context) {
			a.ctx.Store(&c)
			if a.quitting.Load() {
				runtime.Quit(c)
			}
		},
		OnBeforeClose: func(c context.Context) (prevent bool) {
			if a.quitting.Load() || a.tray == nil {
				return false // really close (Quit, or no tray to bring it back)
			}
			a.hidden.Store(true)
			runtime.WindowHide(c)
			if a.hinted.CompareAndSwap(false, true) {
				a.tray.Notify("MyDesk is still running", "This PC can still be reached. To stop that, right-click the MyDesk icon and choose Exit MyDesk.")
			}
			return true
		},
		Windows: &windows.Options{
			Theme:               windows.SystemDefault,
			WebviewUserDataPath: filepath.Join(dataDir, "webview"),
		},
	})
}

// windowColour is the colour of the empty window, so that it does not flash: light or dark as Windows is set for apps.
func windowColour() *wailsopts.RGBA {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err == nil {
		defer k.Close()
		if light, _, err := k.GetIntegerValue("AppsUseLightTheme"); err == nil && light == 0 {
			return &wailsopts.RGBA{R: 0x10, G: 0x15, B: 0x13, A: 255}
		}
	}
	return &wailsopts.RGBA{R: 0xe1, G: 0xe6, B: 0xe3, A: 255}
}

// runGUI is the desktop app: this process hosts the PC and shows its window.
func runGUI(ctx context.Context, srv *server, ui *localUI, startHidden bool,
	watch func(context.Context, func()), logger *log.Logger) error {
	idText := formatID(srv.p2pID)
	a := newGUI(guiConfig{
		Handler: wailsHandler(ui), ID: idText, StartHidden: startHidden, Watch: watch, Logger: logger,
		BeforeQuit: func() {
			srv.endAllSessions("MyDesk was closed on this PC")
			srv.waitNoSessions(goodbyeWait)
		},
		EndSessions: func(sids []string) {
			for _, sid := range sids {
				if ss := srv.findSession(sid); ss != nil {
					ss.disconnectByHost()
				}
			}
		},
	})
	pctx, pcancel := context.WithCancel(ctx)
	defer pcancel()
	go func() {
		for pctx.Err() == nil {
			a.setSessions(idText, srv.frontState().Sessions)
			sleepCtx(pctx, frontPoll)
		}
	}()

	cb := a.incoming
	ui.onIncoming.Store(&cb)
	defer ui.onIncoming.Store(nil)
	if profileName == "" { // a -profile test instance must not hand this PC's ID to the service
		quit := a.quit
		ui.onServiceOn.Store(&quit)
		defer ui.onServiceOn.Store(nil)
		if limitedAdmin() { // else another account approves, which can't read this PC's key: a new ID, out of the viewer's reach
			f := ui.elevateFor(a.show, quit)
			srv.elevate.Store(&f)
		}
	}
	notify := func(title, text string) { a.tray.Notify(title, text) }
	srv.onConnect.Store(&notify)
	defer srv.onConnect.Store(nil)
	return a.run(ctx)
}

// guiError tells the user about a startup failure (the GUI exe has no console).
func guiError(msg string) {
	t, _ := syscall.UTF16PtrFromString("MyDesk")
	m, _ := syscall.UTF16PtrFromString(msg)
	pMessageBoxTimeoutW.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), 0x10|0x40000, 0, uintptr((30 * time.Second).Milliseconds()))
}
