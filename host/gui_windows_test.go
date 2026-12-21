package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testUI(t *testing.T) *localUI {
	t.Helper()
	srv := testServer()
	ident, err := newIdentity()
	if err != nil {
		t.Fatal(err)
	}
	srv.ident = ident
	srv.p2pID = deriveID(ident.spki)
	return &localUI{srv: srv, addr: "127.0.0.1:47823", token: "test-token-0123456789"}
}

func TestWailsHandlerInjectsTokenAndHost(t *testing.T) {
	u := testUI(t)
	h := wailsHandler(u)

	// no token, Wails' own host: still allowed (the wrapper adds both)
	r := httptest.NewRequest(http.MethodGet, "http://wails.localhost/ui/api/state", nil)
	r.Host = "wails.localhost"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("state via wails handler: %d %s", w.Code, w.Body.String())
	}
	var st map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st["id"] != u.srv.p2pID {
		t.Errorf("state id = %v, want %v", st["id"], u.srv.p2pID)
	}
	if _, ok := st["platform"].(map[string]any); !ok {
		t.Errorf("state has no platform object: %v", st["platform"])
	}

	// a token supplied by the page is replaced, not trusted
	r = httptest.NewRequest(http.MethodGet, "http://wails.localhost/ui/api/state", nil)
	r.Header.Set("X-MyDesk-UI", "attacker-guess")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("state with a bogus page token: %d", w.Code)
	}

	// "/" lands in the app
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://wails.localhost/", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/app/") {
		t.Errorf("entry page: %d %q", w.Code, w.Body.String())
	}
}

func TestNormalListenerStillRejectsForeignHostAndMissingToken(t *testing.T) {
	u := testUI(t)
	ts := httptest.NewServer(u.routes())
	defer ts.Close()

	do := func(host, token string) int {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/ui/api/state", nil)
		req.Host = host
		if token != "" {
			req.Header.Set("X-MyDesk-UI", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := do("evil.example", u.token); c != http.StatusForbidden {
		t.Errorf("foreign Host with valid token: %d, want 403", c)
	}
	if c := do("wails.localhost", u.token); c != http.StatusForbidden {
		t.Errorf("wails Host on the loopback listener: %d, want 403", c)
	}
	if c := do(u.addr, ""); c != http.StatusUnauthorized {
		t.Errorf("no token: %d, want 401", c)
	}
	if c := do(u.addr, u.token); c != http.StatusOK {
		t.Errorf("good request: %d, want 200", c)
	}
}

func TestEnsureVisibleUsesDesktopHook(t *testing.T) {
	u := testUI(t)
	type call struct{ name, ip string }
	got := make(chan call, 1)
	f := func(name, ip string) { got <- call{name, ip} }
	u.onIncoming.Store(&f)
	u.srv.asks.mu.Lock()
	u.srv.asks.pending = map[string]*pendingAsk{"r1": {rid: "r1", name: "Laptop", ip: "10.0.0.5", expires: time.Now().Add(time.Minute)}}
	u.srv.asks.mu.Unlock()
	if !u.ensureVisible(time.Second) {
		t.Fatal("ensureVisible = false with a desktop window")
	}
	select {
	case c := <-got:
		if c.name != "Laptop" || c.ip != "10.0.0.5" {
			t.Errorf("hook got %+v", c)
		}
	default:
		t.Error("hook not called")
	}
}

func TestGuiMode(t *testing.T) {
	cases := []struct {
		headless, bg, min bool
		nflag, narg       int
		want              bool
	}{
		{false, false, false, 0, 0, true},
		{false, false, true, 1, 0, true},
		{false, false, false, 1, 0, false}, // some other flag (e.g. -port)
		{true, false, false, 1, 0, false},
		{false, true, false, 1, 0, false},
		{false, false, false, 0, 1, false}, // stray argument
		{false, false, true, 2, 0, false},
	}
	for i, c := range cases {
		if got := guiMode(c.headless, c.bg, c.min, c.nflag, c.narg); got != c.want {
			t.Errorf("case %d: guiMode = %v, want %v", i, got, c.want)
		}
	}
}

func TestTrayTooltip(t *testing.T) {
	for _, c := range []struct {
		id   string
		n    int
		want string
	}{
		{"", 0, "MyDesk"},
		{"123 456 7890", 0, "MyDesk - 123 456 7890"},
		{"123 456 7890", 1, "MyDesk - 123 456 7890\n1 device connected"},
		{"", 3, "MyDesk\n3 devices connected"},
	} {
		if got := trayTooltip(c.id, c.n); got != c.want {
			t.Errorf("trayTooltip(%q,%d) = %q, want %q", c.id, c.n, got, c.want)
		}
	}
}
