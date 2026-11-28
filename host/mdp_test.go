package main

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// mdpTestHost serves one MDP host session: paired -> handshake -> password
// auth -> echo chat messages, plus one binary frame after auth.
func mdpTestHost(t *testing.T, id *identity, pwKey, salt []byte) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		ws.Write(ctx, websocket.MessageText, []byte(`{"t":"paired"}`))
		ch, th, _, err := hostHandshake(ctx, wsPipe{ws}, id, "123456789", "TestPC",
			authInfo{Password: true, Salt: b64.EncodeToString(salt), Iter: 1000})
		if err != nil {
			t.Errorf("host handshake: %v", err)
			return
		}
		inner, data, err := ch.Recv(ctx)
		if err != nil || inner != innerJSON {
			return // client went away (e.g. the wrong-key case)
		}
		var a struct{ T, Mode, Proof string }
		json.Unmarshal(data, &a)
		proof, _ := b64.DecodeString(a.Proof)
		if !checkPasswordProof(pwKey, th, proof) {
			ch.SendJSON(ctx, map[string]string{"t": "auth_fail", "reason": "wrong_password"})
			return
		}
		ch.SendJSON(ctx, map[string]any{"t": "auth_ok", "perm": map[string]bool{"input": true}})
		ch.Send(ctx, innerFrame, bytes.Repeat([]byte{7}, 70000))
		for {
			inner, data, err := ch.Recv(ctx)
			if err != nil {
				return
			}
			var m struct{ T, Text string }
			if inner == innerJSON && json.Unmarshal(data, &m) == nil && m.T == "chat" {
				ch.SendJSON(ctx, map[string]string{"t": "chat", "text": "echo:" + m.Text})
			}
		}
	}))
}

func TestMDPInteropWithJS(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	id, _ := newIdentity()
	salt := []byte("0123456789abcdef")
	pwKey, _ := pbkdf2.Key(sha256.New, "s3cret-pass", salt, 1000, 32)
	srv := mdpTestHost(t, id, pwKey, salt)
	defer srv.Close()

	script, _ := filepath.Abs("../clientweb/mdp.test.mjs")
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	out, err := exec.Command("node", script, url, b64.EncodeToString(id.spki), "s3cret-pass").CombinedOutput()
	if err != nil || !strings.HasPrefix(string(out), "OK") {
		t.Fatalf("node client failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "id="+deriveID(id.spki)) {
		t.Fatalf("derived ID mismatch: go=%s js=%s", deriveID(id.spki), out)
	}
	if !strings.Contains(string(out), fingerprint(id.spki)) {
		t.Fatalf("fingerprint mismatch: go=%s js=%s", fingerprint(id.spki), out)
	}
	t.Logf("%s", strings.TrimSpace(string(out)))
}

func TestMDPGoClientAndTampering(t *testing.T) {
	id, _ := newIdentity()
	salt := []byte("saltsaltsaltsalt")
	pwKey, _ := pbkdf2.Key(sha256.New, "pw-12345678", salt, 1000, 32)
	srv := mdpTestHost(t, id, pwKey, salt)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")

	// wrong expected key must be refused (MITM protection)
	ws, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitPaired(ctx, ws)
	other, _ := newIdentity()
	if _, _, _, err := clientHandshake(ctx, wsPipe{ws}, other.spki, "x"); err == nil {
		t.Fatal("handshake accepted an unexpected host key")
	}
	ws.CloseNow()

	// correct key + good proof
	ws, _, err = websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	ws.SetReadLimit(mdpMaxRecord)
	waitPaired(ctx, ws)
	ch, hh, th, err := clientHandshake(ctx, wsPipe{ws}, id.spki, "go-client")
	if err != nil {
		t.Fatal(err)
	}
	if hh.ID != "123456789" || !hh.Auth.Password {
		t.Fatalf("hello = %+v", hh)
	}
	ch.SendJSON(ctx, map[string]string{"t": "auth", "mode": "password",
		"proof": b64.EncodeToString(passwordProof(pwKey, th))})
	inner, data, err := ch.Recv(ctx)
	if err != nil || inner != innerJSON || !strings.Contains(string(data), "auth_ok") {
		t.Fatalf("auth: %v %s", err, data)
	}
	if inner, data, _ = ch.Recv(ctx); inner != innerFrame || len(data) != 70000 {
		t.Fatalf("frame: %d %d", inner, len(data))
	}
	ch.SendJSON(ctx, map[string]string{"t": "chat", "text": "hi"})
	if _, data, _ = ch.Recv(ctx); !strings.Contains(string(data), "echo:hi") {
		t.Fatalf("echo: %s", data)
	}
	// a replayed/tampered record must kill the channel
	ch.sendCtr-- // reuse a counter -> host sees out-of-order record
	ch.SendJSON(ctx, map[string]string{"t": "chat", "text": "replay"})
	if _, _, err := ch.Recv(ctx); err == nil {
		t.Fatal("host accepted a replayed counter")
	}
}

func TestPasswordProofWrongPassword(t *testing.T) {
	salt := []byte("s")
	good, _ := pbkdf2.Key(sha256.New, "right-password", salt, 1000, 32)
	bad, _ := pbkdf2.Key(sha256.New, "wrong-password", salt, 1000, 32)
	th := bytes.Repeat([]byte{1}, 32)
	if !checkPasswordProof(good, th, passwordProof(good, th)) || checkPasswordProof(good, th, passwordProof(bad, th)) {
		t.Fatal("proof check wrong")
	}
	if checkPasswordProof(good, bytes.Repeat([]byte{2}, 32), passwordProof(good, th)) {
		t.Fatal("proof not bound to transcript")
	}
}
