package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Service mode: the front's window reaches the helper, its bar sees the
// session, and the end of the front process ends the session for good.
func TestFrontEndEndsSessions(t *testing.T) {
	u := testUI(t)
	u.srv.managed = true
	ts := httptest.NewServer(nil)
	defer ts.Close()
	u.addr = ts.Listener.Addr().String()
	ts.Config.Handler = u.routes()

	f := newServiceFront()
	f.endpoint = func() (string, string, error) { return u.addr, u.token, nil }
	states := make(chan frontState, 16)
	f.onState = func(st frontState) { states <- st }
	next := func() frontState {
		t.Helper()
		select {
		case st := <-states:
			return st
		case <-time.After(5 * time.Second):
			t.Fatal("no state from the helper")
			return frontState{}
		}
	}
	page := func(method, path string) (int, string) {
		w := httptest.NewRecorder()
		f.handler().ServeHTTP(w, httptest.NewRequest(method, "http://wails.localhost"+path, nil))
		return w.Code, w.Body.String()
	}

	if _, body := page(http.MethodGet, "/"); !strings.Contains(body, "Connecting") {
		t.Error("the window must wait for the helper first")
	}
	ctx, killFront := context.WithCancel(context.Background())
	defer killFront()
	go f.link(ctx)
	if st := next(); st.ID != u.srv.p2pID || len(st.Sessions) != 0 {
		t.Fatalf("first state = %+v", st)
	}
	if code, body := page(http.MethodGet, "/ui/api/state"); code != http.StatusOK || !strings.Contains(body, u.srv.p2pID) {
		t.Errorf("state through the window: %d %.80s", code, body)
	}

	ended := make(chan struct{})
	ss := &session{srv: u.srv, sid: "s1", info: sessionInfo{Name: "Phone"}, perm: fullPerms, since: time.Now(), tr: tapTransport{json: make(chan map[string]any, 8)}}
	ss.ctx, ss.stop = context.WithCancel(context.Background())
	go func() { <-ss.ctx.Done(); close(ended) }()
	u.srv.addSession(ss)
	if st := next(); len(st.Sessions) != 1 || st.Sessions[0] != (frontSession{"s1", "Phone", true, false, st.Sessions[0].Since}) || st.Sessions[0].Since == 0 {
		t.Fatalf("state with a session = %+v", st)
	}

	killFront()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the session outlived the front process")
	}
	if !ss.byHost.Load() || !ss.normal.Load() {
		t.Error("the viewer could resume the session by itself")
	}
}

// End task closes MyDesk completely; a front that fails does not.
func TestEndTaskStopsTheService(t *testing.T) {
	if os.Getenv("MYDESK_FAIL") != "" {
		log.SetOutput(failLog{io.Discard})
		log.Print("goes on")
		log.Fatal("as Wails does")
	}
	u := testUI(t)
	u.srv.managed = true
	stopped := make(chan struct{}, 1)
	u.stopService = func() error { stopped <- struct{}{}; return nil }
	ts := httptest.NewServer(nil)
	defer ts.Close()
	u.addr = ts.Listener.Addr().String()
	ts.Config.Handler = u.routes()
	front := func(end func(*exec.Cmd)) bool {
		t.Helper()
		cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "PING.EXE"), "-n", "60", "127.0.0.1")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		ctx, drop := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/ui/api/front", nil)
		req.Header.Set("X-MyDesk-UI", u.token)
		req.Header.Set(frontPIDHeader, strconv.Itoa(cmd.Process.Pid))
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 200 {
			t.Fatal(resp, err)
		}
		end(cmd)
		cmd.Wait()
		drop()
		select {
		case <-stopped:
			return true
		case <-time.After(2 * time.Second):
			return false
		}
	}
	if !front(func(c *exec.Cmd) { c.Process.Kill() }) {
		t.Error("End task leaves the service running")
	}
	if front(func(c *exec.Cmd) { u.frontQuit.Store(true); c.Process.Kill() }) {
		t.Error("Quit stopped the service")
	}
	for code, want := range map[uint32]bool{0: true, 1: true, 2: false, exitFailed: false, 0x40010004: false, 0xC0000005: false, 0xFFFFFFFF: false} {
		if endTaskCode(code) != want {
			t.Errorf("exit code %#x: %v", code, !want)
		}
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestEndTaskStopsTheService$")
	cmd.Env = append(os.Environ(), "MYDESK_FAIL=1")
	if _ = cmd.Run(); cmd.ProcessState.ExitCode() != exitFailed {
		t.Errorf("log.Fatal exits with %d", cmd.ProcessState.ExitCode())
	}
}

// Closing the front on purpose answers only once the viewers were told:
// Exit stops the service right after.
func TestFrontQuitSaysGoodbye(t *testing.T) {
	u := testUI(t)
	msgs := make(chan map[string]any, 8)
	ss := &session{srv: u.srv, sid: "s1", since: time.Now(), tr: tapTransport{json: msgs}}
	ss.ctx, ss.stop = context.WithCancel(context.Background())
	u.srv.addSession(ss)
	go func() { <-ss.ctx.Done(); u.srv.removeSession(ss) }()
	w := httptest.NewRecorder()
	u.handleFrontQuit(w, httptest.NewRequest(http.MethodPost, "/ui/api/front/quit", nil))
	if w.Code != http.StatusOK || len(u.srv.listSessions()) != 0 {
		t.Fatalf("status %d, %d sessions left", w.Code, len(u.srv.listSessions()))
	}
	if m := <-msgs; m["t"] != "bye" {
		t.Errorf("the viewer got %v, not a goodbye", m)
	}
}

// The front comes back when it is missing, but not after the user closed it,
// until someone connects.
func TestKeepFront(t *testing.T) {
	u := testUI(t)
	u.srv.managed = true
	started := make(chan struct{}, 4)
	run := func() func() {
		ctx, cancel := context.WithCancel(context.Background())
		go u.keepFront(ctx, frontRestart, func() bool { return true }, func() error { started <- struct{}{}; return nil })
		return cancel
	}
	wait := func(want bool) {
		t.Helper()
		select {
		case <-started:
			if !want {
				t.Fatal("started, though the user closed it")
			}
		case <-time.After(1500 * time.Millisecond):
			if want {
				t.Fatal("not started")
			}
		}
	}
	stop := run()
	wait(true)
	stop()
	u.frontQuit.Store(true)
	stop = run()
	defer func() { stop() }()
	wait(false)
	u.srv.addSession(&session{srv: u.srv, sid: "s1"})
	wait(true)
}

// A front that can't start must not leave a session nobody can see, except
// at the sign-in screen.
func TestMissingFrontEndsSessions(t *testing.T) {
	u := testUI(t)
	u.srv.managed = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan struct{})
	ss := &session{srv: u.srv, sid: "s1", ctx: ctx, tr: tapTransport{json: make(chan map[string]any, 99)}, stop: sync.OnceFunc(func() { close(ended) })}
	u.srv.addSession(ss)
	var signedIn atomic.Bool
	go u.keepFront(ctx, 10*time.Millisecond, signedIn.Load, func() error { return errors.New("blocked") })
	select {
	case <-ended:
		t.Fatal("ended while nobody was signed in")
	case <-time.After(300 * time.Millisecond):
	}
	signedIn.Store(true)
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Fatal("the session goes on without anything on the screen")
	}
}

func TestBarTexts(t *testing.T) {
	for _, c := range []struct {
		list      []frontSession
		who, what string
	}{
		{nil, "", ""},
		{[]frontSession{{"1", "Phone", false, false, 0}}, "“Phone”", "Someone can see this PC"},
		{[]frontSession{{"1", "Phone", false, false, 9940}, {"2", "Laptop", true, false, 9000}}, "16 min, “Phone”, “Laptop”", "2 devices can control this PC"},
		{[]frontSession{{"2", "Laptop", true, true, 1000}}, "as administrator, 2 h 30 min, “Laptop”", "Someone can control this PC"},
	} {
		if what, who := barTexts(c.list, time.Unix(10000, 0)); who != c.who || what != c.what {
			t.Errorf("%v: %q %q", c.list, who, what)
		}
	}
}
