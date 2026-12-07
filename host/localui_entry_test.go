package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A browser window (the service's control window) opens url(): the token
// becomes a strict, HttpOnly cookie that only the app's own pages may use.
func TestBrowserWindowGetsTheFullAppWithACookie(t *testing.T) {
	u := testUI(t)
	h := u.routes()
	base := "http://" + u.addr

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, base+"/ui/?t=wrong", nil))
	if w.Code != http.StatusUnauthorized || len(w.Result().Cookies()) != 0 {
		t.Fatalf("bad token: %d %v", w.Code, w.Result().Cookies())
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, base+"/ui/?t="+u.token, nil))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/app/" {
		t.Fatalf("entry: %d %q", w.Code, w.Header().Get("Location"))
	}
	cs := w.Result().Cookies()
	if len(cs) != 1 || cs[0].Value != u.token || !cs[0].HttpOnly || cs[0].SameSite != http.SameSiteStrictMode || cs[0].Path != "/" {
		t.Fatalf("cookie: %+v", cs)
	}
	cookie := cs[0]

	state := func(site string, c *http.Cookie) int {
		r := httptest.NewRequest(http.MethodGet, base+"/ui/api/state", nil)
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		if c != nil {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := state("same-origin", cookie); c != http.StatusOK {
		t.Errorf("the app's own page: %d", c)
	}
	for _, site := range []string{"", "same-site", "cross-site", "none"} {
		if c := state(site, cookie); c != http.StatusUnauthorized {
			t.Errorf("cookie with Sec-Fetch-Site %q: %d, want 401", site, c)
		}
	}
	if c := state("same-origin", &http.Cookie{Name: cookie.Name, Value: "guess"}); c != http.StatusUnauthorized {
		t.Errorf("wrong cookie: %d", c)
	}
	if c := state("same-origin", nil); c != http.StatusUnauthorized {
		t.Errorf("no cookie: %d", c)
	}
}
