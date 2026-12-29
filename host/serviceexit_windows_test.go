package main

import (
	"os"
	"os/exec"
	"path/filepath"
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

// Two updates in a row, while a window of each version before still runs.
func TestCopyExeTwice(t *testing.T) {
	src := filepath.Join(os.Getenv("SystemRoot"), "System32", "PING.EXE")
	dst := filepath.Join(t.TempDir(), "mydesk.exe")
	for i := 0; i < 3; i++ {
		if err := copyExe(src, dst); err != nil {
			t.Fatalf("copy %d: %v", i+1, err)
		}
		cmd := exec.Command(dst, "-n", "60", "127.0.0.1")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { cmd.Process.Kill(); cmd.Wait() }()
	}
	if old, _ := filepath.Glob(dst + ".old*"); len(old) != 2 {
		t.Errorf("kept %v", old)
	}
}
