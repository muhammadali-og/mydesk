package main

import (
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestAutostartRegistry(t *testing.T) {
	old := autostartKeyPath
	autostartKeyPath = `Software\MyDeskTest\Run`
	defer func() {
		autostartKeyPath = old
		registry.DeleteKey(registry.CURRENT_USER, `Software\MyDeskTest\Run`)
		registry.DeleteKey(registry.CURRENT_USER, `Software\MyDeskTest`)
	}()

	if autostartEnabled() {
		t.Fatal("enabled before anything was set")
	}
	if err := setAutostart(false); err != nil { // removing a missing value is fine
		t.Fatalf("disable when absent: %v", err)
	}
	if err := setAutostart(true); err != nil {
		t.Fatal(err)
	}
	if !autostartEnabled() {
		t.Fatal("not enabled after setAutostart(true)")
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, autostartKeyPath, registry.QUERY_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	v, _, err := k.GetStringValue(autostartValue)
	k.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(v, `"`) || !strings.HasSuffix(v, `" --minimized`) {
		t.Errorf("Run value = %q, want \"<exe>\" --minimized", v)
	}
	if err := setAutostart(false); err != nil {
		t.Fatal(err)
	}
	if autostartEnabled() {
		t.Error("still enabled after setAutostart(false)")
	}
}

func TestSingleInstance(t *testing.T) {
	oldM, oldE := singleMutexName, singleEventName
	singleMutexName, singleEventName = `Local\MyDesk.Test.Mutex`, `Local\MyDesk.Test.Show`
	defer func() { singleMutexName, singleEventName = oldM, oldE }()

	first, _ := acquireSingleInstance()
	if !first {
		t.Fatal("first acquire should win")
	}
	second, _ := acquireSingleInstance()
	if second {
		t.Error("second acquire should lose")
	}
}
