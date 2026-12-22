package main

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// scratchAutostart points autostart at a scratch Run key and task name.
func scratchAutostart(t *testing.T) {
	t.Helper()
	oldKey, oldFmt := autostartKeyPath, autostartTaskFmt
	autostartKeyPath = `Software\MyDeskTest\Run`
	autostartTaskFmt = "MyDeskTest autostart (%s)"
	t.Cleanup(func() {
		if name, err := autostartTaskName(); err == nil && autostartTaskExists() {
			_ = schtasks("/delete", "/tn", name, "/f")
		}
		autostartKeyPath, autostartTaskFmt = oldKey, oldFmt
		registry.DeleteKey(registry.CURRENT_USER, `Software\MyDeskTest\Run`)
		registry.DeleteKey(registry.CURRENT_USER, `Software\MyDeskTest`)
	})
}

func setLegacyRun(t *testing.T, v string) {
	t.Helper()
	k, _, err := registry.CreateKey(registry.CURRENT_USER, autostartKeyPath, registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	if err := k.SetStringValue(autostartValue, v); err != nil {
		t.Fatal(err)
	}
}

func TestAutostartTaskXML(t *testing.T) {
	x := autostartTaskXML("S-1-5-21-1-2-3-1001", `C:\A&B <x>\mydesk.exe`)
	for _, want := range []string{
		`<UserId>S-1-5-21-1-2-3-1001</UserId><Delay>PT10S</Delay>`,
		`<Command>C:\A&amp;B &lt;x&gt;\mydesk.exe</Command><Arguments>--minimized</Arguments>`,
		`<WorkingDirectory>C:\A&amp;B &lt;x&gt;</WorkingDirectory>`,
		`<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>`, // never killed after 72 h
		`<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>`,
		`<Priority>5</Priority>`, // the default 7 is below normal
		`<LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel>`,
	} {
		if !strings.Contains(x, want) {
			t.Errorf("task XML lacks %s", want)
		}
	}
}

func TestAutostartTask(t *testing.T) {
	scratchAutostart(t)

	if autostartEnabled() {
		t.Fatal("enabled before anything was set")
	}
	if err := setAutostart(false); err != nil { // removing what isn't there is fine
		t.Fatalf("disable when absent: %v", err)
	}
	setLegacyRun(t, `"C:\old\mydesk.exe" --minimized`)
	if !autostartEnabled() {
		t.Fatal("a legacy Run entry should count as enabled")
	}
	if err := setAutostart(true); err != nil {
		t.Fatal(err)
	}
	if !autostartTaskExists() {
		t.Fatal("no logon task after setAutostart(true)")
	}
	if _, ok := legacyRunValue(); ok {
		t.Error("setAutostart(true) left the legacy Run entry")
	}
	if !autostartEnabled() {
		t.Fatal("not enabled after setAutostart(true)")
	}
	if err := setAutostart(false); err != nil {
		t.Fatal(err)
	}
	if autostartEnabled() || autostartTaskExists() {
		t.Error("still enabled after setAutostart(false)")
	}
}

func TestMigrateAutostart(t *testing.T) {
	scratchAutostart(t)
	logf := func(string, ...any) {}

	setLegacyRun(t, `"C:\some other copy\mydesk.exe" --minimized`)
	migrateAutostart(logf)
	if autostartTaskExists() {
		t.Fatal("migrated another copy's Run entry")
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	setLegacyRun(t, `"`+exe+`" --minimized`)
	migrateAutostart(logf)
	if !autostartTaskExists() {
		t.Fatal("own Run entry was not moved to a logon task")
	}
	if _, ok := legacyRunValue(); ok {
		t.Error("own Run entry still there after migration")
	}
}

func TestSingleInstance(t *testing.T) {
	oldM, oldE := singleMutexName, singleEventName
	singleMutexName, singleEventName = `Local\MyDesk.Test.Mutex`, `Local\MyDesk.Test.Show`
	defer func() { singleMutexName, singleEventName = oldM, oldE }()

	first, _ := acquireSingleInstance(true)
	if !first {
		t.Fatal("first acquire should win")
	}
	second, _ := acquireSingleInstance(true)
	if second {
		t.Error("second acquire should lose")
	}
}
