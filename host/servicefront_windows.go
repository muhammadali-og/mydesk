package main

// The front of service mode: `mydesk.exe` run by the signed-in user while
// the service runs. It is the same window, tray icon and session bar as the
// desktop app, but the PC is hosted by the service: the window's API calls
// go to the desktop helper's control server, and one request to it stays
// open for the life of this process (front.go). End this process and every
// remote session ends, and the service with them.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// waitingHTML is shown until the service answers.
const waitingHTML = `<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="1;url=/"><title>MyDesk</title>` +
	waitStyle + `<body style="font:16px 'Segoe UI',sans-serif;display:grid;place-content:center;height:100vh;margin:0">Connecting to the MyDesk service…`

// serviceUI reads the helper's address and token from the file it publishes.
func serviceUI() (addr, token string, err error) {
	base, err := os.UserCacheDir() // %LOCALAPPDATA%
	if err != nil {
		return "", "", err
	}
	data, err := os.ReadFile(filepath.Join(base, "MyDesk", uiURLFile))
	if err != nil {
		return "", "", err
	}
	u, err := url.Parse(strings.TrimSpace(string(data)))
	if err != nil || u.Scheme != "http" || !strings.HasPrefix(u.Host, "127.0.0.1:") {
		return "", "", errors.New("unexpected control window address")
	}
	return u.Host, u.Query().Get("t"), nil
}

type serviceFront struct {
	endpoint func() (addr, token string, err error) // serviceUI (tests replace it)
	client   *http.Client
	linked   atomic.Bool
	sessions atomic.Int32
	onState  func(frontState)
	runAdmin func(args ...string) error // runs this program after a UAC prompt (tests replace it)
	back     func()                     // the window comes to the front again: Windows leaves it behind the others after its prompt
}

func newServiceFront() *serviceFront {
	return &serviceFront{endpoint: serviceUI, client: &http.Client{}, onState: func(frontState) {}, back: func() {}, runAdmin: func(args ...string) error {
		dir, err := installDir() // not this exe: a portable copy is in a folder other programs can write to
		if err != nil {
			return err
		}
		return runElevated(findAppWindow(), filepath.Join(dir, "mydesk.exe"), args...)
	}}
}

// elevate has an administrator apply a settings change, and the helper load it.
func (f *serviceFront) elevate(p *machinePatch) error {
	path, sum, err := p.write("")
	if path != "" {
		defer os.Remove(path)
	}
	if err != nil {
		return err
	}
	err = f.runAdmin("-machine", "-apply", path, "-apply-sum", sum)
	f.back()
	if errors.Is(err, errUACDeclined) {
		return errors.New("Nothing was changed: Windows did not get administrator approval.")
	} else if err != nil {
		return errors.New("Nothing was changed: the settings could not be saved.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if resp, err := f.request(ctx, http.MethodGet, "/ui/api/state?fresh=1"); err == nil {
		resp.Body.Close()
	}
	return nil
}

func (f *serviceFront) deviceName() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var st struct{ Name string }
	if resp, err := f.request(ctx, http.MethodGet, "/ui/api/state"); err == nil {
		_ = json.NewDecoder(resp.Body).Decode(&st)
		resp.Body.Close()
	}
	if st.Name == "" {
		st.Name, _ = os.Hostname()
	}
	return st.Name
}

func (f *serviceFront) request(ctx context.Context, method, path string) (*http.Response, error) {
	addr, token, err := f.endpoint()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+path, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-MyDesk-UI", token)
	req.Header.Set(frontPIDHeader, strconv.Itoa(os.Getpid()))
	resp, err := f.client.Do(req)
	if err == nil && resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		err = errors.New(resp.Status)
	}
	return resp, err
}

func (f *serviceFront) post(path string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if resp, err := f.request(ctx, http.MethodPost, path); err == nil {
		resp.Body.Close()
	}
}

// link holds the presence request open and reports each state until it breaks.
func (f *serviceFront) link(ctx context.Context) {
	resp, err := f.request(ctx, http.MethodGet, "/ui/api/front")
	if err != nil {
		return
	}
	defer resp.Body.Close()
	defer func() {
		f.linked.Store(false)
		f.sessions.Store(0)
		f.onState(frontState{}) // the helper is gone, and with it its sessions
	}()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var st frontState
		if json.Unmarshal(sc.Bytes(), &st) != nil {
			return
		}
		f.linked.Store(true)
		f.sessions.Store(int32(len(st.Sessions)))
		f.onState(st)
	}
}

// handler serves the window: the app from this exe, its API from the helper.
func (f *serviceFront) handler() http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			addr, token, _ := f.endpoint()
			r.SetURL(&url.URL{Scheme: "http", Host: addr})
			r.Out.Host = addr
			r.Out.Header.Set("X-MyDesk-UI", token) // replaces anything the page sent
			r.Out.Header.Set(frontHeader, "1")
			r.Out.Header.Set(autostartHeader, strconv.FormatBool(autostartEnabled())) // a user's setting: the helper can't read it
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeErr(w, http.StatusBadGateway, errServiceUnreachable.Error())
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}
	keys := &localUI{} // the keyboard hook must live in the process that owns the window
	mux := http.NewServeMux()
	mux.Handle("GET /app/", appHandler())
	mux.HandleFunc("POST /ui/api/keycapture", keys.handleKeyCapture)
	(&localClip{}).routes(mux, func(h http.HandlerFunc) http.HandlerFunc { return h })
	mux.HandleFunc("/ui/api/clip/", http.NotFound)
	mux.HandleFunc("POST /ui/api/autostart", func(w http.ResponseWriter, r *http.Request) {
		serveAutostart(w, r)
		syncServiceStart()
	})
	(&machineSettings{direct: proxy, elevate: f.elevate, name: f.deviceName, inUse: func() bool { return f.sessions.Load() > 0 }}).routes(mux)
	mux.Handle("/ui/api/", proxy)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		page := waitingHTML
		if f.linked.Load() {
			page = guiEntryHTML
		}
		_, _ = io.WriteString(w, page)
	})
	return mux
}

// runServiceFront blocks until the user quits or the service goes away.
func runServiceFront(ctx context.Context, startHidden bool, watch func(context.Context, func()), logger *log.Logger) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dropPatches(os.TempDir())
	f := newServiceFront()
	a := newGUI(guiConfig{
		Handler: f.handler(), StartHidden: startHidden, Watch: watch, Logger: logger,
		Exit:       turnServiceOff,
		BeforeQuit: func() { f.post("/ui/api/front/quit") },
		EndSessions: func(sids []string) {
			for _, sid := range sids {
				f.post("/ui/api/sessions/" + url.PathEscape(sid) + "/disconnect")
			}
		},
	})
	go func() {
		for ; ctx.Err() == nil; sleepCtx(ctx, 3*time.Second) { // it may be switched in Windows' list too
			syncServiceStart()
		}
	}()
	f.back = a.show
	f.onState = func(st frontState) { a.setSessions(formatID(st.ID), st.Sessions) }
	go func() {
		for gone := 0; ctx.Err() == nil; sleepCtx(ctx, time.Second) {
			f.link(ctx)
			if serviceRunning() {
				gone = 0
			} else if gone++; gone >= 3 { // service mode was switched off, or an update replaces the program
				logger.Printf("the MyDesk service is gone; closing its window")
				a.quit()
				return
			}
		}
	}()
	return a.run(ctx)
}

// openServiceUI shows the front's window, starting the front if needed.
func openServiceUI() error { return startApp() }
