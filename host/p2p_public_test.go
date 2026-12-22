//go:build public && windows

// Real serverless test over the internet's free brokers + STUN:
//
//	go test -tags public -run P2P -v .
package main

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

func TestP2PFullStack(t *testing.T) {
	setDPIAware()
	dir := t.TempDir()
	cfg, _ := loadConfig(dir)
	cfg.setPassword("p2p-e2e-password")
	ident, _ := newIdentity()
	cfg.IdentityKey, _ = ident.pkcs8()
	cfg.DeviceName = "P2P-TEST-PC"
	cfg.save()
	auth := newAuthManager(cfg)
	auth.failDelay = 0
	srv := newServer(auth, options{noPrompt: true}, log.New(os.Stderr, "[host] ", 0))
	srv.ident = ident
	srv.p2pID = deriveID(ident.spki)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	srv.p2p = newP2PService(srv, srv.p2pID)
	go srv.p2p.run(ctx)
	for i := 0; i < 100; i++ {
		if n, _, _ := srv.p2p.status(); n > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	n, total, e := srv.p2p.status()
	t.Logf("host ID %s online on %d/%d brokers %s", formatID(srv.p2pID), n, total, e)
	time.Sleep(2 * time.Second) // let the remaining brokers connect

	start := time.Now()
	r, err := p2pDial(ctx, srv.p2pID, defaultBrokers, srv.p2p.iceConfig(), "p2p-client")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer r.Close()
	t.Logf("direct data channel open after %v", time.Since(start).Round(time.Millisecond))

	key, _ := pbkdf2.Key(sha256.New, "p2p-e2e-password", mustB64p(r.hello.Auth.Salt), r.hello.Auth.Iter, 32)
	r.ch.SendJSON(ctx, map[string]string{"t": "auth", "mode": "password", "proof": b64.EncodeToString(passwordProof(key, r.th))})
	got := map[string]bool{}
	frameBytes := 0
	for !(got["auth_ok"] && got["hello"] && frameBytes > 0) {
		inner, data, err := r.ch.Recv(ctx)
		if err != nil {
			t.Fatalf("recv: %v (got %v)", err, got)
		}
		switch inner {
		case innerJSON:
			var m struct{ T string }
			json.Unmarshal(data, &m)
			got[m.T] = true
			if m.T == "auth_fail" {
				t.Fatalf("auth failed: %s", data)
			}
		case innerFrame:
			frameBytes = len(data)
			r.ch.SendJSON(ctx, map[string]any{"t": "ack", "seq": binary.LittleEndian.Uint32(data[2:])})
		}
	}
	t.Logf("authenticated; first frame %d bytes over the direct channel (fragmented)", frameBytes)

	// the stream must keep flowing (acks round-trip) and requests must work
	r.ch.SendJSON(ctx, map[string]any{"t": "cfg", "fps": 30})
	r.ch.SendJSON(ctx, map[string]any{"t": "fs_list", "rid": 5, "path": ""})
	frames, listed := 0, false
	deadline := time.Now().Add(15 * time.Second)
	for (frames < 5 || !listed) && time.Now().Before(deadline) {
		r.ch.SendJSON(ctx, map[string]string{"t": "refresh"})
		inner, data, err := r.ch.Recv(ctx)
		if err != nil {
			t.Fatalf("recv after auth: %v (frames=%d listed=%v)", err, frames, listed)
		}
		if inner == innerFrame {
			frames++
			r.ch.SendJSON(ctx, map[string]any{"t": "ack", "seq": binary.LittleEndian.Uint32(data[2:])})
		} else if strings.Contains(string(data), "fs_list_r") {
			listed = true
		}
	}
	if frames < 5 || !listed {
		t.Fatalf("stream stalled: frames=%d listed=%v", frames, listed)
	}
	t.Logf("stream flowing: %d more frames, file listing OK", frames)
	if !strings.Contains(srv.listSessions()[0].info.Name, "p2p-client") {
		t.Fatal("session not registered")
	}
}

func mustB64p(s string) []byte {
	b, _ := b64.DecodeString(s)
	return b
}

// TestP2PDialDevice connects this PC to another device by its ID and asks the
// person there for access (accept it on that device), then checks frames flow:
//
//	MYDESK_DIAL_ID=1234567890 go test -tags public -run DialDevice -v .
func TestP2PDialDevice(t *testing.T) {
	id := strings.ReplaceAll(os.Getenv("MYDESK_DIAL_ID"), " ", "")
	if id == "" {
		t.Skip("set MYDESK_DIAL_ID")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ice := webrtc.Configuration{ICEServers: []webrtc.ICEServer{{URLs: defaultICEServers}}}
	start := time.Now()
	r, err := p2pDial(ctx, id, defaultBrokers, ice, "go-dial-test")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer r.Close()
	t.Logf("direct channel to %s open after %v; asking for access", r.hello.Name, time.Since(start).Round(time.Millisecond))
	r.ch.SendJSON(ctx, map[string]string{"t": "auth", "mode": "interactive"})
	got, frames := map[string]bool{}, 0
	for !(got["auth_ok"] && got["hello"] && frames >= 5) {
		inner, data, err := r.ch.Recv(ctx)
		if err != nil {
			t.Fatalf("recv: %v (got %v, frames %d)", err, got, frames)
		}
		if inner == innerFrame {
			frames++
			r.ch.SendJSON(ctx, map[string]any{"t": "ack", "seq": binary.LittleEndian.Uint32(data[2:])})
			continue
		}
		var m struct{ T string }
		json.Unmarshal(data, &m)
		got[m.T] = true
		if m.T == "auth_fail" {
			t.Fatalf("refused: %s", data)
		}
		if m.T == "hello" {
			t.Logf("session hello: %s", data)
		}
	}
	t.Logf("accepted; %d frames received and acknowledged", frames)
	if os.Getenv("MYDESK_DIAL_FULL") == "" {
		return
	}
	// With full control (Accept on the device): chat, clipboard both ways, and a Home key press.
	const clip = "MyDesk dial test ✓ 42"
	r.ch.SendJSON(ctx, map[string]any{"t": "chat", "text": "hello from the dial test"})
	r.ch.SendJSON(ctx, map[string]any{"t": "clipset", "text": clip})
	time.Sleep(500 * time.Millisecond)
	r.ch.SendJSON(ctx, map[string]any{"t": "clipget"})
	r.ch.SendJSON(ctx, map[string]any{"t": "key", "k": "Home"})
	for {
		inner, data, err := r.ch.Recv(ctx)
		if err != nil {
			t.Fatalf("recv: %v (no clipboard answer)", err)
		}
		if inner == innerFrame {
			r.ch.SendJSON(ctx, map[string]any{"t": "ack", "seq": binary.LittleEndian.Uint32(data[2:])})
			continue
		}
		var m struct{ T, Text string }
		json.Unmarshal(data, &m)
		if m.T == "clip" {
			if m.Text != clip {
				t.Fatalf("clipboard read back %q, want %q", m.Text, clip)
			}
			t.Logf("clipboard round trip ok; chat and Home sent")
			time.Sleep(time.Second) // let the key land before the session ends
			return
		}
		if m.T == "error" || m.T == "perm" {
			t.Logf("host: %s", data)
		}
	}
}
