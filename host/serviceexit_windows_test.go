package main

import (
	"testing"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

func TestServiceStartWanted(t *testing.T) {
	const auto, manual, disabled = windows.SERVICE_AUTO_START, windows.SERVICE_DEMAND_START, windows.SERVICE_DISABLED
	for _, c := range []struct {
		on, known bool
		start     uint32
		want      svc.Cmd
	}{
		{true, true, auto, 0}, {true, true, manual, svcAuto}, {false, true, auto, svcManual}, {false, true, manual, 0},
		{false, false, auto, 0}, // nobody has set the switch yet
		{true, true, disabled, 0}, {false, true, disabled, 0},
	} {
		if got := serviceStartWanted(c.on, c.known, c.start); got != c.want {
			t.Errorf("on=%v known=%v start=%d: %d, want %d", c.on, c.known, c.start, got, c.want)
		}
	}
}
