package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIdentityKeyEncryptedAtRest(t *testing.T) {
	dir := t.TempDir()
	c, _ := loadConfig(dir)
	id, err := newIdentity()
	if err != nil {
		t.Fatal(err)
	}
	c.IdentityKey, _ = id.pkcs8()
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	if strings.Contains(string(raw), `"identity_key"`) || !strings.Contains(string(raw), `"identity_key_dpapi"`) {
		t.Fatalf("the key is not encrypted on disk:\n%s", raw)
	}
	back, err := loadConfig(dir)
	if err != nil || !bytes.Equal(back.IdentityKey, c.IdentityKey) {
		t.Fatalf("decrypted key differs (%v)", err)
	}
}

// A key from before encryption is encrypted on the next start and keeps the ID.
func TestPlainIdentityKeyIsMigrated(t *testing.T) {
	dir := t.TempDir()
	id, _ := newIdentity()
	key, _ := id.pkcs8()
	plain, _ := json.Marshal(map[string]any{"identity_key": key})
	os.WriteFile(filepath.Join(dir, "config.json"), plain, 0o600)

	cfg, got, err := loadWithIdentity(dir)
	if err != nil || !bytes.Equal(cfg.IdentityKey, key) || deriveID(got.spki) != deriveID(id.spki) {
		t.Fatalf("migration changed the identity (%v)", err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	if strings.Contains(string(raw), `"identity_key"`) {
		t.Fatal("the plain key is still on disk")
	}
}

// A key this account can't decrypt is never replaced by a new one (the PC
// would change its ID) and survives saves by other tools.
func TestUnreadableIdentityKeyIsKept(t *testing.T) {
	dir := t.TempDir()
	blob := []byte("not a DPAPI blob for this account")
	raw, _ := json.Marshal(map[string]any{"identity_key_dpapi": blob, "device_name": "pc"})
	os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600)

	if _, _, err := loadWithIdentity(dir); err == nil {
		t.Fatal("an unreadable key must stop the start, not be replaced")
	}
	c, err := loadConfig(dir)
	if err != nil || c.keyErr == nil || len(c.IdentityKey) != 0 {
		t.Fatalf("load: %v keyErr=%v", err, c.keyErr)
	}
	c.DeviceName = "renamed"
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	back, _ := loadConfig(dir)
	if !bytes.Equal(back.IdentityKeyDP, blob) || back.DeviceName != "renamed" {
		t.Fatal("saving lost the encrypted key")
	}
}

// The password hash is enough to sign in, so like the device key it is only
// on disk encrypted; a plain one from before v3.1.1 is encrypted on the next start.
func TestPasswordHashEncryptedAtRest(t *testing.T) {
	dir := t.TempDir()
	id, _ := newIdentity()
	key, _ := id.pkcs8()
	c := &Config{path: filepath.Join(dir, "config.json"), IdentityKey: key}
	if err := c.setPassword("correct horse battery"); err != nil {
		t.Fatal(err)
	}
	plain, _ := json.Marshal(map[string]any{"pass_hash": c.PassHash, "salt": c.Salt, "iter": c.Iter, "identity_key": key})
	os.WriteFile(c.path, plain, 0o600)

	if _, _, err := loadWithIdentity(dir); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(c.path)
	if strings.Contains(string(raw), `"pass_hash"`) || !strings.Contains(string(raw), `"pass_hash_dpapi"`) {
		t.Fatalf("the password hash is not encrypted on disk:\n%s", raw)
	}
	back, err := loadConfig(dir)
	if err != nil || !back.checkPassword("correct horse battery") || back.checkPassword("wrong password!") {
		t.Fatalf("password no longer checks out after the round trip (%v)", err)
	}

	// A blob this account can't decrypt means no password, never a crash or a bypass.
	os.WriteFile(c.path, []byte(`{"pass_hash_dpapi":"AAAA","salt":"AAAA","iter":210000}`), 0o600)
	if back, err := loadConfig(dir); err != nil || back.hasPassword() {
		t.Fatalf("undecryptable hash: err %v, hasPassword %v", err, back != nil && back.hasPassword())
	}
}
