package main

// Start with Windows: a per-user Task Scheduler logon task that runs
// "<exe>" --minimized (hidden in the tray). No administrator rights needed.
//
// Earlier versions used HKCU\...\Run\MyDesk. On some Windows 11 builds Explorer
// silently skips Run entries it has not recorded under ...\RunNotification
// (seen 2026-12-06: every newly added entry, even cmd.exe, was skipped), so the
// Run value is now only migrated away from (see migrateAutostart).

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"

	"golang.org/x/sys/windows/registry"
)

const autostartValue = "MyDesk"

// Variables so tests can use scratch names.
var (
	autostartKeyPath = `Software\Microsoft\Windows\CurrentVersion\Run`
	autostartTaskFmt = "MyDesk autostart (%s)" // task names are machine-wide: one per user
)

// autostartUser returns the current user's SID (used in the task XML, so a
// renamed account keeps working) and a task-name-safe user name.
func autostartUser() (sid, name string, err error) {
	u, err := user.Current()
	if err != nil {
		return "", "", err
	}
	name = u.Username
	if i := strings.LastIndexByte(name, '\\'); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`\/:*?"<>|`, r) || r < 32 {
			return '_'
		}
		return r
	}, name)
	return u.Uid, name, nil
}

func autostartTaskName() (string, error) {
	_, name, err := autostartUser()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(autostartTaskFmt, name), nil
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// autostartTaskXML is the task definition: at logon of this user, after a short
// delay (so the taskbar exists for the tray icon), run the app minimized with a
// normal priority, on battery too, and never stop it.
func autostartTaskXML(sid, exe string) string {
	return `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Starts MyDesk in the tray when you sign in.</Description></RegistrationInfo>
  <Triggers>
    <LogonTrigger><Enabled>true</Enabled><UserId>` + xmlEscape(sid) + `</UserId><Delay>PT10S</Delay></LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author"><UserId>` + xmlEscape(sid) + `</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>5</Priority>
    <Enabled>true</Enabled>
  </Settings>
  <Actions Context="Author">
    <Exec><Command>` + xmlEscape(exe) + `</Command><Arguments>--minimized</Arguments><WorkingDirectory>` + xmlEscape(filepath.Dir(exe)) + `</WorkingDirectory></Exec>
  </Actions>
</Task>
`
}

// schtasks runs schtasks.exe without flashing a console window.
func schtasks(args ...string) error {
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "schtasks.exe"), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("schtasks %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

func autostartTaskExists() bool {
	name, err := autostartTaskName()
	return err == nil && schtasks("/query", "/tn", name) == nil
}

// legacyRunValue returns the old Run entry, if any.
func legacyRunValue() (string, bool) {
	k, err := registry.OpenKey(registry.CURRENT_USER, autostartKeyPath, registry.QUERY_VALUE)
	if err != nil {
		return "", false
	}
	defer k.Close()
	v, _, err := k.GetStringValue(autostartValue)
	return v, err == nil
}

func deleteLegacyRunValue() error {
	k, err := registry.OpenKey(registry.CURRENT_USER, autostartKeyPath, registry.SET_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.DeleteValue(autostartValue); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}

// autostartEnabled reports whether MyDesk starts with Windows.
func autostartEnabled() bool {
	if profileName != "" {
		return false
	}
	if _, ok := legacyRunValue(); ok {
		return true // not migrated yet; migrateAutostart turns it into the task
	}
	return autostartTaskExists()
}

// setAutostart creates or deletes the logon task of the current user and
// always removes the legacy Run entry.
func setAutostart(on bool) error {
	if profileName != "" {
		return nil // test profiles never touch autostart
	}
	name, err := autostartTaskName()
	if err != nil {
		return err
	}
	if !on {
		if autostartTaskExists() {
			if err := schtasks("/delete", "/tn", name, "/f"); err != nil {
				return err
			}
		}
		return deleteLegacyRunValue()
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	sid, _, err := autostartUser()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp("", "mydesk-task-*.xml")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	// schtasks wants the encoding the XML declares: UTF-16LE with a BOM.
	u := append([]uint16{0xFEFF}, utf16.Encode([]rune(autostartTaskXML(sid, exe)))...)
	buf := make([]byte, 0, len(u)*2)
	for _, c := range u {
		buf = append(buf, byte(c), byte(c>>8))
	}
	_, werr := f.Write(buf)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	if err := schtasks("/create", "/tn", name, "/xml", f.Name(), "/f"); err != nil {
		return err
	}
	return deleteLegacyRunValue()
}

// migrateAutostart moves an old Run entry of this very exe to the logon task.
// Run entries of another copy (a dev build, an old path) are left alone.
func migrateAutostart(logf func(string, ...any)) {
	if profileName != "" {
		return
	}
	v, ok := legacyRunValue()
	if !ok {
		return
	}
	exe, err := os.Executable()
	if err != nil || !strings.EqualFold(strings.TrimSpace(v), `"`+exe+`" --minimized`) {
		return
	}
	if err := setAutostart(true); err != nil {
		logf("autostart: moving the Run entry to a logon task failed: %v", err)
		return
	}
	logf("autostart: moved from the Run entry to the logon task")
}
