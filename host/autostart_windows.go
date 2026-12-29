package main

// Start with Windows. The switch is an entry in the user's Run key: that is what
// Windows shows in its own list of startup apps (Settings, Task Manager), and
// where it notes under StartupApproved whether the user switched it off there.
// MyDesk's own switch writes the same note, so both always agree.
//
// On some Windows 11 builds Explorer silently skips Run entries it has not
// recorded under ...\RunNotification (seen 2026-12-06: every newly added entry,
// even cmd.exe, was skipped). So a logon task starts "<exe>" --minimized as
// well; it obeys the switch (autostartOff in main.go), and whichever of the two
// comes second finds MyDesk running and ends.

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const autostartValue = "MyDesk"

// Variables so tests can use scratch names.
var (
	autostartKeyPath  = `Software\Microsoft\Windows\CurrentVersion\Run`
	autostartNotePath = `Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run`
	autostartTaskFmt  = "MyDesk autostart (%s)" // task names are machine-wide: one per user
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

// autostartState reads the switch. known: MyDesk or the user has set it.
func autostartState() (on, known bool) {
	entry := false
	if k, err := registry.OpenKey(registry.CURRENT_USER, autostartKeyPath, registry.QUERY_VALUE); err == nil {
		_, _, err = k.GetStringValue(autostartValue)
		entry = err == nil
		k.Close()
	}
	off, noted := autostartNote()
	return entry && !off, entry || noted
}

// autostartNote reads what Windows notes about the entry: the lowest bit of the first byte means off.
func autostartNote() (off, noted bool) {
	k, err := registry.OpenKey(registry.CURRENT_USER, autostartNotePath, registry.QUERY_VALUE)
	if err != nil {
		return false, false
	}
	defer k.Close()
	b, _, err := k.GetBinaryValue(autostartValue)
	return err == nil && len(b) > 0 && b[0]&1 == 1, err == nil
}

// autostartEnabled reports whether MyDesk starts with Windows.
func autostartEnabled() bool {
	on, _ := autostartState()
	return on && profileName == ""
}

// autostartOff reports that the user switched it off, here or in Windows.
func autostartOff() bool { off, _ := autostartNote(); return off }

func setRegValue(path string, set func(k registry.Key) error) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, path, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return set(k)
}

// setAutostart turns the switch of the current user. Off keeps the entry, so
// that it stays in Windows' list and can be switched on there.
func setAutostart(on bool) error {
	if profileName != "" {
		return nil // test profiles never touch autostart
	}
	note := make([]byte, 12)
	note[0] = 2
	if !on {
		note[0] = 3
		ft := windows.NsecToFiletime(time.Now().UnixNano())
		binary.LittleEndian.PutUint32(note[4:], ft.LowDateTime)
		binary.LittleEndian.PutUint32(note[8:], ft.HighDateTime)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	setNote := func() error {
		return setRegValue(autostartNotePath, func(k registry.Key) error { return k.SetBinaryValue(autostartValue, note) })
	}
	if !on { // first the note: the entry alone would mean on
		if err := setNote(); err != nil {
			return err
		}
	}
	if err := setRegValue(autostartKeyPath, func(k registry.Key) error { return k.SetStringValue(autostartValue, `"`+exe+`" --minimized`) }); err != nil || !on {
		return err
	}
	if err := setNote(); err != nil {
		return err
	}
	if err := createAutostartTask(exe); err != nil {
		log.Printf("autostart: the logon task: %v", err) // the entry alone does it on most PCs
	}
	return nil
}

// removeAutostart is for uninstalling.
func removeAutostart() error {
	var errs []error
	for _, path := range []string{autostartKeyPath, autostartNotePath} {
		k, err := registry.OpenKey(registry.CURRENT_USER, path, registry.SET_VALUE)
		if err == nil {
			err = k.DeleteValue(autostartValue)
			k.Close()
		}
		if err != nil && !errors.Is(err, registry.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if autostartTaskExists() {
		name, _ := autostartTaskName()
		errs = append(errs, schtasks("/delete", "/tn", name, "/f"))
	}
	return errors.Join(errs...)
}

func createAutostartTask(exe string) error {
	name, err := autostartTaskName()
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
	return schtasks("/create", "/tn", name, "/xml", f.Name(), "/f")
}

// migrateAutostart puts MyDesk in Windows' list of startup apps when an older
// version started it by the logon task alone, or (service) by the service.
// A list from which someone removed it stays as it is.
func migrateAutostart(service bool, logf func(string, ...any)) {
	if profileName != "" {
		return
	}
	if _, known := autostartState(); known || !service && !autostartTaskExists() {
		return
	}
	if err := setAutostart(true); err != nil {
		logf("autostart: %v", err)
		return
	}
	logf("autostart: MyDesk is now in Windows' list of startup apps")
}
