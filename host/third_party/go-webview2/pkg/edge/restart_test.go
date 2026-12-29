//go:build windows

package edge

import (
	"testing"
	"time"
)

func TestRestartGuard(t *testing.T) {
	var g restartGuard
	now := time.Now()
	for i := 0; i < restartsMax; i++ {
		if !g.allow(now) {
			t.Fatalf("restart %d refused", i+1)
		}
	}
	if g.allow(now.Add(time.Second)) {
		t.Error("an engine that keeps ending is restarted for ever")
	}
	if !g.allow(now.Add(restartsIn + time.Second)) {
		t.Error("a later failure is not recovered from")
	}
}
