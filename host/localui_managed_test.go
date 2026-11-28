package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Review finding: in service mode the user-run control window may reject a
// request but not grant one (only the SYSTEM-owned prompt may).
func TestManagedControlWindowCannotGrant(t *testing.T) {
	srv := testServer()
	srv.managed = true
	u := &localUI{srv: srv}
	post := func(h http.HandlerFunc, body, rid string) int {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		r.SetPathValue("rid", rid)
		r.SetPathValue("sid", rid)
		w := httptest.NewRecorder()
		h(w, r)
		return w.Code
	}
	for _, a := range []string{"accept", "view"} {
		if c := post(u.handlePending, `{"action":"`+a+`"}`, "x"); c != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", a, c)
		}
	}
	if c := post(u.handlePending, `{"action":"reject"}`, "gone"); c != http.StatusNotFound {
		t.Errorf("reject: status %d, want 404 (allowed, but no such request)", c)
	}
	if c := post(u.handlePassword, `{"password":"0123456789ab"}`, ""); c != http.StatusForbidden {
		t.Errorf("password: status %d, want 403", c)
	}
	if c := post(u.handleSettings, `{"server_url":"https://evil.test"}`, ""); c != http.StatusForbidden {
		t.Errorf("settings: status %d, want 403", c)
	}
}
