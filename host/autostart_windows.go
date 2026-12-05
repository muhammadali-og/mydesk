package main

// Start with Windows: HKCU\...\Run\MyDesk = "<exe>" --minimized (per user, no
// administrator rights needed). --minimized starts the app hidden in the tray.

import (
	"errors"
	"os"

	"golang.org/x/sys/windows/registry"
)

const autostartValue = "MyDesk"

// autostartKeyPath is a variable so tests can use a scratch subkey.
var autostartKeyPath = `Software\Microsoft\Windows\CurrentVersion\Run`

func autostartCommand() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return `"` + exe + `" --minimized`, nil
}

// autostartEnabled reports whether the Run entry exists.
func autostartEnabled() bool {
	if profileName != "" {
		return false
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, autostartKeyPath, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	_, _, err = k.GetStringValue(autostartValue)
	return err == nil
}

// setAutostart adds or removes the Run entry for the current user.
func setAutostart(on bool) error {
	if profileName != "" {
		return nil // test profiles never touch the Run key
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, autostartKeyPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !on {
		if err := k.DeleteValue(autostartValue); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
		return nil
	}
	cmd, err := autostartCommand()
	if err != nil {
		return err
	}
	return k.SetStringValue(autostartValue, cmd)
}
