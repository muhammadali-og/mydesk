package main

// Two-step codes for the unattended password (PROTOCOL_V2 B3c): the 6-digit
// code of an authenticator app (RFC 6238, SHA-1, 30 s) or a one-time backup
// code. Everything stays on this PC; there is no server involved.

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	totpStep    = 30
	backupCodes = 8
)

// totpConfig is stored DPAPI-encrypted (Config.TOTPDP). Never mutated in
// place: configs are shared copies.
type totpConfig struct {
	Secret []byte   `json:"secret"`
	Backup []string `json:"backup,omitempty"` // SHA-256 (hex) of the unused backup codes
}

var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

func newTOTPSecret() []byte {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func totpCode(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	m := hmac.New(sha1.New, secret)
	m.Write(msg[:])
	h := m.Sum(nil)
	o := h[len(h)-1] & 0xf
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(h[o:])&0x7fffffff)%1_000_000)
}

// matchTOTP returns the time step code belongs to: now, or one step either
// side for clocks that are a little off. Steps up to last were used already.
func matchTOTP(secret []byte, code string, now time.Time, last int64) (int64, bool) {
	cur, found := now.Unix()/totpStep, int64(-1)
	for s := cur - 1; s <= cur+1; s++ {
		if subtle.ConstantTimeCompare([]byte(totpCode(secret, s)), []byte(code)) == 1 && s > last {
			found = s
		}
	}
	return found, found >= 0
}

// totpURI is what the authenticator app reads from the QR code. The name is
// cut so the text always fits the QR size clientweb/qr.js draws.
func totpURI(secret []byte, name string) string {
	rs := []rune(name)
	for len(rs) > 0 && len(url.PathEscape(string(rs))) > 48 {
		rs = rs[:len(rs)-1]
	}
	return "otpauth://totp/MyDesk:" + url.PathEscape(string(rs)) + "?secret=" + base32NoPad.EncodeToString(secret) + "&issuer=MyDesk"
}

// newBackupCodes returns the codes to show once and the hashes to keep.
func newBackupCodes() (codes, hashes []string) {
	for range backupCodes {
		c := randomFrom(supportAlphabet, 10)
		codes = append(codes, c[:5]+"-"+c[5:])
		hashes = append(hashes, backupHash(c))
	}
	return codes, hashes
}

func backupHash(code string) string {
	h := sha256.Sum256([]byte(code))
	return hex.EncodeToString(h[:])
}

// cleanCode drops the spaces and dashes people type.
func cleanCode(s string) string {
	return strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(s))
}

// checkSecondStep checks a code typed next to a correct password. backup is
// the hash of the backup code it used up. Call from an attempt() check: it
// needs loginMu, which also makes each code work only once.
func (a *authManager) checkSecondStep(t *totpConfig, code string) (backup string, ok bool) {
	code = cleanCode(code)
	if len(code) == 6 {
		step, ok := matchTOTP(t.Secret, code, a.now(), a.totpLast)
		if ok {
			a.totpLast = step
		}
		return "", ok
	}
	h := backupHash(code)
	for _, b := range t.Backup {
		if b == h && !a.backupUsed[h] {
			if a.backupUsed == nil {
				a.backupUsed = map[string]bool{}
			}
			a.backupUsed[h] = true
			return h, true
		}
	}
	return "", false
}

// dropBackup removes a used backup code from the config.
func (a *authManager) dropBackup(hash string) error {
	return a.update(func(c *Config) error {
		if c.totp == nil {
			return nil
		}
		t := &totpConfig{Secret: c.totp.Secret}
		for _, b := range c.totp.Backup {
			if b != hash {
				t.Backup = append(t.Backup, b)
			}
		}
		c.totp = t
		return nil
	})
}

var errTOTPNeedsPassword = errors.New("Set an unattended password first: the code is asked for together with it.")
var errTOTPCode = errors.New("That code doesn't match. Make sure the clock is right on both devices, then try the newest code.")

// enableTOTP turns two-step codes on once code proves the app has secret,
// and returns the backup codes to show.
func (a *authManager) enableTOTP(secret []byte, code string) (codes []string, err error) {
	step, ok := matchTOTP(secret, cleanCode(code), a.now(), 0)
	if !ok {
		return nil, errTOTPCode
	}
	codes, hashes := newBackupCodes()
	err = a.update(func(c *Config) error {
		if !c.hasPassword() {
			return errTOTPNeedsPassword
		}
		c.totp = &totpConfig{Secret: secret, Backup: hashes}
		a.totpLast = step // update holds loginMu
		return nil
	})
	if err != nil {
		return nil, err
	}
	return codes, nil
}

func (c Config) backupLeft() int {
	if c.totp == nil {
		return 0
	}
	return len(c.totp.Backup)
}

func (a *authManager) disableTOTP() error {
	return a.update(func(c *Config) error { c.totp = nil; return nil })
}

func sealTOTP(t *totpConfig, machine bool) ([]byte, error) {
	if t == nil {
		return nil, nil
	}
	b, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	return protectSecret(b, machine)
}

func openTOTP(blob []byte) (*totpConfig, error) {
	b, err := unprotectSecret(blob)
	if err != nil {
		return nil, err
	}
	t := &totpConfig{}
	if err := json.Unmarshal(b, t); err != nil {
		return nil, err
	}
	if len(t.Secret) < 10 {
		return nil, errors.New("two-step secret is too short")
	}
	return t, nil
}

// totpChanged: switched on, off or to another secret (not a used backup code).
func totpChanged(old, cur Config) bool {
	if old.totp == nil || cur.totp == nil {
		return old.totp != cur.totp
	}
	return !bytes.Equal(old.totp.Secret, cur.totp.Secret)
}

// totpCLI is `mydesk [-machine] -totp on|off`: the only way to set up
// two-step codes for the installed service.
func totpCLI(dir, sw string, in io.Reader, out io.Writer) error {
	on, err := parseOnOff("totp", sw)
	if err != nil {
		return err
	}
	c, err := loadConfig(dir)
	if err != nil {
		return err
	}
	a := newAuthManager(c)
	if !on {
		if err := a.disableTOTP(); err != nil {
			return err
		}
		fmt.Fprintln(out, "Two-step codes are off.")
		return nil
	}
	if !c.hasPassword() {
		return errTOTPNeedsPassword
	}
	name := c.DeviceName
	if name == "" {
		name, _ = os.Hostname()
	}
	secret := newTOTPSecret()
	fmt.Fprintln(out, "Scan this with your authenticator app:")
	printQR(out, totpURI(secret, name))
	fmt.Fprintf(out, "\nOr type this key into the app: %s\n\nCode the app shows now: ", base32NoPad.EncodeToString(secret))
	line, _ := bufio.NewReader(in).ReadString('\n')
	codes, err := a.enableTOTP(secret, strings.TrimSpace(line))
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "Two-step codes are on. Keep these backup codes somewhere safe; each works once:")
	for _, c := range codes {
		fmt.Fprintln(out, "  "+c)
	}
	return nil
}
