//go:build e2enet && windows

// Service mode end to end, without needing SYSTEM: a "service" server (MDP
// handshake + auth + forwarding) and a "helper" server (capture, input,
// files) in one process, joined by a real named pipe.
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
	"log"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type countingWorker struct{ n *atomic.Int32 }

func (w countingWorker) do(f func()) { w.n.Add(1); f() }
func (w countingWorker) stop()       {}

func TestNetServiceMode(t *testing.T) {
	server := os.Getenv("MYDESK_TEST_SERVER")
	if server == "" {
		t.Skip("MYDESK_TEST_SERVER not set")
	}
	setDPIAware()
	followInputDesktop = true // exercise the desktop-following capture/input path
	defer func() { followInputDesktop = false }()

	dir := t.TempDir()
	cfg, _ := loadConfig(dir)
	cfg.setPassword("svc-e2e-password")
	cfg.ServerURL = server
	ident, _ := newIdentity()
	cfg.IdentityKey, _ = ident.pkcs8()
	cfg.DeviceName = "SVC-PC"
	cfg.save()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// service side
	auth := newAuthManager(cfg)
	auth.failDelay = 0
	svcSrv := newServer(auth, options{noPrompt: true}, log.New(os.Stderr, "[svc] ", 0))
	svcSrv.ident = ident
	var sasCalls atomic.Int32
	link := newSvcLink(svcSrv, func() error { sasCalls.Add(1); return nil })
	var restarts atomic.Int32
	link.power = func(string) error { restarts.Add(1); return nil }
	svcSrv.forwardSession = link.forward
	svcSrv.askHook = link.ask
	svcSrv.rv = newRendezvous(svcSrv)
	go svcSrv.rv.run(ctx)
	go link.statusLoop(ctx, svcSrv.rv)

	// helper side
	helperCfg, _ := loadConfig(dir)
	helper := newServer(newAuthManager(helperCfg), options{noPrompt: true}, log.New(os.Stderr, "[helper] ", 0))
	helper.managed = true
	helper.rv = newRendezvous(helper)
	var fsCalls atomic.Int32
	helper.userFS = func() (fsWorker, error) { return countingWorker{&fsCalls}, nil }

	// the pipe, as the service would create it (current user instead of SYSTEM)
	name := randomPipeName()
	h, err := createPipe(name, userPipeSDDL(t))
	if err != nil {
		t.Fatal(err)
	}
	me := uint32(os.Getpid())
	acc := make(chan error, 1)
	go func() {
		f, err := acceptPipe(h, name, me, 0, 5*time.Second)
		if err == nil {
			pc := newPipeConn(f, true)
			link.attach(pc)
			go pc.run()
		}
		acc <- err
	}()
	hf, err := dialPipe(name, me)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-acc; err != nil {
		t.Fatal(err)
	}
	go serveHelperConn(ctx, helper, newPipeConn(hf, false))

	var id string
	for i := 0; i < 50 && id == ""; i++ {
		time.Sleep(100 * time.Millisecond)
		if ok, _ := svcSrv.rv.status(); ok {
			id = auth.config().DeviceID
		}
	}
	if id == "" {
		t.Fatal("service did not register")
	}
	t.Logf("service registered as %s", formatID(id))

	// password session runs in the helper
	c := connectByID(t, ctx, server, id)
	good, _ := pbkdf2.Key(sha256.New, "svc-e2e-password", mustB64(c.hh.Auth.Salt), c.hh.Auth.Iter, 32)
	c.ch.SendJSON(ctx, map[string]string{"t": "auth", "mode": "password", "proof": b64.EncodeToString(passwordProof(good, c.th))})
	c.next(ctx, "auth_ok")
	hello := c.next(ctx, "hello")
	if hello["restart"] != true {
		t.Fatalf("service mode must offer restart: %v", hello["restart"])
	}
	t.Logf("hello via helper %vx%v", hello["w"], hello["h"])
	inner, data, err := c.ch.Recv(ctx)
	if err != nil || inner != innerFrame {
		t.Fatalf("expected a frame, got %d %v", inner, err)
	}
	t.Logf("first frame through service pipe + relay: %d bytes", len(data))
	c.ch.SendJSON(ctx, map[string]any{"t": "ack", "seq": binary.LittleEndian.Uint32(data[2:])})

	if len(helper.listSessions()) != 1 || len(svcSrv.listSessions()) != 0 {
		t.Fatal("session must run in the helper, not the service")
	}
	if ok, _ := helper.rv.status(); !ok {
		time.Sleep(2500 * time.Millisecond)
		if ok, _ := helper.rv.status(); !ok {
			t.Fatal("helper does not mirror the server status")
		}
	}

	// input goes through the desktop-following input thread
	c.ch.SendJSON(ctx, map[string]any{"t": "mm", "x": 0.5, "y": 0.5})

	// upload goes through the user worker
	up := t.TempDir()
	payload := bytes.Repeat([]byte("svc!"), 300<<10/4)
	c.ch.SendJSON(ctx, map[string]any{"t": "fs_put", "rid": 3, "dir": up, "name": "svc.bin", "size": len(payload)})
	put := c.next(ctx, "fs_put_r")
	for off := 0; off < len(payload); {
		end := min(off+fsChunkSize, len(payload))
		chunk := make([]byte, 4+end-off)
		binary.LittleEndian.PutUint32(chunk, 3)
		copy(chunk[4:], payload[off:end])
		c.ch.Send(ctx, innerChunk, chunk)
		c.next(ctx, "fs_ack")
		off = end
	}
	c.ch.SendJSON(ctx, map[string]any{"t": "fs_end", "rid": 3})
	c.next(ctx, "fs_done")
	if got, err := os.ReadFile(put["path"].(string)); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("upload via helper: %v", err)
	}
	if fsCalls.Load() == 0 {
		t.Fatal("file operations bypassed the user worker")
	}

	// Ctrl+Alt+Del reaches the service
	c.ch.SendJSON(ctx, map[string]any{"t": "action", "a": "cad"})
	for i := 0; i < 50 && sasCalls.Load() == 0; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if sasCalls.Load() != 1 {
		t.Fatalf("SendSAS calls: %d", sasCalls.Load())
	}

	// so does a restart
	c.ch.SendJSON(ctx, map[string]any{"t": "action", "a": "restart"})
	for i := 0; i < 50 && restarts.Load() == 0; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if restarts.Load() != 1 {
		t.Fatalf("restart calls: %d", restarts.Load())
	}

	// the PC user disconnects the session from the control window
	helper.listSessions()[0].stop()
	for {
		_, data, err := c.ch.Recv(ctx)
		if err != nil {
			break // the service closed the relay after the helper ended the stream
		}
		_ = data
	}
	c.ws.CloseNow()

	// interactive request: the prompt is answered in the helper
	c = connectByID(t, ctx, server, id)
	go func() {
		for i := 0; i < 100; i++ {
			if p := helper.asks.list(); len(p) > 0 {
				helper.asks.resolve(p[0].rid, "view")
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	c.ch.SendJSON(ctx, map[string]string{"t": "auth", "mode": "interactive"})
	ok := c.next(ctx, "auth_ok")
	if p := ok["perm"].(map[string]any); p["input"] != false {
		t.Fatalf("view-only perm: %v", ok)
	}
	c.next(ctx, "hello")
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
