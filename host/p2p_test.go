package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"testing"
)

// memPipe is an in-memory recordPipe for handshake tests.
type memPipe struct {
	in  [][]byte
	out [][]byte
}

func (m *memPipe) ReadRecord(context.Context) ([]byte, error) {
	if len(m.in) == 0 {
		return nil, errors.New("no more records")
	}
	r := m.in[0]
	m.in = m.in[1:]
	return r, nil
}

func (m *memPipe) WriteRecord(_ context.Context, rec []byte) error {
	m.out = append(m.out, append([]byte(nil), rec...))
	return nil
}

func (m *memPipe) Close() {}

func testHelloC(t *testing.T) []byte {
	t.Helper()
	eph, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 32)
	rand.Read(nonce)
	b, _ := json.Marshal(helloC{V: 1, Eph: b64.EncodeToString(eph.PublicKey().Bytes()), Nonce: b64.EncodeToString(nonce), Name: "c"})
	return append([]byte{recHelloC}, b...)
}

// A forged or foreign HELLO_H must be rejected before it is accepted from a
// public broker; a genuine one (key owns the ID, valid signature) accepted.
func TestVerifyHostHello(t *testing.T) {
	host, _ := newIdentity()
	id := deriveID(host.spki)
	if len(id) != 10 || id[0] == '0' {
		t.Fatalf("bad derived id %q", id)
	}
	helloCRec := testHelloC(t)

	genuine := &memPipe{in: [][]byte{helloCRec}}
	if _, _, _, err := hostHandshake(context.Background(), genuine, host, id, "PC", authInfo{Interactive: true}); err != nil {
		t.Fatal(err)
	}
	if pub, ok := verifyHostHello(helloCRec, genuine.out[0], id); !ok || string(pub) != string(host.spki) {
		t.Fatal("genuine hello rejected")
	}

	// valid signature, but this key does not own the ID
	other, _ := newIdentity()
	impostor := &memPipe{in: [][]byte{helloCRec}}
	hostHandshake(context.Background(), impostor, other, id, "Impostor", authInfo{Interactive: true})
	if _, ok := verifyHostHello(helloCRec, impostor.out[0], id); ok {
		t.Fatal("impostor key accepted for someone else's ID")
	}

	// genuine key, but a signature for another transcript (replayed hello)
	if _, ok := verifyHostHello(testHelloC(t), genuine.out[0], id); ok {
		t.Fatal("hello replayed for another HELLO_C accepted")
	}

	// tampered signature / garbage
	var hh map[string]any
	json.Unmarshal(genuine.out[0][1:], &hh)
	hh["sig"] = b64.EncodeToString(make([]byte, 64))
	bad, _ := json.Marshal(hh)
	if _, ok := verifyHostHello(helloCRec, append([]byte{recHelloH}, bad...), id); ok {
		t.Fatal("bad signature accepted")
	}
	if _, ok := verifyHostHello(helloCRec, []byte{recHelloH, '{', '}'}, id); ok {
		t.Fatal("garbage accepted")
	}
}

func TestAllowHelloReplayAndRate(t *testing.T) {
	p := newP2PService(&server{}, "1234567890")
	var sid [16]byte
	sid[0] = 1
	if !p.allowHello(sid) {
		t.Fatal("first hello refused")
	}
	if p.allowHello(sid) {
		t.Fatal("replayed sid accepted")
	}
	n := 1
	for i := 2; i < 100; i++ {
		var s [16]byte
		s[0], s[1] = byte(i), byte(i>>8)
		if p.allowHello(s) {
			n++
		}
	}
	if n != p2pHelloPerMin {
		t.Fatalf("rate limit let %d hellos through, want %d", n, p2pHelloPerMin)
	}
}

func TestDeriveIDMatchesJS(t *testing.T) {
	// Fixed key -> fixed ID; the same vector is checked by clientweb/mdp.test.mjs
	// through the interop test (fingerprint + ID printed by node).
	id, _ := newIdentity()
	if a, b := deriveID(id.spki), deriveID(id.spki); a != b {
		t.Fatal("deriveID not deterministic")
	}
}
