package main

import (
	"errors"
	"regexp"
)

// profileName is set from --profile. A profile is a separate, isolated
// instance of the desktop app (own config, mutex, UI port, no autostart) so
// two GUIs can run on one PC for testing.
var profileName string

var profileRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

func validateProfile(name string) error {
	if name != "" && !profileRe.MatchString(name) {
		return errors.New("-profile must be 1-32 characters: letters, digits, _ or -")
	}
	return nil
}

// windowTitle is the desktop window title.
func windowTitle() string {
	if profileName != "" {
		return "MyDesk (" + profileName + ")"
	}
	return "MyDesk"
}
