//go:build e2e && windows

// End-to-end test against the real desktop: go test -tags e2e -run E2E -v
// It briefly moves the mouse and uses the clipboard (both are restored).
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image/jpeg"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestE2E(t *testing.T) {
	setDPIAware()
	cfg := &Config{}
	if err := cfg.setPassword("e2e-password"); err != nil {
		t.Fatal(err)
	}
	srv := newServer(newAuthManager(cfg), options{}, log.New(os.Stderr, "[srv] ", 0))
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	cl := &http.Client{Jar: jar}
	post := func(path, body string, hdr bool) *http.Response {
		req, _ := http.NewRequest("POST", ts.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if hdr {
			req.Header.Set("X-MyDesk", "1")
		}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// --- auth ---
	if r, _ := cl.Get(ts.URL + "/api/me"); r.StatusCode != 401 {
		t.Fatalf("/api/me before login = %d", r.StatusCode)
	}
	if r := post("/api/login", `{"password":"e2e-password"}`, false); r.StatusCode != 403 {
		t.Fatalf("login without CSRF header = %d, want 403", r.StatusCode)
	}
	if r := post("/api/login", `{"password":"nope"}`, true); r.StatusCode != 401 {
		t.Fatalf("bad password = %d", r.StatusCode)
	}
	if r := post("/api/login", `{"password":"e2e-password"}`, true); r.StatusCode != 200 {
		t.Fatalf("login = %d", r.StatusCode)
	}
	if r, _ := cl.Get(ts.URL + "/api/me"); r.StatusCode != 200 {
		t.Fatalf("/api/me after login = %d", r.StatusCode)
	}
	if r, _ := cl.Get(ts.URL + "/"); r.StatusCode != 200 || r.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("index = %d", r.StatusCode)
	}

	// --- files ---
	dir := t.TempDir()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "..\\evil:name.txt")
	fw.Write([]byte("hello from phone"))
	mw.Close()
	req, _ := http.NewRequest("POST", ts.URL+"/api/upload?dir="+url.QueryEscape(dir), &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-MyDesk", "1")
	r, err := cl.Do(req)
	if err != nil || r.StatusCode != 200 {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("upload = %v %s", err, b)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 || strings.ContainsAny(ents[0].Name(), `:\`) {
		t.Fatalf("upload landed wrong: %v", ents)
	}
	saved := filepath.Join(dir, ents[0].Name())
	r, _ = cl.Get(ts.URL + "/api/download?path=" + url.QueryEscape(saved))
	if b, _ := io.ReadAll(r.Body); string(b) != "hello from phone" {
		t.Fatalf("download got %q", b)
	}
	r, _ = cl.Get(ts.URL + "/api/files?path=" + url.QueryEscape(dir))
	var listing fileListing
	json.NewDecoder(r.Body).Decode(&listing)
	if len(listing.Entries) != 1 || listing.Parent == nil {
		t.Fatalf("listing = %+v", listing)
	}
	r, _ = cl.Get(ts.URL + "/api/files")
	json.NewDecoder(r.Body).Decode(&listing)
	if len(listing.Entries) == 0 {
		t.Fatal("no drives listed")
	}

	// --- websocket: cross-origin must be refused ---
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	u, _ := url.Parse(ts.URL)
	hdr := http.Header{"Cookie": {cookieHeader(jar, u)}}
	if _, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{
		"Cookie": hdr["Cookie"], "Origin": {"https://evil.example"}}}); err == nil {
		t.Fatal("cross-origin websocket accepted")
	}
	if _, _, err := websocket.Dial(ctx, wsURL, nil); err == nil {
		t.Fatal("websocket without cookie accepted")
	}
	ws, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	ws.SetReadLimit(64 << 20)

	// hello
	_, data, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var hello struct {
		T        string
		W, H     int
		Monitors []Monitor
	}
	json.Unmarshal(data, &hello)
	if hello.T != "hello" || hello.W == 0 || len(hello.Monitors) == 0 {
		t.Fatalf("hello = %s", data)
	}
	t.Logf("hello: %dx%d, %d monitor(s)", hello.W, hello.H, len(hello.Monitors))

	// first frame must be a full keyframe made of valid JPEGs
	typ, data, err := ws.Read(ctx)
	if err != nil || typ != websocket.MessageBinary {
		t.Fatalf("frame: %v %v", typ, err)
	}
	seq, area := checkFrame(t, data, hello.W, hello.H)
	if area != hello.W*hello.H {
		t.Fatalf("keyframe area %d != %d", area, hello.W*hello.H)
	}
	t.Logf("keyframe: %d bytes", len(data))
	send := func(v any) {
		b, _ := json.Marshal(v)
		if err := ws.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	send(map[string]any{"t": "ack", "seq": seq})

	// mouse move maps normalized coords onto the monitor
	ox, oy := cursorPos()
	defer mouseMoveTo(ox, oy)
	m := hello.Monitors[0]
	send(map[string]any{"t": "mm", "x": 0.25, "y": 0.5})
	time.Sleep(300 * time.Millisecond)
	wx, wy := toScreen(m, 0.25, 0.5)
	if x, y := cursorPos(); abs(x-wx) > 1 || abs(y-wy) > 1 {
		t.Fatalf("cursor at %d,%d want %d,%d", x, y, wx, wy)
	}

	// clipboard round trip (restore user's clipboard afterwards)
	orig, _ := getClipboardText()
	defer setClipboardText(orig)
	send(map[string]any{"t": "clipset", "text": "MyDesk clipboard ✓ 123"})
	time.Sleep(200 * time.Millisecond)
	send(map[string]any{"t": "clipget"})
	got := ""
	deadline := time.Now().Add(5 * time.Second)
	frames := 0
	for got == "" && time.Now().Before(deadline) {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if typ == websocket.MessageBinary {
			s, _ := checkFrame(t, data, hello.W, hello.H)
			frames++
			send(map[string]any{"t": "ack", "seq": s})
			continue
		}
		var msg struct{ T, Text string }
		json.Unmarshal(data, &msg)
		if msg.T == "clip" {
			got = msg.Text
		}
	}
	if got != "MyDesk clipboard ✓ 123" {
		t.Fatalf("clipboard round trip got %q", got)
	}
	t.Logf("cursor move produced %d delta frame(s)", frames)

	// settings change -> new hello with scaled size
	send(map[string]any{"t": "cfg", "scale": 0.5, "quality": 40, "fps": 10})
	for {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if typ == websocket.MessageBinary {
			s, _ := checkFrame(t, data, 0, 0)
			send(map[string]any{"t": "ack", "seq": s})
			continue
		}
		var h2 struct {
			T    string
			W, H int
		}
		json.Unmarshal(data, &h2)
		if h2.T == "hello" {
			if abs(h2.W-hello.W/2) > 2 {
				t.Fatalf("scaled width %d, want ~%d", h2.W, hello.W/2)
			}
			break
		}
	}

	// logout invalidates the session
	post("/api/logout", "", true)
	if r, _ := cl.Get(ts.URL + "/api/me"); r.StatusCode != 401 {
		t.Fatal("still logged in after logout")
	}
}

// checkFrame validates a binary frame; w/h of 0 skip the size check.
func checkFrame(t *testing.T, b []byte, w, h int) (uint32, int) {
	t.Helper()
	le := binary.LittleEndian
	if len(b) < 12 || b[0] != 1 {
		t.Fatalf("bad frame header")
	}
	fw, fh := int(le.Uint16(b[6:])), int(le.Uint16(b[8:]))
	if w != 0 && (fw != w || fh != h) {
		t.Fatalf("frame size %dx%d != %dx%d", fw, fh, w, h)
	}
	n := int(le.Uint16(b[10:]))
	off, area := 12, 0
	for i := 0; i < n; i++ {
		x, y := int(le.Uint16(b[off:])), int(le.Uint16(b[off+2:]))
		rw, rh := int(le.Uint16(b[off+4:])), int(le.Uint16(b[off+6:]))
		l := int(le.Uint32(b[off+8:]))
		if x+rw > fw || y+rh > fh {
			t.Fatalf("rect out of bounds")
		}
		img, err := jpeg.Decode(bytes.NewReader(b[off+12 : off+12+l]))
		if err != nil || img.Bounds().Dx() != rw || img.Bounds().Dy() != rh {
			t.Fatalf("rect %d bad jpeg: %v", i, err)
		}
		area += rw * rh
		off += 12 + l
	}
	return le.Uint32(b[2:]), area
}

func cookieHeader(jar http.CookieJar, u *url.URL) string {
	var parts []string
	for _, c := range jar.Cookies(u) {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
