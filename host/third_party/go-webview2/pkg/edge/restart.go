//go:build windows

package edge

// MyDesk patch: the window survives the end of the browser engine behind it.
// The engine runs in processes of its own. They can end while MyDesk runs (too
// little memory, an update of WebView2, a program that ends them), and they may
// still be ending when the app is opened again right after it was closed. Both
// used to end MyDesk, and with it every remote session.

import (
	"log"
	"time"

	"golang.org/x/sys/windows"
)

const (
	restartWait  = 300 * time.Millisecond
	restartTries = 30               // engine start, one after the other: 9 s
	restartSlow  = 10 * time.Second // between tries after that, once it has run: the sessions go on without a window
	restartTimer = 0x4D44

	restartsMax = 5 // in restartsIn; then slowly
	restartsIn  = 2 * time.Minute
)

var (
	user32Restart = windows.NewLazySystemDLL("user32.dll")
	pSetTimer     = user32Restart.NewProc("SetTimer")
	pKillTimer    = user32Restart.NewProc("KillTimer")
)

type webFilter struct {
	uri string
	ctx COREWEBVIEW2_WEB_RESOURCE_CONTEXT
}

// restartGuard says whether one more restart is reasonable.
type restartGuard []time.Time

func (g *restartGuard) allow(now time.Time) bool {
	recent := (*g)[:0]
	for _, t := range *g {
		if now.Sub(t) < restartsIn {
			recent = append(recent, t)
		}
	}
	*g = recent
	if len(recent) >= restartsMax {
		return false
	}
	*g = append(*g, now)
	return true
}

// later runs f on the window's thread, outside of the engine's callbacks.
func (e *Chromium) later(wait time.Duration, f func()) {
	e.pending = f
	if e.timerProc == 0 {
		e.timerProc = windows.NewCallback(func(hwnd, _, id, _ uintptr) uintptr {
			pKillTimer.Call(hwnd, id)
			if f := e.pending; f != nil && !e.shuttingDown {
				e.pending = nil
				f()
			}
			return 0
		})
	}
	pSetTimer.Call(e.hwnd, restartTimer, uintptr(wait.Milliseconds()), e.timerProc)
}

// recovers handles a failed process and reports whether it did.
func (e *Chromium) recovers(kind COREWEBVIEW2_PROCESS_FAILED_KIND) bool {
	switch kind {
	case COREWEBVIEW2_PROCESS_FAILED_KIND_BROWSER_PROCESS_EXITED:
		if !e.launched {
			return false
		}
		log.Printf("[WebView2] the browser engine ended; starting it again")
		e.tries = 0
		e.later(e.restartPause(), e.startEngine)
		return true
	case COREWEBVIEW2_PROCESS_FAILED_KIND_RENDER_PROCESS_EXITED:
		if !e.launched {
			return false
		}
		log.Printf("[WebView2] the page's process ended; loading the page again")
		e.later(e.restartPause(), func() { e.Navigate(e.startURL) })
		return true
	}
	return false
}

func (e *Chromium) startEngine() {
	if err := e.createEnvironment(); err != nil && !e.retry("start", err) {
		e.fatal(err)
	}
}

// retry tries to start the engine once more, unless it has been tried enough.
func (e *Chromium) retry(what string, err error) bool {
	wait := restartWait
	if e.tries++; e.tries > restartTries {
		if !e.launched {
			return false
		}
		wait = restartSlow
	}
	log.Printf("[WebView2] %s failed (try %d): %v", what, e.tries, err)
	e.later(wait, e.startEngine)
	return true
}

func (e *Chromium) restartPause() time.Duration {
	if e.restarts.allow(time.Now()) {
		return restartWait
	}
	return restartSlow
}

// restore gives a new engine what Wails set up on the first one
// (setupChromium, with the options in MyDesk's gui_windows.go).
func (e *Chromium) restore() {
	e.Init(externalScript)
	if s, err := e.webview.GetSettings(); err == nil {
		_ = s.PutAreDefaultContextMenusEnabled(false)
		_ = s.PutAreDevToolsEnabled(false)
		_ = s.PutIsZoomControlEnabled(false)
		_ = s.PutIsStatusBarEnabled(false)
		_ = s.PutAreBrowserAcceleratorKeysEnabled(false)
	}
	_ = e.PutIsSwipeNavigationEnabled(false)
	for _, f := range e.filters {
		if err := e.webview.AddWebResourceRequestedFilter(f.uri, f.ctx); err != nil {
			log.Printf("[WebView2] filter: %v", err)
		}
	}
	e.Resize()
	_ = e.Show()
	e.Navigate(e.startURL)
}
