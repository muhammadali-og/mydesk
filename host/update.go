package main

// Update check: asks GitHub whether a newer release exists and tells the
// control window. On the user's click it downloads that release's installer,
// checks it against the SHA-256 GitHub lists for it, and starts it; Windows
// then asks for permission as for any installer.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// version is the app version; scripts/build.ps1 sets it from installer\mydesk.iss (-X main.version=...).
var version = "4.1.0"

const (
	releaseAPI      = "https://api.github.com/repos/muhammadali-og/mydesk/releases/latest"
	releasePrefix   = "https://github.com/muhammadali-og/mydesk/"
	updateEvery     = 24 * time.Hour
	updateFirstWait = 30 * time.Second
	updateNotesMax  = 4096
	updateSetupMax  = 200 << 20
)

type updateInfo struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	Notes   string `json:"notes"`

	setupURL, setupSum string // the installer and its SHA-256 (hex); "" = open the page instead
}

var semverRe = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

// parseSemver reads "3.2.0" or "v3.1.0"; anything else (pre-release suffixes included) is not a version.
func parseSemver(s string) (v [3]int, ok bool) {
	m := semverRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return v, false
	}
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func semverNewer(latest, current string) bool {
	l, ok1 := parseSemver(latest)
	c, ok2 := parseSemver(current)
	if !ok1 || !ok2 {
		return false
	}
	for i := range l {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	return false
}

// fetchUpdate returns the latest release when it is newer than current, else nil.
func fetchUpdate(ctx context.Context, client *http.Client, apiURL, current string) (*updateInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "MyDesk-update-check")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK { // 404 = no release yet; 403/429 = rate limit
		return nil, fmt.Errorf("update check: HTTP %d", resp.StatusCode)
	}
	var rel struct {
		Tag    string `json:"tag_name"`
		URL    string `json:"html_url"`
		Body   string `json:"body"`
		Draft  bool   `json:"draft"`
		Prerel bool   `json:"prerelease"`
		Assets []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rel); err != nil {
		return nil, err
	}
	if rel.Draft || rel.Prerel || !semverNewer(rel.Tag, current) {
		return nil, nil
	}
	if !strings.HasPrefix(rel.URL, releasePrefix) {
		return nil, errors.New("update check: unexpected release URL")
	}
	notes := rel.Body
	if len(notes) > updateNotesMax {
		notes = strings.ToValidUTF8(notes[:updateNotesMax], "") + "\u2026"
	}
	info := &updateInfo{Version: strings.TrimPrefix(strings.TrimSpace(rel.Tag), "v"), URL: rel.URL, Notes: notes}
	for _, a := range rel.Assets {
		sum, ok := strings.CutPrefix(a.Digest, "sha256:")
		if ok && len(sum) == 64 && a.Name == "MyDesk-Setup-"+info.Version+".exe" && strings.HasPrefix(a.URL, releasePrefix) {
			info.setupURL, info.setupSum = a.URL, sum
		}
	}
	return info, nil
}

// downloadSetup fetches the installer into a new folder under dir and returns
// its path. A file that doesn't match the published checksum is deleted.
func downloadSetup(ctx context.Context, client *http.Client, info *updateInfo, dir string) (path string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.setupURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "MyDesk-update-check")
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("The download failed. Check the internet connection and try again.")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("The download failed (HTTP %d). Try again later.", resp.StatusCode)
	}
	if old, _ := filepath.Glob(filepath.Join(dir, "MyDesk update *")); old != nil { // installers of earlier updates
		for _, d := range old {
			if st, err := os.Stat(d); err == nil && time.Since(st.ModTime()) > 24*time.Hour {
				os.RemoveAll(d)
			}
		}
	}
	if dir, err = os.MkdirTemp(dir, "MyDesk update "); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
		}
	}()
	path = filepath.Join(dir, "MyDesk-Setup-"+info.Version+".exe")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, updateSetupMax))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", errors.New("The download was interrupted. Try again.")
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), info.setupSum) {
		return "", errors.New("The downloaded file is damaged, so it was not started. Try again.")
	}
	return path, nil
}

// handleUpdateInstall downloads and starts the installer. Without a checksum
// to compare with it opens the release page, as "What's new" does.
func (u *localUI) handleUpdateInstall(w http.ResponseWriter, r *http.Request) {
	info := u.updateState()
	if info == nil || info.setupURL == "" {
		u.handleUpdateOpen(w, r)
		return
	}
	if !u.updating.CompareAndSwap(false, true) {
		writeErr(w, http.StatusConflict, "The update is already being downloaded.")
		return
	}
	defer u.updating.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	path, err := "", error(nil)
	fetch := func() {
		path, err = downloadSetup(ctx, &http.Client{Transport: u.upd.client.Transport}, info, userTempDir())
	}
	if u.srv.userFS == nil {
		fetch()
	} else if worker, werr := u.srv.userFS(); werr != nil { // service mode: the file belongs to the signed-in user
		err = werr
	} else {
		worker.do(fetch)
		worker.stop()
	}
	if err == nil {
		u.srv.logf("update: starting %s", path)
		err = u.start("explorer.exe", path) // like a double click: Windows asks for permission
	}
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true, "started": true})
}

type updateChecker struct {
	url, current string
	client       *http.Client
	mu           sync.Mutex
	info         *updateInfo
	last         time.Time
	warned       bool // used by run only
}

func newUpdateChecker() *updateChecker {
	return &updateChecker{url: releaseAPI, current: version, client: &http.Client{Timeout: 10 * time.Second}}
}

func (c *updateChecker) get() *updateInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info
}

// run checks if the last check is at least updateEvery old. Failures are silent (logged once).
func (c *updateChecker) run(logf func(string, ...any)) {
	c.mu.Lock()
	if time.Since(c.last) < updateEvery {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	if err := c.check(); err != nil && !c.warned {
		c.warned = true
		logf("%v", err)
	}
}

// check asks now. When it fails, what was known stays.
func (c *updateChecker) check() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := fetchUpdate(ctx, c.client, c.url, c.current)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last = time.Now()
	if err == nil {
		c.info = info
	}
	return err
}

// loop runs for the life of the process; the setting is re-read each hour so switching it on takes effect.
func (u *localUI) updateLoop() {
	time.Sleep(updateFirstWait)
	for {
		if u.srv.auth.config().updateCheckOn() {
			u.upd.run(u.srv.logf)
		}
		time.Sleep(time.Hour)
	}
}

// updateState is what the control window shows: nil unless a check found a newer version.
func (u *localUI) updateState() *updateInfo {
	if u.upd == nil {
		return nil
	}
	return u.upd.get()
}

// handleUpdateCheck is the "Check now" button.
func (u *localUI) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if err := u.upd.check(); err != nil {
		u.srv.logf("%v", err)
		writeErr(w, http.StatusBadGateway, "GitHub could not be reached. Check the internet connection and try again.")
		return
	}
	latest := version
	if info := u.updateState(); info != nil {
		latest = info.Version
	}
	writeJSON(w, http.StatusOK, map[string]string{"current": version, "latest": latest})
}

// saveOwn saves a setting that needs no administrator in service mode either.
func (u *localUI) saveOwn(set func(c *Config) error) error {
	if !u.srv.managed {
		return u.srv.auth.update(set)
	}
	_, err := updateConfigFile(filepath.Dir(u.srv.auth.cfgPath), func(c *Config) (bool, error) { return true, set(c) })
	if err == nil {
		u.srv.auth.refresh()
	}
	return err
}

// handleUpdateAuto switches the daily check. In service mode too it needs no
// administrator, unlike the settings in machinepatch.go: it only decides
// whether this window tells about new versions.
func (u *localUI) handleUpdateAuto(w http.ResponseWriter, r *http.Request) {
	var body struct{ On bool }
	if decodeBody(r, &body) != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if err := u.saveOwn(func(c *Config) error { c.NoUpdateCheck = !body.On; return nil }); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !body.On && u.upd != nil { // no more notices, unless "Check now" finds something
		u.upd.mu.Lock()
		u.upd.info = nil
		u.upd.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (u *localUI) handleUpdateOpen(w http.ResponseWriter, r *http.Request) {
	info := u.updateState()
	if info == nil {
		writeErr(w, http.StatusNotFound, "no update available")
		return
	}
	if err := u.openBrowser(info.URL); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
