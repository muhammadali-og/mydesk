package main

import (
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// scratchAutostart points autostart at a scratch Run key and task name.
func scratchAutostart(t *testing.T) {
	t.Helper()
	oldKey, oldNote, oldFmt := autostartKeyPath, autostartNotePath, autostartTaskFmt
	autostartKeyPath = `Software\MyDeskTest\Run`
	autostartNotePath = `Software\MyDeskTest\Note`
	autostartTaskFmt = "MyDeskTest autostart (%s)"
	t.Cleanup(func() {
		if name, err := autostartTaskName(); err == nil && autostartTaskExists() {
			_ = schtasks("/delete", "/tn", name, "/f")
		}
		autostartKeyPath, autostartNotePath, autostartTaskFmt = oldKey, oldNote, oldFmt
		registry.DeleteKey(registry.CURRENT_USER, `Software\MyDeskTest\Note`)
		registry.DeleteKey(registry.CURRENT_USER, `Software\MyDeskTest\Run`)
		registry.DeleteKey(registry.CURRENT_USER, `Software\MyDeskTest`)
	})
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

func setNote(t *testing.T, b []byte) {
	t.Helper()
	if err := setRegValue(autostartNotePath, func(k registry.Key) error { return k.SetBinaryValue(autostartValue, b) }); err != nil {
		t.Fatal(err)
	}
}

func TestAutostart(t *testing.T) {
	scratchAutostart(t)
	if on, known := autostartState(); on || known {
		t.Fatalf("before anything was set: on=%v known=%v", on, known)
	}
	if err := removeAutostart(); err != nil { // removing what isn't there is fine
		t.Fatal(err)
	}
	if err := setAutostart(true); err != nil {
		t.Fatal(err)
	}
	if !autostartEnabled() || autostartOff() || !autostartTaskExists() {
		t.Fatal("not on after setAutostart(true)")
	}
	// what Windows writes when the user turns the entry off or on in its list
	for first, on := range map[byte]bool{2: true, 6: true, 0: true, 3: false, 7: false, 1: false} {
		setNote(t, []byte{first, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
		if autostartEnabled() != on || autostartOff() == on {
			t.Errorf("note %d: enabled=%v, want %v", first, autostartEnabled(), on)
		}
	}
	if err := setAutostart(true); err != nil || !autostartEnabled() { // MyDesk's switch wins over an older note
		t.Fatalf("on again: %v", err)
	}
	if err := setAutostart(false); err != nil {
		t.Fatal(err)
	}
	if on, known := autostartState(); on || !known || !autostartOff() {
		t.Error("off must stay in Windows' list, switched off")
	}
	migrateAutostart(true, t.Logf)
	if autostartEnabled() {
		t.Error("an update switched it on again")
	}
	if err := removeAutostart(); err != nil {
		t.Fatal(err)
	}
	if _, known := autostartState(); known || autostartTaskExists() {
		t.Error("something is left after uninstalling")
	}
}

func TestMigrateAutostart(t *testing.T) {
	scratchAutostart(t)
	migrateAutostart(false, t.Logf)
	if _, known := autostartState(); known {
		t.Fatal("switched on without anyone asking")
	}
	migrateAutostart(true, t.Logf) // the service has always started with Windows
	if !autostartEnabled() {
		t.Fatal("not in the list after the update")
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
