package main

// MDP v1: end-to-end encrypted channel carried over the relay.
// Spec: docs/PROTOCOL_V2.md section B.

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sync"

	"github.com/coder/websocket"
)

const (
	recHelloC = 0x01
	recHelloH = 0x02
	recSealed = 0x10

	innerJSON  = 0x01
	innerFrame = 0x02
	innerChunk = 0x03

	mdpMaxRecord = 8 << 20
)

var b64 = base64.StdEncoding

// ---------- identity ----------

type identity struct {
	priv *ecdsa.PrivateKey
	spki []byte
}

func newIdentity() (*identity, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return identityFromKey(k)
}

func identityFromKey(k *ecdsa.PrivateKey) (*identity, error) {
	spki, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		return nil, err
	}
	return &identity{priv: k, spki: spki}, nil
}

func identityFromPKCS8(der []byte) (*identity, error) {
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok || ek.Curve != elliptic.P256() {
		return nil, errors.New("identity key is not ECDSA P-256")
	}
	return identityFromKey(ek)
}

func (id *identity) pkcs8() ([]byte, error) { return x509.MarshalPKCS8PrivateKey(id.priv) }

// signRaw returns ECDSA-P256-SHA256(msg) as 64-byte r||s (WebCrypto format).
func (id *identity) signRaw(msg []byte) ([]byte, error) {
	h := sha256.Sum256(msg)
	r, s, err := ecdsa.Sign(rand.Reader, id.priv, h[:])
	if err != nil {
		return nil, err
	}
	out := make([]byte, 64)
	r.FillBytes(out[:32])
	s.FillBytes(out[32:])
	return out, nil
}

func verifyRaw(spki, msg, sig []byte) bool {
	if len(sig) != 64 {
		return false
	}
	pk, err := x509.ParsePKIXPublicKey(spki)
	if err != nil {
		return false
	}
	ek, ok := pk.(*ecdsa.PublicKey)
	if !ok {
		return false
	}
	h := sha256.Sum256(msg)
	return ecdsa.Verify(ek, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
}

// fingerprint is the human-checkable key fingerprint: first 10 bytes of
// SHA-256(SPKI) as 5 groups of 4 hex digits.
func fingerprint(spki []byte) string {
	h := sha256.Sum256(spki)
	s := fmt.Sprintf("%X", h[:10])
	return s[0:4] + " " + s[4:8] + " " + s[8:12] + " " + s[12:16] + " " + s[16:20]
}

// ---------- handshake ----------

type helloC struct {
	V     int    `json:"v"`
	Eph   string `json:"eph"`
	Nonce string `json:"nonce"`
	Name  string `json:"name"`
}

type authInfo struct {
	Password    bool   `json:"password"`
	Interactive bool   `json:"interactive"`
	Salt        string `json:"salt,omitempty"`
	Iter        int    `json:"iter,omitempty"`
	Resume      bool   `json:"resume,omitempty"`   // session resume offered (PROTOCOL_V2 B3a)
	Device      bool   `json:"device,omitempty"`   // device proofs accepted (B3b)
	Remember    bool   `json:"remember,omitempty"` // password sign-ins may ask to be remembered (B3b)

	TOTP    bool         `json:"totp,omitempty"`    // a password sign-in also needs a two-step code (B3c)
	Support *supportInfo `json:"support,omitempty"` // a support code can be used right now (B3d)
}

type supportInfo struct {
	Salt string `json:"salt"`
	Iter int    `json:"iter"`
}

type helloH struct {
	V     int      `json:"v"`
	Eph   string   `json:"eph"`
	Nonce string   `json:"nonce"`
	Pub   string   `json:"pub"`
	Name  string   `json:"name"`
	ID    string   `json:"id"`
	Sig   string   `json:"sig"`
	Auth  authInfo `json:"auth"`
}

func transcriptHash(ephC, ephH, nonceC, nonceH, spki []byte) []byte {
	ph := sha256.Sum256(spki)
	h := sha256.New()
	h.Write([]byte("MDP1"))
	h.Write(ephC)
	h.Write(ephH)
	h.Write(nonceC)
	h.Write(nonceH)
	h.Write(ph[:])
	return h.Sum(nil)
}

func deriveKeys(shared, th []byte) (c2h, h2c []byte, err error) {
	okm, err := hkdf.Key(sha256.New, shared, th, "MDP1 keys", 64)
	if err != nil {
		return nil, nil, err
	}
	return okm[:32], okm[32:], nil
}

// passwordProof = HMAC-SHA256(pwKey, "MDP1 auth" || TH) where pwKey is the
// PBKDF2 output (which is exactly what the host stores as its password hash).
func passwordProof(pwKey, th []byte) []byte {
	m := hmac.New(sha256.New, pwKey)
	m.Write([]byte("MDP1 auth"))
	m.Write(th)
	return m.Sum(nil)
}

func checkPasswordProof(pwKey, th, proof []byte) bool {
	return len(pwKey) > 0 && subtle.ConstantTimeCompare(passwordProof(pwKey, th), proof) == 1
}

// recordPipe carries MDP records: the server relay WebSocket, an MQTT
// signaling exchange, or a WebRTC data channel.
type recordPipe interface {
	ReadRecord(ctx context.Context) ([]byte, error)
	WriteRecord(ctx context.Context, rec []byte) error
	Close()
}

type wsPipe struct{ ws *websocket.Conn }

func (p wsPipe) ReadRecord(ctx context.Context) ([]byte, error) { return wsRecv(ctx, p.ws) }
func (p wsPipe) WriteRecord(ctx context.Context, rec []byte) error {
	return p.ws.Write(ctx, websocket.MessageBinary, rec)
}
func (p wsPipe) Close() { p.ws.CloseNow() }

// deriveID computes the 10-digit serverless device ID from a public key
// (PROTOCOL_P2P.md section 1). The slow KDF makes grinding IDs expensive.
func deriveID(spki []byte) string {
	k, err := pbkdf2.Key(sha256.New, string(spki), []byte("mydesk-id-v1"), 100000, 8)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%d", binary.BigEndian.Uint64(k)%9000000000+1000000000)
}

// wsRecv reads the next binary record, skipping relay control text messages
// (and returning an error if the relay reports one).
func wsRecv(ctx context.Context, ws *websocket.Conn) ([]byte, error) {
	for {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			return nil, err
		}
		if typ == websocket.MessageBinary {
			return data, nil
		}
		var ctl struct{ T, Msg string }
		if json.Unmarshal(data, &ctl) == nil && ctl.T == "error" {
			return nil, errors.New("relay: " + ctl.Msg)
		}
	}
}

// waitPaired blocks until the relay reports that both sides are connected.
func waitPaired(ctx context.Context, ws *websocket.Conn) error {
	for {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageText {
			return errors.New("relay: data before pairing")
		}
		var ctl struct{ T, Msg string }
		if json.Unmarshal(data, &ctl) != nil {
			continue
		}
		switch ctl.T {
		case "paired":
			return nil
		case "error":
			return errors.New("relay: " + ctl.Msg)
		}
	}
}

// hostHandshake runs the host side. It returns the channel, the transcript
// hash (for password proofs) and the client's hello.
func hostHandshake(ctx context.Context, p recordPipe, id *identity, hostID, hostName string, auth authInfo) (*secureChannel, []byte, *helloC, error) {
	rec, err := p.ReadRecord(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(rec) < 2 || rec[0] != recHelloC {
		return nil, nil, nil, errors.New("mdp: expected client hello")
	}
	var hc helloC
	if err := json.Unmarshal(rec[1:], &hc); err != nil || hc.V != 1 {
		return nil, nil, nil, errors.New("mdp: bad client hello")
	}
	ephC, err1 := b64.DecodeString(hc.Eph)
	nonceC, err2 := b64.DecodeString(hc.Nonce)
	if err1 != nil || err2 != nil || len(ephC) != 65 || len(nonceC) != 32 {
		return nil, nil, nil, errors.New("mdp: bad client hello fields")
	}
	peer, err := ecdh.P256().NewPublicKey(ephC)
	if err != nil {
		return nil, nil, nil, errors.New("mdp: bad client key")
	}
	eph, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	nonceH := make([]byte, 32)
	if _, err := rand.Read(nonceH); err != nil {
		return nil, nil, nil, err
	}
	ephH := eph.PublicKey().Bytes()
	th := transcriptHash(ephC, ephH, nonceC, nonceH, id.spki)
	sig, err := id.signRaw(th)
	if err != nil {
		return nil, nil, nil, err
	}
	hh := helloH{V: 1, Eph: b64.EncodeToString(ephH), Nonce: b64.EncodeToString(nonceH),
		Pub: b64.EncodeToString(id.spki), Name: hostName, ID: hostID, Sig: b64.EncodeToString(sig), Auth: auth}
	body, _ := json.Marshal(hh)
	if err := p.WriteRecord(ctx, append([]byte{recHelloH}, body...)); err != nil {
		return nil, nil, nil, err
	}
	shared, err := eph.ECDH(peer)
	if err != nil {
		return nil, nil, nil, err
	}
	c2h, h2c, err := deriveKeys(shared, th)
	if err != nil {
		return nil, nil, nil, err
	}
	ch, err := newSecureChannel(p, h2c, c2h)
	return ch, th, &hc, err
}

// clientHandshake runs the client side (used by tests and future native
// clients). expectedPub is the host key from /api/connect or a pinned key.
func clientHandshake(ctx context.Context, p recordPipe, expectedPub []byte, name string) (*secureChannel, *helloH, []byte, error) {
	eph, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	nonceC := make([]byte, 32)
	rand.Read(nonceC)
	ephC := eph.PublicKey().Bytes()
	body, _ := json.Marshal(helloC{V: 1, Eph: b64.EncodeToString(ephC), Nonce: b64.EncodeToString(nonceC), Name: name})
	if err := p.WriteRecord(ctx, append([]byte{recHelloC}, body...)); err != nil {
		return nil, nil, nil, err
	}
	rec, err := p.ReadRecord(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(rec) < 2 || rec[0] != recHelloH {
		return nil, nil, nil, errors.New("mdp: expected host hello")
	}
	var hh helloH
	if err := json.Unmarshal(rec[1:], &hh); err != nil {
		return nil, nil, nil, err
	}
	ephH, _ := b64.DecodeString(hh.Eph)
	nonceH, _ := b64.DecodeString(hh.Nonce)
	pub, _ := b64.DecodeString(hh.Pub)
	sig, _ := b64.DecodeString(hh.Sig)
	// expectedPub nil = serverless first contact: the caller checks deriveID(pub)
	if len(ephH) != 65 || len(nonceH) != 32 || (expectedPub != nil && !hmac.Equal(pub, expectedPub)) {
		return nil, nil, nil, errors.New("mdp: host key mismatch")
	}
	th := transcriptHash(ephC, ephH, nonceC, nonceH, pub)
	if !verifyRaw(pub, th, sig) {
		return nil, nil, nil, errors.New("mdp: bad host signature")
	}
	peer, err := ecdh.P256().NewPublicKey(ephH)
	if err != nil {
		return nil, nil, nil, err
	}
	shared, err := eph.ECDH(peer)
	if err != nil {
		return nil, nil, nil, err
	}
	c2h, h2c, err := deriveKeys(shared, th)
	if err != nil {
		return nil, nil, nil, err
	}
	ch, err := newSecureChannel(p, c2h, h2c)
	return ch, &hh, th, err
}

// verifyHostHello fully checks a candidate HELLO_H (from an untrusted broker)
// against the HELLO_C we sent: the key must own expectedID and the transcript
// signature must be valid. Returns the host key when genuine.
func verifyHostHello(helloCRec, helloHRec []byte, expectedID string) ([]byte, bool) {
	if len(helloCRec) < 2 || helloCRec[0] != recHelloC || len(helloHRec) < 2 || helloHRec[0] != recHelloH {
		return nil, false
	}
	var hc helloC
	var hh helloH
	if json.Unmarshal(helloCRec[1:], &hc) != nil || json.Unmarshal(helloHRec[1:], &hh) != nil || hh.V != 1 {
		return nil, false
	}
	ephC, _ := b64.DecodeString(hc.Eph)
	nonceC, _ := b64.DecodeString(hc.Nonce)
	ephH, _ := b64.DecodeString(hh.Eph)
	nonceH, _ := b64.DecodeString(hh.Nonce)
	pub, _ := b64.DecodeString(hh.Pub)
	sig, _ := b64.DecodeString(hh.Sig)
	if len(ephH) != 65 || len(nonceH) != 32 || len(pub) == 0 || len(pub) > 512 || deriveID(pub) != expectedID {
		return nil, false
	}
	if !verifyRaw(pub, transcriptHash(ephC, ephH, nonceC, nonceH, pub), sig) {
		return nil, false
	}
	return pub, true
}

// ---------- sealed channel ----------

type secureChannel struct {
	pipe    recordPipe
	send    cipher.AEAD
	recv    cipher.AEAD
	sendCtr uint64
	recvCtr uint64
	wmu     sync.Mutex
	audio   *audioTrack // P2P viewers that offered an audio track
	video   *videoTrack // P2P viewers that asked for the screen as a video track
}

func newSecureChannel(p recordPipe, sendKey, recvKey []byte) (*secureChannel, error) {
	s, err := newGCM(sendKey)
	if err != nil {
		return nil, err
	}
	r, err := newGCM(recvKey)
	if err != nil {
		return nil, err
	}
	return &secureChannel{pipe: p, send: s, recv: r}, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func sealNonce(ctr uint64) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint64(n[4:], ctr)
	return n
}

// Send seals one inner message. Safe for concurrent use; counter order equals
// wire order because both happen under wmu.
func (c *secureChannel) Send(ctx context.Context, inner byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	hdr := make([]byte, 9, 9+1+len(payload)+16)
	hdr[0] = recSealed
	binary.BigEndian.PutUint64(hdr[1:], c.sendCtr)
	pt := make([]byte, 1+len(payload))
	pt[0] = inner
	copy(pt[1:], payload)
	rec := c.send.Seal(hdr, sealNonce(c.sendCtr), pt, hdr[:9])
	c.sendCtr++
	return c.pipe.WriteRecord(ctx, rec)
}

// rebind moves the channel to another pipe, keeping keys and counters
// (MQTT signaling -> WebRTC data channel). No records may be in flight.
func (c *secureChannel) rebind(p recordPipe) {
	c.wmu.Lock()
	c.pipe = p
	c.wmu.Unlock()
}

func (c *secureChannel) SendJSON(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.Send(ctx, innerJSON, b)
}

// Recv returns the next inner message. Must be called from one goroutine.
func (c *secureChannel) Recv(ctx context.Context) (byte, []byte, error) {
	for {
		rec, err := c.pipe.ReadRecord(ctx)
		if err != nil {
			return 0, nil, err
		}
		inner, data, err := c.open(rec)
		if _, public := c.pipe.(mqttSigPipe); err != nil && public {
			continue // on a public broker anyone can inject records: they must not end the attempt
		}
		return inner, data, err
	}
}

func (c *secureChannel) open(rec []byte) (byte, []byte, error) {
	if len(rec) < 9+16+1 || rec[0] != recSealed {
		return 0, nil, errors.New("mdp: bad record")
	}
	if binary.BigEndian.Uint64(rec[1:9]) != c.recvCtr {
		return 0, nil, errors.New("mdp: out-of-order record")
	}
	pt, err := c.recv.Open(nil, sealNonce(c.recvCtr), rec[9:], rec[:9])
	if err != nil {
		return 0, nil, errors.New("mdp: decryption failed")
	}
	c.recvCtr++
	if len(pt) < 1 {
		return 0, nil, errors.New("mdp: empty message")
	}
	return pt[0], pt[1:], nil
}
