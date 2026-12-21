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
	PassHash []byte `json:"pass_hash"`
	Salt     []byte `json:"salt"`
	Iter     int    `json:"iter"`

	// v2: network identity and rendezvous server
	IdentityKey   []byte `json:"identity_key,omitempty"` // PKCS#8 ECDSA P-256
	DeviceID      string `json:"device_id,omitempty"`    // assigned by the server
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

	// trusted devices (trust.go, PROTOCOL_V2 B3b). Never mutated in place.
	TrustOff          bool            `json:"trust_off,omitempty"`           // "Allow trusted devices" switched off (default on)
	TrustRemember     bool            `json:"trust_remember,omitempty"`      // password sign-ins may remember the device (default off)
	TrustRememberDays *int            `json:"trust_remember_days,omitempty"` // nil = 30; 0 = no expiry
	Trusted           []trustedDevice `json:"trusted,omitempty"`

	NoUpdateCheck bool `json:"no_update_check,omitempty"` // "Check for updates" switched off (default on); update.go

	path string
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
	c.Trusted = liveTrusted(c.Trusted, time.Now().Unix()) // expiry is wall clock: drop what ran out while we were off
	return c, nil
}

func (c *Config) save() error {
	data, err := json.MarshalIndent(c, "", "  ")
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
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	h, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Iterations, 32)
	if err != nil {
		return err
	}
	c.PassHash, c.Salt, c.Iter = h, salt, pbkdf2Iterations
	c.Trusted = dropPasswordTrust(c.Trusted) // devices remembered with the old password lose their trust
	return nil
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
