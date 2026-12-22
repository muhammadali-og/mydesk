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
	"sync/atomic"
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

// TestP2PDialSupport connects like a real viewer (it offers a video and a sound
// track) with a support code made on the device, then moves a file both ways in
// the first shared folder:
//
//	MYDESK_DIAL_ID=1234567890 MYDESK_DIAL_CODE=K7QM-3XPD go test -tags public -run DialSupport -v .
func TestP2PDialSupport(t *testing.T) {
	id := strings.ReplaceAll(os.Getenv("MYDESK_DIAL_ID"), " ", "")
	code := strings.ReplaceAll(os.Getenv("MYDESK_DIAL_CODE"), "-", "")
	if id == "" || code == "" {
		t.Skip("set MYDESK_DIAL_ID and MYDESK_DIAL_CODE")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
	defer cancel()
	var video, sound atomic.Int64
	ice := webrtc.Configuration{ICEServers: []webrtc.ICEServer{{URLs: defaultICEServers}}}
	r, err := p2pDial(ctx, id, defaultBrokers, ice, "go-dial-test", func(pc *webrtc.PeerConnection) {
		for _, k := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
			pc.AddTransceiverFromKind(k, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		}
		pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			t.Logf("track: %s %s", tr.Kind(), tr.Codec().MimeType)
			n := &video
			if tr.Kind() == webrtc.RTPCodecTypeAudio {
				n = &sound
			}
			for {
				if _, _, err := tr.ReadRTP(); err != nil {
					return
				}
				n.Add(1)
			}
		})
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer r.Close()
	sup := r.hello.Auth.Support
	if sup == nil {
		t.Fatal("the device offers no support code")
	}
	key, _ := pbkdf2.Key(sha256.New, code, mustB64p(sup.Salt), sup.Iter, 32)
	send := func(m map[string]any) {
		if err := r.ch.SendJSON(ctx, m); err != nil {
			t.Fatalf("send %v: %v", m["t"], err)
		}
	}
	var chunks []byte
	next := func(want string) map[string]any {
		t.Helper()
		for {
			inner, data, err := r.ch.Recv(ctx)
			if err != nil {
				t.Fatalf("waiting for %s: %v (video packets %d)", want, err, video.Load())
			}
			switch inner {
			case innerFrame:
				send(map[string]any{"t": "ack", "seq": binary.LittleEndian.Uint32(data[2:])})
			case innerChunk:
				chunks = append(chunks, data[4:]...)
			case innerJSON:
				m := map[string]any{}
				json.Unmarshal(data, &m)
				if m["t"] == want {
					return m
				}
				t.Logf("(%s) %s", want, data)
				if m["t"] == "auth_fail" || m["t"] == "fs_err" {
					t.FailNow()
				}
			}
		}
	}
	send(map[string]any{"t": "auth", "mode": "support", "proof": b64.EncodeToString(passwordProof(key, r.th))})
	next("auth_ok")
	h := next("hello")
	for h["video"] != true {
		h = next("hello")
	}
	t.Logf("hello: %v", h)
	if h["audio"] == true {
		send(map[string]any{"t": "audio", "on": true})
	}
	if h["sysinfo"] == true {
		send(map[string]any{"t": "sysinfo"})
		t.Logf("system: %v", next("sysinfo")["items"])
	}

	send(map[string]any{"t": "fs_list", "rid": 1, "path": ""})
	top := next("fs_list_r")["entries"].([]any)
	if len(top) == 0 {
		t.Fatal("no shared folder")
	}
	dir := top[0].(map[string]any)["name"].(string)
	body := "from the PC " + time.Now().Format(time.TimeOnly)
	send(map[string]any{"t": "fs_put", "rid": 2, "dir": dir, "name": "from-pc.txt", "size": len(body)})
	next("fs_put_r")
	if err := r.ch.Send(ctx, innerChunk, append([]byte{2, 0, 0, 0}, body...)); err != nil {
		t.Fatal(err)
	}
	send(map[string]any{"t": "fs_end", "rid": 2})
	path := next("fs_done")["path"]
	send(map[string]any{"t": "fs_get", "rid": 3, "path": path})
	next("fs_get_r")
	next("fs_end")
	if string(chunks) != body {
		t.Fatalf("file came back as %q, want %q", chunks, body)
	}
	t.Logf("file there and back: %v", path)
	send(map[string]any{"t": "draw", "p": [][]float64{{.2, .2}, {.8, .8}}, "c": 1, "new": true})
	time.Sleep(4 * time.Second)
	t.Logf("video packets %d, sound packets %d", video.Load(), sound.Load())
	if video.Load() == 0 {
		t.Fatal("no picture arrived")
	}
}
