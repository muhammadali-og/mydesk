package main

import (
	"fmt"
	"net/http"
	"testing"
)

// The control window can change how long a device is let in; behind a
// service (whose window runs with the user's rights) only to less.
func TestTrustRetime(t *testing.T) {
	for _, service := range []bool{false, true} {
		t.Run(fmt.Sprintf("service %v", service), func(t *testing.T) {
			var store *server
			var ui http.Handler
			if service {
				p := newServicePair(t)
				store, ui = p.svc, p.helperUI
			} else {
				store = testServer()
				ui = trustUI(store)
			}
			dev := newDevice(t)
			key := trustKey(b64.EncodeToString(dev.spki))
			now := store.auth.now().Unix()
			if err := store.grantTrust(&deviceKey{pub: b64.EncodeToString(dev.spki), spki: dev.spki, id: "1234567890"}, "Phone", fullPerms, 0, viaInteractive, nil); err != nil {
				t.Fatal(err)
			}
			set := func(days, want int) {
				t.Helper()
				if code, body := uiCall(t, ui, http.MethodPost, "/ui/api/trusted/"+key+"/until", fmt.Sprintf(`{"days":%d}`, days)); code != want {
					t.Fatalf("%d days: %d %v", days, code, body)
				}
			}
			until := func(want int64) {
				t.Helper()
				if got := store.auth.config().Trusted[0].Until; got < want || got > want+60 {
					t.Fatalf("until %d, want %d", got-now, want-now)
				}
			}
			set(30, http.StatusOK) // it had no expiry
			until(now + 30*86400)
			set(7, http.StatusOK)
			until(now + 7*86400)
			set(5, http.StatusBadRequest)
			longer := http.StatusOK
			if service {
				longer = http.StatusBadRequest
			}
			set(90, longer)
			set(-1, longer)
			if service {
				until(now + 7*86400)
			} else {
				until(0)
			}
			key = "0123456789abcdef"
			set(1, http.StatusNotFound)
			key = "nonsense"
			set(1, http.StatusBadRequest)
		})
	}
}
