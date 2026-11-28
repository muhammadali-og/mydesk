//go:build e2enet && windows

// Full network test: real mydesk-server + this host + an MDP client.
//
//	set MYDESK_TEST_SERVER=http://127.0.0.1:8099
//	go test -tags e2enet -run Net -v .
package main

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type netClient struct {
	t  *testing.T
	ws *websocket.Conn
	ch *secureChannel
	hh *helloH
	th []byte
}

func connectByID(t *testing.T, ctx context.Context, server, id string) *netClient {
	t.Helper()
	body := strings.NewReader(`{"id":"` + id + `","name":"e2e-client"}`)
	resp, err := http.Post(server+"/api/connect", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	var cr struct{ Sid, Pub, Name, Error string }
	json.NewDecoder(resp.Body).Decode(&cr)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("connect: %d %s", resp.StatusCode, cr.Error)
	}
	base, _ := wsBase(server)
	ws, _, err := websocket.Dial(ctx, base+"/relay?sid="+cr.Sid+"&role=client", nil)
	if err != nil {
		t.Fatal(err)
	}
	ws.SetReadLimit(mdpMaxRecord)
	if err := waitPaired(ctx, ws); err != nil {
		t.Fatal(err)
	}
	pub, _ := b64.DecodeString(cr.Pub)
	ch, hh, th, err := clientHandshake(ctx, wsPipe{ws}, pub, "e2e-client")
	if err != nil {
		t.Fatal(err)
	}
	return &netClient{t: t, ws: ws, ch: ch, hh: hh, th: th}
}

// next returns the next JSON message of type want, acking frames on the way.
func (c *netClient) next(ctx context.Context, want string) map[string]any {
	c.t.Helper()
	for {
		inner, data, err := c.ch.Recv(ctx)
		if err != nil {
			c.t.Fatalf("waiting for %s: %v", want, err)
		}
		switch inner {
		case innerFrame:
			c.ch.SendJSON(ctx, map[string]any{"t": "ack", "seq": binary.LittleEndian.Uint32(data[2:])})
		case innerJSON:
			var m map[string]any
			json.Unmarshal(data, &m)
			if m["t"] == want {
				return m
			}
			if m["t"] == "auth_fail" || m["t"] == "fs_err" {
				c.t.Fatalf("waiting for %s got %v", want, m)
			}
		}
	}
}

func TestNetFullStack(t *testing.T) {
	server := os.Getenv("MYDESK_TEST_SERVER")
	if server == "" {
		t.Skip("MYDESK_TEST_SERVER not set")
	}
	setDPIAware()
	dir := t.TempDir()
	cfg, _ := loadConfig(dir)
	cfg.setPassword("net-e2e-password")
	cfg.ServerURL = server
	ident, _ := newIdentity()
	cfg.IdentityKey, _ = ident.pkcs8()
	cfg.DeviceName = "E2E-PC"
	cfg.save()

	auth := newAuthManager(cfg)
	auth.failDelay = 0
	srv := newServer(auth, options{noPrompt: true}, log.New(os.Stderr, "[host] ", 0))
	srv.ident = ident
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	srv.rv = newRendezvous(srv)
	go srv.rv.run(ctx)

	var id string
	for i := 0; i < 50 && id == ""; i++ {
		time.Sleep(100 * time.Millisecond)
		if ok, _ := srv.rv.status(); ok {
			id = auth.config().DeviceID
		}
	}
	if id == "" {
		_, e := srv.rv.status()
		t.Fatalf("host did not register: %s", e)
	}
	t.Logf("registered as %s", formatID(id))

	// 1. wrong password -> auth_fail
	c := connectByID(t, ctx, server, id)
	if !c.hh.Auth.Password || !c.hh.Auth.Interactive || c.hh.ID != id {
		t.Fatalf("hello: %+v", c.hh)
	}
	bad, _ := pbkdf2.Key(sha256.New, "wrong-password", mustB64(c.hh.Auth.Salt), c.hh.Auth.Iter, 32)
	c.ch.SendJSON(ctx, map[string]string{"t": "auth", "mode": "password", "proof": b64.EncodeToString(passwordProof(bad, c.th))})
	inner, data, err := c.ch.Recv(ctx)
	if err != nil || inner != innerJSON || !strings.Contains(string(data), "wrong_password") {
		t.Fatalf("wrong password: %v %s", err, data)
	}
	c.ws.CloseNow()

	// 2. right password -> full session
	c = connectByID(t, ctx, server, id)
	good, _ := pbkdf2.Key(sha256.New, "net-e2e-password", mustB64(c.hh.Auth.Salt), c.hh.Auth.Iter, 32)
	c.ch.SendJSON(ctx, map[string]string{"t": "auth", "mode": "password", "proof": b64.EncodeToString(passwordProof(good, c.th))})
	ok := c.next(ctx, "auth_ok")
	if p := ok["perm"].(map[string]any); p["input"] != true || p["files"] != true {
		t.Fatalf("perm: %v", ok)
	}
	hello := c.next(ctx, "hello")
	t.Logf("hello %vx%v", hello["w"], hello["h"])
	inner, data, err = c.ch.Recv(ctx)
	if err != nil || inner != innerFrame || data[0] != 1 {
		t.Fatalf("expected a frame, got %d %v", inner, err)
	}
	t.Logf("first frame through relay: %d bytes", len(data))
	c.ch.SendJSON(ctx, map[string]any{"t": "ack", "seq": binary.LittleEndian.Uint32(data[2:])})

	// chat
	before := srv.chat.last()
	c.ch.SendJSON(ctx, map[string]string{"t": "chat", "text": "hello PC"})
	time.Sleep(300 * time.Millisecond)
	if srv.chat.last() != before+1 {
		t.Fatal("chat not received by host")
	}

	// upload 600 KiB (3 chunks) then download it back
	up := t.TempDir()
	payload := bytes.Repeat([]byte("MyDesk!"), 600<<10/7)
	c.ch.SendJSON(ctx, map[string]any{"t": "fs_put", "rid": 7, "dir": up, "name": "up.bin", "size": len(payload)})
	put := c.next(ctx, "fs_put_r")
	for off, n := 0, 0; off < len(payload); n++ {
		end := min(off+fsChunkSize, len(payload))
		chunk := make([]byte, 4+end-off)
		binary.LittleEndian.PutUint32(chunk, 7)
		copy(chunk[4:], payload[off:end])
		c.ch.Send(ctx, innerChunk, chunk)
		c.next(ctx, "fs_ack")
		off = end
	}
	c.ch.SendJSON(ctx, map[string]any{"t": "fs_end", "rid": 7})
	c.next(ctx, "fs_done")
	got, err := os.ReadFile(put["path"].(string))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("uploaded file mismatch: %v", err)
	}

	c.ch.SendJSON(ctx, map[string]any{"t": "fs_get", "rid": 8, "path": put["path"]})
	gr := c.next(ctx, "fs_get_r")
	if int(gr["size"].(float64)) != len(payload) {
		t.Fatalf("fs_get_r: %v", gr)
	}
	var dl []byte
	chunks := 0
	for done := false; !done; {
		inner, data, err := c.ch.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		switch inner {
		case innerChunk:
			dl = append(dl, data[4:]...)
			chunks++
			c.ch.SendJSON(ctx, map[string]any{"t": "fs_ack", "rid": 8, "n": chunks})
		case innerFrame:
			c.ch.SendJSON(ctx, map[string]any{"t": "ack", "seq": binary.LittleEndian.Uint32(data[2:])})
		case innerJSON:
			done = strings.Contains(string(data), `"fs_end"`)
		}
	}
	if !bytes.Equal(dl, payload) {
		t.Fatalf("download mismatch: %d vs %d bytes", len(dl), len(payload))
	}

	// listing
	c.ch.SendJSON(ctx, map[string]any{"t": "fs_list", "rid": 9, "path": up})
	if l := c.next(ctx, "fs_list_r"); len(l["entries"].([]any)) != 1 {
		t.Fatalf("listing: %v", l)
	}
	if len(srv.listSessions()) != 1 {
		t.Fatal("session not registered for the control window")
	}
	c.ch.SendJSON(ctx, map[string]string{"t": "bye"})
	c.ws.CloseNow()

	// 3. interactive request answered "view only" by the PC user
	c = connectByID(t, ctx, server, id)
	go func() {
		for i := 0; i < 100; i++ {
			if p := srv.asks.list(); len(p) > 0 {
				srv.asks.resolve(p[0].rid, "view")
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	c.ch.SendJSON(ctx, map[string]string{"t": "auth", "mode": "interactive"})
	ok = c.next(ctx, "auth_ok")
	if p := ok["perm"].(map[string]any); p["input"] != false || p["files"] != false {
		t.Fatalf("view-only perm: %v", ok)
	}
	// file request must be refused in view-only
	c.ch.SendJSON(ctx, map[string]any{"t": "fs_list", "rid": 1, "path": ""})
	for {
		inner, data, err := c.ch.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if inner == innerFrame {
			c.ch.SendJSON(ctx, map[string]any{"t": "ack", "seq": binary.LittleEndian.Uint32(data[2:])})
			continue
		}
		if strings.Contains(string(data), "not permitted") {
			break
		}
	}
	c.ws.CloseNow()
}

func mustB64(s string) []byte {
	b, _ := b64.DecodeString(s)
	return b
}
