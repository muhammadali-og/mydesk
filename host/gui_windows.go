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
const guiEntryHTML = `<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=/app/"><title>MyDesk</title><body style="background:#0e1116">`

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

type guiApp struct {
	ui       *localUI
	ctx      context.Context // Wails context, set in OnStartup
	tray     *tray
	hidden   atomic.Bool
	quitting atomic.Bool
}

// show brings the window to the front (from the tray, a second launch, or an
// incoming request).
func (a *guiApp) show() {
	ctx := a.ctx
	if ctx == nil {
		return
	}
	a.hidden.Store(false)
	runtime.WindowShow(ctx)
	runtime.WindowUnminimise(ctx)
	if hwnd := findAppWindow(); hwnd != 0 {
		pTrSetForegroundWin.Call(hwnd)
	}
	// a request that arrives while another app has focus: flash to the front
	runtime.WindowSetAlwaysOnTop(ctx, true)
	runtime.WindowSetAlwaysOnTop(ctx, false)
}

func (a *guiApp) quit() {
	a.quitting.Store(true)
	if a.ctx != nil {
		runtime.Quit(a.ctx)
	}
}

// incoming is called by askUser (via localUI.ensureVisible) for each request.
func (a *guiApp) incoming(name, ip string) {
	if a.hidden.Load() {
		a.tray.Notify("MyDesk - incoming connection", name+" ("+ip+") wants to connect to this PC.")
	}
	a.show()
}

var pFindWindow = user32TR.NewProc("FindWindowW")

// findAppWindow locates the Wails window ("wailsWindow" class, title MyDesk).
func findAppWindow() uintptr {
	c, _ := syscall.UTF16PtrFromString("wailsWindow")
	t, _ := syscall.UTF16PtrFromString(windowTitle())
	h, _, _ := pFindWindow.Call(uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(t)))
	return h
}

// runGUI blocks until the user quits (tray menu). watch is the single-instance
// "show window" listener.
func runGUI(ctx context.Context, srv *server, ui *localUI, startHidden bool,
	watch func(context.Context, func()), logger *log.Logger) error {
	a := &guiApp{ui: ui}
	a.hidden.Store(startHidden)

	idText := formatID(srv.p2pID)
	a.tray = startTray(trayConfig{
		Tooltip: trayTooltip(idText, 0), ID: idText,
		Open: a.show, Quit: a.quit,
		AutostartGet: autostartEnabled, AutostartSet: setAutostart,
	})
	if a.tray == nil {
		logger.Printf("tray icon could not be created")
		if startHidden { // nothing would let the user reach the window
			startHidden = false
			a.hidden.Store(false)
		}
	}
	defer a.tray.Close()
	pctx, pcancel := context.WithCancel(ctx)
	defer pcancel()
	go func() { // tooltip: how many devices are connected right now
		last := -1
		for tk := time.NewTicker(2 * time.Second); ; <-tk.C {
			if n := len(srv.listSessions()); n != last {
				last = n
				a.tray.SetInfo(trayTooltip(idText, n), "")
			}
			select {
			case <-pctx.Done():
				return
			default:
			}
		}
	}()

	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if watch != nil {
		go watch(wctx, a.show)
	}

	cb := a.incoming
	ui.onIncoming.Store(&cb)
	defer ui.onIncoming.Store(nil)
	if profileName == "" { // a -profile test instance must not hand this PC's ID to the service
		quit := a.quit
		ui.onServiceOn.Store(&quit)
		defer ui.onServiceOn.Store(nil)
	}
	notify := func(title, text string) { a.tray.Notify(title, text) }
	srv.onConnect.Store(&notify)
	defer srv.onConnect.Store(nil)

	dataDir, _ := configDir()
	err := wails.Run(&wailsopts.App{
		// Testing only: with this env var set, Wails passes no browser args of
		// its own, so WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS (e.g. a DevTools
		// port for automated UI tests) takes effect.
		EnableFraudulentWebsiteDetection: os.Getenv("MYDESK_WEBVIEW_TEST") == "1",
		Title:                            windowTitle(),
		Width:                            1100,
		Height:                           720,
		MinWidth:                         800,
		MinHeight:                        560,
		StartHidden:                      startHidden,
		BackgroundColour:                 &wailsopts.RGBA{R: 14, G: 17, B: 22, A: 255},
		AssetServer:                      &assetserver.Options{Handler: wailsHandler(ui)},
		OnStartup:                        func(c context.Context) { a.ctx = c },
		OnBeforeClose: func(c context.Context) (prevent bool) {
			if a.quitting.Load() || a.tray == nil {
				return false // really close (Quit, or no tray to bring it back)
			}
			a.hidden.Store(true)
			runtime.WindowHide(c)
			return true
		},
		Windows: &windows.Options{
			Theme:               windows.Dark,
			WebviewUserDataPath: filepath.Join(dataDir, "webview"),
		},
	})
	return err
}

// guiError tells the user about a startup failure (the GUI exe has no console).
func guiError(msg string) {
	t, _ := syscall.UTF16PtrFromString("MyDesk")
	m, _ := syscall.UTF16PtrFromString(msg)
	pMessageBoxTimeoutW.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), 0x10|0x40000, 0, uintptr((30 * time.Second).Milliseconds()))
}
