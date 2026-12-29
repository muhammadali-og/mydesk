package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

const pbkdf2Iterations = 210_000

// Config is persisted to %AppData%\MyDesk\config.json.
type Config struct {
	PassHash   []byte `json:"pass_hash,omitempty"`       // on disk only from before v3.1.1 (see save)
	PassHashDP []byte `json:"pass_hash_dpapi,omitempty"` // the same, DPAPI-encrypted: the hash alone is enough to sign in
	Salt       []byte `json:"salt"`
	Iter       int    `json:"iter"`

	// v2: network identity and rendezvous server
	IdentityKey   []byte `json:"identity_key,omitempty"`       // PKCS#8 ECDSA P-256; on disk only from before v3.1 (see save)
	IdentityKeyDP []byte `json:"identity_key_dpapi,omitempty"` // the same, DPAPI-encrypted for this Windows account (secret_windows.go)
	DeviceID      string `json:"device_id,omitempty"`          // assigned by the server
	DeviceName    string `json:"device_name,omitempty"`
	ServerURL     string `json:"server_url,omitempty"`
	ServerKey     string `json:"server_key,omitempty"`
	NoInteractive bool   `json:"no_interactive,omitempty"` // refuse "request access"

	// incoming connection history, newest first (history.go)
	History []historyEntry `json:"history,omitempty"`

	// serverless P2P mode (docs/PROTOCOL_P2P.md); empty lists = defaults
	NoP2P       bool         `json:"no_p2p,omitempty"`
	Brokers     []string     `json:"brokers,omitempty"`
	STUNServers []string     `json:"stun_servers,omitempty"`
	TURNServers []turnServer `json:"turn_servers,omitempty"`
	NoPortMap   bool         `json:"no_port_map,omitempty"` // never ask the router for a port (portmap.go)

	// trusted devices (trust.go, PROTOCOL_V2 B3b). Never mutated in place.
	TrustOff          bool            `json:"trust_off,omitempty"`           // "Allow trusted devices" switched off (default on)
	TrustRemember     bool            `json:"trust_remember,omitempty"`      // password sign-ins may remember the device (default off)
	TrustRememberDays *int            `json:"trust_remember_days,omitempty"` // nil = 30; 0 = no expiry
	Trusted           []trustedDevice `json:"trusted,omitempty"`

	NoUpdateCheck bool `json:"no_update_check,omitempty"` // "Check for updates" switched off (default on); update.go

	TOTPDP    []byte `json:"totp_dpapi,omitempty"`   // two-step codes (totp.go), DPAPI-encrypted; only on disk
	IdleMin   int    `json:"idle_minutes,omitempty"` // end a session after this long without activity (0 = never)
	LockOnEnd bool   `json:"lock_on_end,omitempty"`  // lock the PC when a remote session ends

	NoUnattendedAdmin bool `json:"no_unattended_admin,omitempty"` // no administrator access for the password and trusted devices

	NoAudio bool `json:"no_audio,omitempty"` // "Send this PC's sound" switched off (default on); audio.go

	totp      *totpConfig
	path      string
	passPlain bool  // pass_hash was read in plain text: the next save encrypts it
	keyErr    error // the encrypted identity key can't be decrypted by this account (IdentityKey is empty)
}

// identityKeyReady reports whether IdentityKey can be used; with an error the
// key exists but is unreadable here, and a new one must never replace it.
func (c *Config) identityKeyReady() (bool, error) {
	if c.keyErr != nil {
		return false, errors.New("the device key in " + c.path + " can't be decrypted by this Windows account (copied from another account or PC, or the account's password was reset by an administrator: " + c.keyErr.Error() + "). To start with a new ID, remove its \"identity_key_dpapi\" line")
	}
	return len(c.IdentityKey) > 0, nil
}

func (c Config) updateCheckOn() bool { return !c.NoUpdateCheck }

func configDir() (string, error) {
	if d := os.Getenv("MYDESK_CONFIG_DIR"); d != "" { // portable / testing
		return d, os.MkdirAll(d, 0o700)
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "MyDesk")
	if profileName != "" {
		dir = filepath.Join(dir, "profiles", profileName)
	}
	return dir, os.MkdirAll(dir, 0o700)
}

func loadConfig(dir string) (*Config, error) {
	c := &Config{path: filepath.Join(dir, "config.json")}
	data, err := os.ReadFile(c.path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, c); err != nil {
		return nil, errors.New("config.json is corrupt: " + err.Error())
	}
	if len(c.IdentityKeyDP) > 0 {
		c.IdentityKey, c.keyErr = unprotectSecret(c.IdentityKeyDP)
	}
	c.passPlain = len(c.PassHash) > 0
	if len(c.PassHashDP) > 0 {
		// Another account's or PC's hash can't be used here: no password then
		// (unattended access off) until one is set again.
		if h, err := unprotectSecret(c.PassHashDP); err == nil {
			c.PassHash = h
		} else {
			c.PassHash, c.Salt, c.Iter = nil, nil, 0
		}
		c.PassHashDP = nil
	}
	if len(c.TOTPDP) > 0 {
		if c.totp, err = openTOTP(c.TOTPDP); err != nil {
			c.PassHash, c.Salt, c.Iter = nil, nil, 0 // the password alone must not be enough
		}
	}
	c.Trusted = liveTrusted(c.Trusted, time.Now().Unix()) // expiry is wall clock: drop what ran out while we were off
	return c, nil
}

func (c *Config) save() (err error) {
	out := *c // the identity key is written encrypted; a key we can't decrypt stays as it was
	if len(c.IdentityKey) > 0 {
		blob, err := protectSecret(c.IdentityKey, isMachineConfig(c.path))
		if err != nil {
			return errors.New("encrypt the device key: " + err.Error())
		}
		out.IdentityKey, out.IdentityKeyDP = nil, blob
	}
	if len(c.PassHash) > 0 {
		blob, err := protectSecret(c.PassHash, isMachineConfig(c.path))
		if err != nil {
			return errors.New("encrypt the password hash: " + err.Error())
		}
		out.PassHash, out.PassHashDP = nil, blob
	}
	if out.TOTPDP, err = sealTOTP(c.totp, isMachineConfig(c.path)); err != nil {
		return errors.New("encrypt the two-step secret: " + err.Error())
	}
	data, err := json.MarshalIndent(&out, "", "  ")
	if err != nil {
		return err
	}
	// A unique temp file in the same folder (it inherits the folder's ACL):
	// two writers never share one.
	f, err := os.CreateTemp(filepath.Dir(c.path), "config-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	// On Windows the rename fails while another process (the service helper,
	// an antivirus scan) has config.json open for reading; that is brief.
	for i := 0; ; i++ {
		err = os.Rename(tmp, c.path)
		if err == nil || i >= 20 || !errors.Is(err, os.ErrPermission) {
			if err != nil {
				os.Remove(tmp)
			}
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// updateConfigFile is one locked load -> modify -> save of the config in dir
// (command-line changes; the running app uses authManager.update). fn
// reports whether it changed anything; the result is the config as saved.
func updateConfigFile(dir string, fn func(c *Config) (changed bool, err error)) (*Config, error) {
	unlock, err := lockConfigDir(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	c, err := loadConfig(dir)
	if err != nil {
		return nil, err
	}
	changed, err := fn(c)
	if err != nil {
		return nil, err
	}
	if changed {
		if err := c.save(); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func (c *Config) hasPassword() bool { return len(c.PassHash) > 0 && len(c.Salt) > 0 }

func (c *Config) setPassword(pw string) error {
	if len(pw) < 10 {
		return errors.New("password must be at least 10 characters")
	}
	if weakPassword(pw) {
		return errWeakPassword
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	h, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Iterations, 32)
	if err != nil {
		return err
	}
	c.setPassHash(h, salt)
	return nil
}

func (c *Config) setPassHash(h, salt []byte) {
	c.PassHash, c.Salt, c.Iter = h, salt, pbkdf2Iterations
	c.Trusted = dropPasswordTrust(c.Trusted) // devices remembered with the old password lose their trust
}

func (c *Config) checkPassword(pw string) bool {
	if !c.hasPassword() || c.Iter < 1 {
		return false
	}
	h, err := pbkdf2.Key(sha256.New, pw, c.Salt, c.Iter, len(c.PassHash))
	return err == nil && subtle.ConstantTimeCompare(h, c.PassHash) == 1
}

// randomPassword returns a readable random password (no 0/O/1/l/I).
func randomPassword(n int) string {
	const alphabet = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[randIntn(len(alphabet))]
	}
	return string(b)
}

func randIntn(n int) int {
	var b [1]byte
	limit := 256 - 256%n // rejection sampling avoids modulo bias
	for {
		if _, err := rand.Read(b[:]); err != nil {
			panic(err)
		}
		if int(b[0]) < limit {
			return int(b[0]) % n
		}
	}
}
