package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestSemver(t *testing.T) {
	for _, c := range []struct {
		latest, cur string
		newer       bool
	}{
		{"v3.1.0", "3.0.0", true}, {"3.0.1", "3.0.0", true}, {"v4.0.0", "3.9.9", true},
		{"v3.10.0", "3.9.0", true}, // numeric, not lexical
		{"v3.0.0", "3.0.0", false}, {"v2.9.9", "3.0.0", false},
		{"v3.1.0-rc1", "3.0.0", false}, {"latest", "3.0.0", false}, {"", "3.0.0", false}, {"v3.1", "3.0.0", false},
		{"v3.1.0", "dev", false},
	} {
		if got := semverNewer(c.latest, c.cur); got != c.newer {
			t.Errorf("semverNewer(%q,%q)=%v, want %v", c.latest, c.cur, got, c.newer)
		}
	}
}

// The build injects the version from the installer script; they must stay in step.
func TestVersionMatchesInstaller(t *testing.T) {
	b, err := os.ReadFile("../installer/mydesk.iss")
	if err != nil {
		t.Skip(err)
	}
	m := regexp.MustCompile(`#define AppVersion "([^"]+)"`).FindSubmatch(b)
	if m == nil || string(m[1]) != version {
		t.Fatalf("host version %q != installer AppVersion %q", version, m)
	}
}

func releaseServer(t *testing.T, status int, body string, ua *string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ua != nil {
			*ua = r.Header.Get("User-Agent")
		}
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
}

func rel(tag, notes string) string {
	b, _ := json.Marshal(map[string]any{"tag_name": tag, "body": notes, "html_url": releasePrefix + "releases/tag/" + tag})
	return string(b)
}

func TestFetchUpdate(t *testing.T) {
	long := strings.Repeat("x", updateNotesMax*2)
	for _, c := range []struct {
		name   string
		status int
		body   string
		want   string // version, "" = none
		isErr  bool
	}{
		{"newer", 200, rel("v3.1.0", "fixes"), "3.1.0", false},
		{"same", 200, rel("v3.0.0", ""), "", false},
		{"older", 200, rel("v2.0.0", ""), "", false},
		{"malformed tag", 200, rel("nightly", ""), "", false},
		{"bad json", 200, "<html>", "", true},
		{"server error", 500, "oops", "", true},
		{"rate limit", 403, `{"message":"API rate limit exceeded"}`, "", true},
		{"no release", 404, "{}", "", true},
		{"foreign url", 200, `{"tag_name":"v9.0.0","html_url":"https://evil.test/x"}`, "", true},
		{"prerelease", 200, `{"tag_name":"v9.0.0","prerelease":true,"html_url":"` + releasePrefix + `x"}`, "", false},
	} {
		var ua string
		srv := releaseServer(t, c.status, c.body, &ua)
		info, err := fetchUpdate(context.Background(), srv.Client(), srv.URL, "3.0.0")
		srv.Close()
		if (err != nil) != c.isErr {
			t.Errorf("%s: err=%v", c.name, err)
		}
		if got := ""; info != nil {
			got = info.Version
			if got != c.want {
				t.Errorf("%s: version %q, want %q", c.name, got, c.want)
			}
		} else if c.want != "" {
			t.Errorf("%s: no update, want %s", c.name, c.want)
		}
		if ua != "MyDesk-update-check" {
			t.Errorf("%s: User-Agent %q", c.name, ua)
		}
	}
	srv := releaseServer(t, 200, rel("v3.1.0", long), nil)
	defer srv.Close()
	info, _ := fetchUpdate(context.Background(), srv.Client(), srv.URL, "3.0.0")
	if info == nil || len(info.Notes) > updateNotesMax+4 {
		t.Fatalf("notes not capped: %v", info)
	}
}

func TestStateExposesUpdateOnlyWhenNewer(t *testing.T) {
	srv := testServer()
	u := &localUI{srv: srv, upd: &updateChecker{}}
	state := func() map[string]any {
		w := httptest.NewRecorder()
		u.handleState(w, httptest.NewRequest(http.MethodGet, "/", nil))
		var m map[string]any
		json.Unmarshal(w.Body.Bytes(), &m)
		return m
	}
	if _, ok := state()["update"]; ok {
		t.Fatal("update shown before any check")
	}
	// same version: checker finds nothing
	api := releaseServer(t, 200, rel("v"+version, ""), nil)
	defer api.Close()
	u.upd = &updateChecker{url: api.URL, current: version, client: api.Client()}
	u.upd.run(t.Logf)
	if _, ok := state()["update"]; ok {
		t.Fatal("update shown for the same version")
	}
	// newer
	api2 := releaseServer(t, 200, rel("v99.0.0", "notes"), nil)
	defer api2.Close()
	u.upd = &updateChecker{url: api2.URL, current: version, client: api2.Client()}
	u.upd.run(t.Logf)
	up, _ := state()["update"].(map[string]any)
	if up["version"] != "99.0.0" || up["notes"] != "notes" || !strings.HasPrefix(up["url"].(string), releasePrefix) {
		t.Fatalf("update = %v", up)
	}
	// switched off: hidden
	u.handleUpdateAuto(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"on":false}`)))
	if _, ok := state()["update"]; ok {
		t.Fatal("update shown with the check switched off")
	}
	// at most once per 24 h; a failure keeps the earlier result and is logged once
	c := &updateChecker{url: api2.URL, current: version, client: api2.Client(), last: time.Now()}
	c.run(t.Logf)
	if c.get() != nil {
		t.Fatal("checked again within 24 h")
	}
}

func TestInstallUpdate(t *testing.T) {
	setup := []byte("installer bytes")
	sum := fmt.Sprintf("%x", sha256.Sum256(setup))
	body := func(name, prefix, digest string) string {
		return `{"tag_name":"v99.0.0","html_url":"https://github.com/muhammadali-og/mydesk/releases/tag/v99.0.0","assets":[{"name":"` + name +
			`","browser_download_url":"` + prefix + name + `","digest":"` + digest + `"}]}`
	}
	const good = "https://github.com/muhammadali-og/mydesk/releases/download/v99.0.0/"
	for _, c := range []struct {
		name, prefix, digest string
		ok                   bool
	}{
		{"MyDesk-Setup-99.0.0.exe", good, "sha256:" + sum, true},
		{"MyDesk-Setup-99.0.0.exe", good, "", false},
		{"MyDesk-Setup-99.0.0.exe", "https://example.com/", "sha256:" + sum, false},
		{"other.exe", good, "sha256:" + sum, false},
	} {
		srv := releaseServer(t, 200, body(c.name, c.prefix, c.digest), nil)
		info, err := fetchUpdate(context.Background(), srv.Client(), srv.URL, "3.0.0")
		srv.Close()
		if err != nil || info == nil || (info.setupURL != "") != c.ok {
			t.Errorf("%+v: %+v %v", c, info, err)
		}
	}

	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(setup) }))
	defer files.Close()
	dir := t.TempDir()
	info := &updateInfo{Version: "99.0.0", setupURL: files.URL, setupSum: sum}
	path, err := downloadSetup(context.Background(), files.Client(), info, dir)
	if got, _ := os.ReadFile(path); err != nil || !bytes.Equal(got, setup) {
		t.Fatalf("%q %v", got, err)
	}
	info.setupSum = strings.Repeat("0", 64)
	if path, err = downloadSetup(context.Background(), files.Client(), info, dir); err == nil {
		t.Errorf("started a file with the wrong checksum: %s", path)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("%d folders left, want only the good one", len(left))
	}
}

// "Check now" and the daily switch work in service mode without an
// administrator: the helper, whose own settings are read-only, saves the switch.
func TestUpdateCheckNowAndSwitchManaged(t *testing.T) {
	dir := t.TempDir()
	c, err := loadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	srv := &server{auth: newAuthManager(c), managed: true, logger: testServer().logger}
	srv.auth.readOnly = true
	reply := `{"tag_name":"v99.1.0","html_url":"` + releasePrefix + `releases/tag/v99.1.0"}`
	code := http.StatusOK
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code); io.WriteString(w, reply) }))
	defer gh.Close()
	u := &localUI{srv: srv, upd: &updateChecker{url: gh.URL, current: version, client: gh.Client()}}
	post := func(h http.HandlerFunc, body string) (int, string) {
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		return w.Code, w.Body.String()
	}

	for _, on := range []bool{false, true, false} {
		if st, b := post(u.handleUpdateAuto, fmt.Sprintf(`{"on":%v}`, on)); st != http.StatusOK {
			t.Fatalf("switch %v: %d %s", on, st, b)
		}
		saved, err := loadConfig(dir)
		if err != nil || saved.updateCheckOn() != on || srv.auth.config().updateCheckOn() != on {
			t.Fatalf("switch %v: saved %v, in use %v, %v", on, saved.updateCheckOn(), srv.auth.config().updateCheckOn(), err)
		}
	}
	if st, b := post(u.handleUpdateCheck, "{}"); st != http.StatusOK || !strings.Contains(b, `"latest":"99.1.0"`) {
		t.Errorf("check now: %d %s", st, b)
	}
	if up := u.updateState(); up == nil || up.Version != "99.1.0" {
		t.Errorf("the found update isn't offered while the daily check is off: %v", up)
	}
	code = http.StatusForbidden
	if st, _ := post(u.handleUpdateCheck, "{}"); st != http.StatusBadGateway || u.updateState() == nil {
		t.Errorf("a failed check: %d, still known: %v", st, u.updateState())
	}
}
