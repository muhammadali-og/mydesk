package main

// Changing the settings of service mode from the window. They are machine
// wide, so an administrator has to approve: the window's process (which runs
// as the signed-in user) checks the change, writes it to a file and runs
// `mydesk.exe -machine -apply <file> -apply-sum <SHA-256>` through a UAC
// prompt. The checksum is part of what was approved, so another program of
// that user can't swap the file. A password only leaves the window's process
// as the salted hash the config stores.

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	machinePatchMax = 64 << 10
	patchFiles      = "mydesk-settings-*"
)

var errPatch = errors.New("the settings file is damaged")

type machinePatch struct {
	Settings *settingsPatch `json:"settings,omitempty"`
	PassHash []byte         `json:"pass_hash,omitempty"`
	Salt     []byte         `json:"salt,omitempty"`
	TOTP     *totpConfig    `json:"totp,omitempty"`
	TOTPOff  bool           `json:"totp_off,omitempty"`
}

func (p *machinePatch) apply(c *Config) error {
	if p.PassHash != nil {
		if len(p.PassHash) != 32 || len(p.Salt) != 16 {
			return errPatch
		}
		c.setPassHash(p.PassHash, p.Salt)
	}
	if p.TOTP != nil {
		if !c.hasPassword() {
			return errTOTPNeedsPassword
		}
		if len(p.TOTP.Secret) < 10 {
			return errPatch
		}
		c.totp = p.TOTP
	}
	if p.TOTPOff {
		c.totp = nil
	}
	if p.Settings != nil {
		return p.Settings.apply(c)
	}
	return nil
}

// write stores the change for the elevated process.
func (p *machinePatch) write(dir string) (path, sum string, err error) {
	b, err := json.Marshal(p)
	if err != nil {
		return "", "", err
	}
	f, err := os.CreateTemp(dir, patchFiles)
	if err != nil {
		return "", "", err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	h := sha256.Sum256(b)
	return f.Name(), hex.EncodeToString(h[:]), err
}

// dropPatches removes files left by a window that ended while Windows asked.
func dropPatches(dir string) {
	old, _ := filepath.Glob(filepath.Join(dir, patchFiles))
	for _, f := range old {
		os.Remove(f)
	}
}

// applyMachinePatch is `-machine -apply`, running as administrator.
func applyMachinePatch(dir, path, sum string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, machinePatchMax))
	if err != nil {
		return err
	}
	h := sha256.Sum256(b)
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(h[:])), []byte(sum)) != 1 {
		return errPatch
	}
	p := &machinePatch{}
	if err := json.Unmarshal(b, p); err != nil {
		return errPatch
	}
	_, err = updateConfigFile(dir, func(c *Config) (bool, error) { return true, p.apply(c) })
	return err
}

// machineSettings answers the window's settings calls in service mode.
type machineSettings struct {
	elevate func(*machinePatch) error // asks Windows for approval and applies it
	name    func() string             // this PC's name, for the authenticator app
	inUse   func() bool               // someone is connected
	direct  http.Handler              // the helper, for what needs no approval
	busy    sync.Mutex
	secret  []byte // two-step codes being set up
}

func (m *machineSettings) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /ui/api/password", m.handlePassword)
	mux.HandleFunc("POST /ui/api/settings", m.handleSettings)
	mux.HandleFunc("POST /ui/api/totp", m.handleTOTP)
}

// save checks p, has it applied and answers ok when it was.
func (m *machineSettings) save(w http.ResponseWriter, p *machinePatch, ok any) bool {
	// A viewer can click the UAC prompt too: a helper for one session must not
	// leave with a password that lasts, or with more rights for one it knows.
	if (p.Settings == nil || p.Settings.UnattendedAdmin != nil && *p.Settings.UnattendedAdmin) && m.inUse() {
		writeErr(w, http.StatusConflict, "Someone is connected to this PC. Disconnect them first, then change this.")
		return false
	}
	if err := p.apply(&Config{PassHash: []byte{0}, Salt: []byte{0}}); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return false
	}
	if err := m.elevate(p); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return false
	}
	writeJSON(w, http.StatusOK, ok)
	return true
}

func (m *machineSettings) lock(w http.ResponseWriter) bool {
	if !m.busy.TryLock() {
		writeErr(w, http.StatusConflict, "Already waiting for administrator approval: answer the Windows prompt on this PC.")
		return false
	}
	return true
}

func (m *machineSettings) handlePassword(w http.ResponseWriter, r *http.Request) {
	var body struct{ Password string }
	if decodeBody(r, &body) != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	var c Config
	if err := c.setPassword(body.Password); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if m.lock(w) {
		defer m.busy.Unlock()
		m.save(w, &machinePatch{PassHash: c.PassHash, Salt: c.Salt}, map[string]bool{"ok": true})
	}
}

func (m *machineSettings) handleSettings(w http.ResponseWriter, r *http.Request) {
	s := &settingsPatch{}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, machinePatchMax))
	r.Body = io.NopCloser(bytes.NewReader(b))
	if err != nil || decodeBody(r, s) != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if s.onlyName() {
		r.Body = io.NopCloser(bytes.NewReader(b))
		m.direct.ServeHTTP(w, r)
		return
	}
	if m.lock(w) {
		defer m.busy.Unlock()
		m.save(w, &machinePatch{Settings: s}, map[string]bool{"ok": true})
	}
}

// handleTOTP is localUI.handleTOTP for service mode.
func (m *machineSettings) handleTOTP(w http.ResponseWriter, r *http.Request) {
	var body struct{ Action, Code string }
	if decodeBody(r, &body) != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if !m.lock(w) {
		return
	}
	defer m.busy.Unlock()
	switch body.Action {
	case "begin":
		m.secret = newTOTPSecret()
		writeJSON(w, http.StatusOK, map[string]string{
			"secret": base32NoPad.EncodeToString(m.secret), "uri": totpURI(m.secret, m.name())})
	case "enable":
		if m.secret == nil {
			writeErr(w, http.StatusConflict, "Start the setup again.")
			return
		}
		if _, ok := matchTOTP(m.secret, cleanCode(body.Code), time.Now(), 0); !ok {
			writeErr(w, http.StatusBadRequest, errTOTPCode.Error())
			return
		}
		codes, hashes := newBackupCodes()
		if m.save(w, &machinePatch{TOTP: &totpConfig{Secret: m.secret, Backup: hashes}}, map[string]any{"backup": codes}) {
			m.secret = nil
		}
	case "disable":
		m.save(w, &machinePatch{TOTPOff: true}, map[string]bool{"ok": true})
	default:
		writeErr(w, http.StatusBadRequest, "bad request")
	}
}
