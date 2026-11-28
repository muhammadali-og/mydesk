package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const registerContext = "mydesk-register-v1"

const (
	maxDevices      = 50000
	deviceRetention = 180 * 24 * time.Hour
	saveInterval    = 10 * time.Minute // min gap between lastSeen-only writes per device
)

var errServerFull = errors.New("server full")

// Device is one registered host.
type Device struct {
	ID       string    `json:"id"`
	Pub      string    `json:"pub"`
	Name     string    `json:"name"`
	Created  time.Time `json:"created"`
	LastSeen time.Time `json:"lastSeen"`

	persisted time.Time // when this device was last written to disk (not serialized)
}

// Registry is the persistent ID <-> public key table.
type Registry struct {
	mu      sync.Mutex
	dirty   bool // in-memory lastSeen changes not yet on disk
	path    string
	devices map[string]*Device // by ID
	byPub   map[string]string  // canonical pub b64 -> ID
}

func openRegistry(dir string) (*Registry, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	r := &Registry{
		path:    filepath.Join(dir, "devices.json"),
		devices: map[string]*Device{},
		byPub:   map[string]string{},
	}
	b, err := os.ReadFile(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	var list []*Device
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, errors.New("devices.json is corrupt: " + err.Error())
	}
	cutoff := time.Now().UTC().Add(-deviceRetention)
	pruned := false
	for _, d := range list {
		if d.LastSeen.Before(cutoff) {
			pruned = true
			continue
		}
		d.persisted = time.Now()
		r.devices[d.ID] = d
		r.byPub[d.Pub] = d.ID
	}
	if pruned {
		if err := r.saveLocked(); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// saveLocked writes devices.json atomically. Caller holds r.mu.
func (r *Registry) saveLocked() error {
	list := make([]*Device, 0, len(r.devices))
	for _, d := range r.devices {
		list = append(list, d)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, r.path); err != nil {
		return err
	}
	now := time.Now()
	for _, d := range r.devices {
		d.persisted = now
	}
	r.dirty = false
	return nil
}

// Flush writes any throttled lastSeen updates to disk.
func (r *Registry) Flush() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.dirty {
		return nil
	}
	return r.saveLocked()
}

// Register returns the device for a (verified) canonical public key,
// creating it with a fresh random ID if needed.
func (r *Registry) Register(canonPub, name string) (Device, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	if id, ok := r.byPub[canonPub]; ok {
		d := r.devices[id]
		renamed := name != "" && name != d.Name
		if renamed {
			d.Name = name
		}
		d.LastSeen = now
		if renamed || now.Sub(d.persisted) >= saveInterval {
			return *d, r.saveLocked()
		}
		r.dirty = true
		return *d, nil
	}
	if len(r.devices) >= maxDevices {
		return Device{}, errServerFull
	}
	id, err := r.newIDLocked()
	if err != nil {
		return Device{}, err
	}
	d := &Device{ID: id, Pub: canonPub, Name: name, Created: now, LastSeen: now}
	r.devices[id] = d
	r.byPub[canonPub] = id
	return *d, r.saveLocked()
}

func (r *Registry) newIDLocked() (string, error) {
	for i := 0; i < 1000; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(900000000))
		if err != nil {
			return "", err
		}
		id := n.Add(n, big.NewInt(100000000)).String()
		if _, used := r.devices[id]; !used {
			return id, nil
		}
	}
	return "", errors.New("could not allocate an ID")
}

func (r *Registry) Get(id string) (Device, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devices[id]
	if !ok {
		return Device{}, false
	}
	return *d, true
}

func (r *Registry) Touch(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d, ok := r.devices[id]; ok {
		now := time.Now().UTC()
		d.LastSeen = now
		if now.Sub(d.persisted) >= saveInterval {
			_ = r.saveLocked()
		} else {
			r.dirty = true
		}
	}
}

// parseHostKey decodes a std-base64 SPKI DER and requires ECDSA P-256.
// It returns the key and its canonical base64 form.
func parseHostKey(pubB64 string) (*ecdsa.PublicKey, string, error) {
	der, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil || len(der) == 0 || len(der) > 512 {
		return nil, "", errors.New("invalid public key")
	}
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, "", errors.New("invalid public key")
	}
	ek, ok := k.(*ecdsa.PublicKey)
	if !ok || ek.Curve != elliptic.P256() {
		return nil, "", errors.New("public key must be ECDSA P-256")
	}
	canon, err := x509.MarshalPKIXPublicKey(ek)
	if err != nil {
		return nil, "", errors.New("invalid public key")
	}
	return ek, base64.StdEncoding.EncodeToString(canon), nil
}

// verifyRegistration checks sig (r||s, 64 bytes) over "mydesk-register-v1"||nonce.
func verifyRegistration(pub *ecdsa.PublicKey, nonce, sig []byte) bool {
	if len(sig) != 64 {
		return false
	}
	h := sha256.New()
	h.Write([]byte(registerContext))
	h.Write(nonce)
	rr := new(big.Int).SetBytes(sig[:32])
	ss := new(big.Int).SetBytes(sig[32:])
	return ecdsa.Verify(pub, h.Sum(nil), rr, ss)
}

// sanitizeName strips control characters and limits to 64 runes.
func sanitizeName(s string) string {
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	n := 0
	for _, r := range s {
		if unicode.IsControl(r) || r == utf8.RuneError || unicode.Is(unicode.Cf, r) || r == ' ' || r == ' ' {
			continue
		}
		if n >= 64 {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

func validID(id string) bool {
	if len(id) != 9 || id[0] == '0' {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	return true
}
