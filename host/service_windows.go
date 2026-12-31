//go:build windows

package main

// Windows service mode (like an installed AnyDesk: a SYSTEM "--local-service"
// plus a per-session process).
//
//	mydesk.exe -service install    copy to Program Files, register, start
//	mydesk.exe -service uninstall  stop and remove (settings are kept)
//	mydesk.exe -service run        what the service control manager starts
//	mydesk.exe -service start      start it again after Exit
//
// Exit (serviceexit_windows.go) makes the service stop itself and
// not start with Windows any more, until a person opens MyDesk on this PC.
//
// The service (LocalSystem, session 0) owns the device identity, the server
// registration and the end-to-end MDP crypto. It starts a desktop helper
// (`-service-helper`) in the active console session with a copy of its own
// SYSTEM token. The helper attaches to the input desktop, so remote users
// can see and control the sign-in screen, the lock screen and UAC prompts.
// Authenticated sessions reach the helper over a SYSTEM-only named pipe as
// plain session messages (svcpipe.go); the helper is restarted whenever the
// console session changes (log off, user switch).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	svcName        = "MyDesk"
	svcDisplayName = "MyDesk remote access"
	svcDescription = "Lets authorized MyDesk users see and control this PC, including the sign-in screen and UAC prompts."

	// Ctrl+Alt+Del from a service needs this policy (1 = services may call SendSAS).
	sasPolicyKey   = `SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`
	sasPolicyValue = "SoftwareSASGeneration"
	svcParamsKey   = `SYSTEM\CurrentControlSet\Services\` + svcName + `\Parameters`
	prevSASValue   = "PrevSoftwareSASGeneration" // 0xFFFFFFFF = value did not exist

	// owner Administrators; SYSTEM and Administrators only, not inherited
	machineDirSDDL = "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"

	noConsoleSession = 0xFFFFFFFF
	maxLogBytes      = 10 << 20
)

var errSessionChanged = errors.New("console session changed")

// serviceCommand handles `-service install|uninstall|run|start`.
func serviceCommand(cmd, importFrom, keepID string) error {
	if (importFrom != "" || keepID != "") && cmd != "install" {
		return errors.New("-import-from and -keep-id go with -service install")
	}
	switch cmd {
	case "install":
		return installService(importFrom, keepID)
	case "uninstall":
		return uninstallService()
	case "start":
		return turnServiceOn(true)
	case "run":
		isSvc, err := svc.IsWindowsService()
		if err != nil {
			return err
		}
		if !isSvc {
			return errors.New("-service run is started by Windows; use  mydesk.exe -service install")
		}
		return svc.Run(svcName, &svcHandler{})
	}
	return fmt.Errorf("unknown -service command %q (use install, uninstall, start or run)", cmd)
}

// ---------- machine-wide settings ----------

// machineConfigDir is %ProgramData%\MyDesk (or MYDESK_CONFIG_DIR).
func machineConfigDir() (string, error) {
	if d := os.Getenv("MYDESK_CONFIG_DIR"); d != "" {
		return d, os.MkdirAll(d, 0o700)
	}
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "MyDesk"), nil
}

// prepareMachineDir creates the settings folder readable only by SYSTEM and
// Administrators (it holds the device key and the password hash). Any user
// may create folders in ProgramData, so an existing folder is used only if
// it is a real directory owned by SYSTEM or Administrators.
func prepareMachineDir(dir string) error {
	if os.Getenv("MYDESK_CONFIG_DIR") != "" {
		return nil // portable / test override: the caller chose the folder
	}
	sd, err := windows.SecurityDescriptorFromString(machineDirSDDL)
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	err = windows.CreateDirectory(p, sa) // atomic: no window with a weaker ACL
	if err == nil {
		return nil
	}
	if !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	attr := fi.Sys().(*syscall.Win32FileAttributeData).FileAttributes
	if !fi.IsDir() || attr&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("%s is not a plain folder; delete it and try again", dir)
	}
	cur, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := cur.Owner()
	if err != nil {
		return err
	}
	if !owner.IsWellKnown(windows.WinLocalSystemSid) && !owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return fmt.Errorf("%s was created by another user (%s); delete it and try again", dir, owner.String())
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

func isElevated() bool { return windows.GetCurrentProcessToken().IsElevated() }

// openLogFile appends to path, starting over when it grows too large.
func openLogFile(path string) (*log.Logger, io.Closer, error) {
	if st, err := os.Stat(path); err == nil && st.Size() > maxLogBytes {
		os.Remove(path + ".old")
		os.Rename(path, path+".old")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, err
	}
	return log.New(f, "", log.LstdFlags), f, nil
}

// loadWithIdentity loads the config in dir, creating and saving the device
// key first if there is none (locked, see updateConfigFile).
func loadWithIdentity(dir string) (*Config, *identity, error) {
	cfg, err := updateConfigFile(dir, func(c *Config) (bool, error) {
		if ok, err := c.identityKeyReady(); ok || err != nil {
			return ok && (len(c.IdentityKeyDP) == 0 || c.passPlain), err // a key or password hash still in plain text gets encrypted now
		}
		ident, err := newIdentity()
		if err != nil {
			return false, err
		}
		c.IdentityKey, err = ident.pkcs8()
		return err == nil, err
	})
	if err != nil {
		return nil, nil, err
	}
	ident, err := identityFromPKCS8(cfg.IdentityKey)
	return cfg, ident, err
}

// ---------- service control manager ----------

type svcHandler struct{}

func (svcHandler) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	// Before any request is read: an exit that comes right now must have the last word.
	autoErr := setServiceStart(windows.SERVICE_DEMAND_START, windows.SERVICE_AUTO_START)
	go func() { done <- runServiceHost(ctx, autoErr) }()
	for {
		select {
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svcManual:
				if time.Now().Unix() < comeBack.Load() {
					continue
				}
				_ = setServiceStart(windows.SERVICE_AUTO_START, windows.SERVICE_DEMAND_START)
			case svcAuto:
				_ = setServiceStart(windows.SERVICE_DEMAND_START, windows.SERVICE_AUTO_START)
			case svcExit, svc.Stop, svc.Shutdown:
				if c.Cmd == svcExit && setServiceStart(windows.SERVICE_AUTO_START, windows.SERVICE_DEMAND_START) != nil {
					continue // it would be back after a restart: keep running, the window reports it
				}
				status <- svc.Status{State: svc.StopPending}
				cancel()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
				}
				return false, 0
			}
		case err := <-done:
			if err != nil { // non-zero exit: the recovery actions restart us
				return true, 1
			}
			return false, 0
		}
	}
}

// runServiceHost is the body of the service until ctx ends.
func runServiceHost(ctx context.Context, autoErr error) error {
	dir, err := machineConfigDir()
	if err != nil {
		return err
	}
	if err := prepareMachineDir(dir); err != nil {
		return err
	}
	logger, lf, err := openLogFile(filepath.Join(dir, "service.log"))
	if err != nil {
		return err
	}
	defer lf.Close()
	if autoErr != nil {
		logger.Printf("start with Windows: %v", autoErr)
	}
	if err := hostService(ctx, dir, logger); err != nil {
		logger.Printf("FATAL: %v", err)
		return err
	}
	logger.Printf("service stopped")
	return nil
}

func hostService(ctx context.Context, dir string, logger *log.Logger) error {
	cfg, ident, err := loadWithIdentity(dir)
	if err != nil {
		return fmt.Errorf("identity: %w", err)
	}
	if err := enablePrivileges("SeTcbPrivilege", "SeAssignPrimaryTokenPrivilege", "SeIncreaseQuotaPrivilege"); err != nil {
		logger.Printf("privileges: %v", err)
	}
	keepAwake() // stay reachable at the sign-in screen

	auth := newAuthManager(cfg)
	srv := newServer(auth, options{}, logger)
	srv.ident = ident
	srv.p2pID = deriveID(ident.spki)
	srv.managed, srv.adminPC = true, true
	link := newSvcLink(srv, sendSAS)
	link.power = powerPC
	srv.forwardSession = link.forward
	srv.askHook = link.ask
	srv.noticeHook = link.notice

	go auth.watchConfig(ctx)
	rv := newRendezvous(srv)
	srv.rv = rv
	go rv.run(ctx)
	if !cfg.NoP2P { // serverless mode works at the sign-in screen too
		srv.p2p = newP2PService(srv, srv.p2pID)
		go srv.p2p.run(ctx)
	}
	go reconnectOnChange(ctx, auth, rv)
	go link.statusLoop(ctx, rv)

	logger.Printf("MyDesk %s service started (settings in %s)", version, dir)
	if cfg.ServerURL == "" {
		logger.Printf("no server set: run  mydesk.exe -machine -server https://your-server  as administrator")
	}
	superviseHelper(ctx, link, logger)
	return nil
}

// reconnectOnChange re-registers when `mydesk -machine -server/-name/...`
// changed the settings file.
func reconnectOnChange(ctx context.Context, auth *authManager, rv *rendezvous) {
	key := func(c Config) string { return c.ServerURL + "\x00" + c.ServerKey + "\x00" + c.DeviceName }
	last := key(auth.config())
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if k := key(auth.config()); k != last {
				last = k
				rv.reconnect()
			}
		}
	}
}

// ---------- desktop helper supervision ----------

func superviseHelper(ctx context.Context, link *svcLink, logger *log.Logger) {
	backoff := time.Second
	for ctx.Err() == nil {
		sid := windows.WTSGetActiveConsoleSessionId()
		if sid == noConsoleSession {
			sleepCtx(ctx, time.Second)
			continue
		}
		start := time.Now()
		err := runHelperOnce(ctx, link, sid, logger)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errSessionChanged) {
			logger.Printf("console session changed; restarting the desktop helper")
			backoff = time.Second
			continue
		}
		logger.Printf("desktop helper: %v", err)
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		sleepCtx(ctx, backoff)
		backoff = min(backoff*2, 30*time.Second)
	}
}

// runHelperOnce starts a helper in console session sid and serves it until
// it exits, the session changes or ctx ends.
func runHelperOnce(ctx context.Context, link *svcLink, sid uint32, logger *log.Logger) error {
	name := randomPipeName()
	h, err := createPipe(name, helperPipeSDDL)
	if err != nil {
		return fmt.Errorf("create pipe: %w", err)
	}
	proc, pid, err := spawnHelper(sid, name)
	if err != nil {
		windows.CloseHandle(h)
		return fmt.Errorf("start helper in session %d: %w", sid, err)
	}
	exited := make(chan struct{})
	go func() {
		windows.WaitForSingleObject(proc, windows.INFINITE)
		close(exited)
	}()
	defer func() {
		select { // the helper exits by itself when the pipe closes
		case <-exited:
		case <-time.After(3 * time.Second):
			windows.TerminateProcess(proc, 1)
			<-exited
		}
		windows.CloseHandle(proc)
	}()

	f, err := acceptPipe(h, name, pid, proc, 30*time.Second)
	if err != nil {
		windows.TerminateProcess(proc, 1)
		return err
	}
	pc := newPipeConn(f, true)
	link.attach(pc)
	defer link.detach(pc)
	defer pc.Close()
	runErr := make(chan error, 1)
	go func() { runErr <- pc.run() }()
	logger.Printf("desktop helper running in session %d (pid %d)", sid, pid)

	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-exited:
			return errors.New("helper exited")
		case err := <-runErr:
			return fmt.Errorf("helper connection: %w", err)
		case <-t.C:
			if cur := windows.WTSGetActiveConsoleSessionId(); cur != sid && cur != noConsoleSession {
				return errSessionChanged
			}
		}
	}
}

// spawnHelper starts `mydesk.exe -service-helper` as SYSTEM in the given
// session on winsta0\default (the interactive window station).
func spawnHelper(session uint32, pipeName string) (windows.Handle, uint32, error) {
	var self windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &self); err != nil {
		return 0, 0, err
	}
	defer self.Close()
	var tok windows.Token
	if err := windows.DuplicateTokenEx(self, windows.MAXIMUM_ALLOWED, nil, windows.SecurityIdentification, windows.TokenPrimary, &tok); err != nil {
		return 0, 0, err
	}
	defer tok.Close()
	sid := session
	if err := windows.SetTokenInformation(tok, windows.TokenSessionId, (*byte)(unsafe.Pointer(&sid)), uint32(unsafe.Sizeof(sid))); err != nil {
		return 0, 0, fmt.Errorf("set session: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return 0, 0, err
	}
	cmdLine := windows.ComposeCommandLine([]string{exe, "-service-helper", "-pipe", pipeName, "-svcpid", strconv.Itoa(os.Getpid())})
	exeP, _ := windows.UTF16PtrFromString(exe)
	cmdP, _ := windows.UTF16PtrFromString(cmdLine)
	dirP, _ := windows.UTF16PtrFromString(filepath.Dir(exe))
	deskP, _ := windows.UTF16PtrFromString(`winsta0\default`)
	si := windows.StartupInfo{Desktop: deskP}
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	if err := windows.CreateProcessAsUser(tok, exeP, cmdP, nil, nil, false, windows.CREATE_NO_WINDOW, nil, dirP, &si, &pi); err != nil {
		return 0, 0, err
	}
	windows.CloseHandle(pi.Thread)
	return pi.Process, pi.ProcessId, nil
}

// ---------- restart, shut down, sign out ----------

// comeBack: until this time (Unix seconds) the service stays set to start with Windows.
var comeBack atomic.Int64

// powerPC restarts or shuts down Windows after a short notice, or signs the
// user out. Open apps are closed even
// with unsaved work: the point is to recover a stuck PC from far away. The
// service starts again at boot, before anyone signs in, so the viewer can
// reconnect.
func powerPC(kind string) error {
	if kind == "signout" {
		if r, _, err := pWTSLogoffSession.Call(0, uintptr(windows.WTSGetActiveConsoleSessionId()), 0); r == 0 {
			return err
		}
		return nil
	}
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return err
	}
	defer tok.Close()
	var tp windows.Tokenprivileges
	tp.PrivilegeCount = 1
	tp.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
	if err := windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr("SeShutdownPrivilege"), &tp.Privileges[0].Luid); err != nil {
		return err
	}
	if err := windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil); err != nil {
		return err
	}
	const reasonPlanned = 0x80000000 // SHTDN_REASON_FLAG_PLANNED | MAJOR_OTHER | MINOR_OTHER
	doing := "restarting"
	if kind == "shutdown" {
		doing = "shutting down"
	}
	if kind == "restart" { // the viewer waits for it, whatever Start with Windows says; the window sets it back later
		comeBack.Store(time.Now().Add(2 * time.Minute).Unix())
		if err := setServiceStart(windows.SERVICE_DEMAND_START, windows.SERVICE_AUTO_START); err != nil {
			return fmt.Errorf("MyDesk would not come back after the restart: %w", err)
		}
	}
	msg := windows.StringToUTF16Ptr("MyDesk: a remote session is " + doing + " this PC.")
	return windows.InitiateSystemShutdownEx(nil, msg, 5, true, kind == "restart", reasonPlanned)
}

// ---------- Ctrl+Alt+Del ----------

var pWTSLogoffSession = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSLogoffSession")

var pSendSAS = windows.NewLazySystemDLL("sas.dll").NewProc("SendSAS")

// sendSAS asks Winlogon for the secure attention sequence. Called by the
// service itself (session 0), which the SoftwareSASGeneration policy allows.
func sendSAS() error {
	if err := pSendSAS.Find(); err != nil {
		return err
	}
	pSendSAS.Call(0) // AsUser = FALSE; returns nothing
	return nil
}

// enableSoftwareSAS lets services generate Ctrl+Alt+Del and remembers the
// original value so uninstall can put it back.
func enableSoftwareSAS() error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, sasPolicyKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	old, _, err := k.GetIntegerValue(sasPolicyValue)
	missing := errors.Is(err, registry.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	if !missing && old&1 != 0 {
		return nil // services are already allowed
	}
	pk, _, err := registry.CreateKey(registry.LOCAL_MACHINE, svcParamsKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer pk.Close()
	if _, _, err := pk.GetIntegerValue(prevSASValue); errors.Is(err, registry.ErrNotExist) {
		prev := uint32(noConsoleSession)
		if !missing {
			prev = uint32(old)
		}
		if err := pk.SetDWordValue(prevSASValue, prev); err != nil {
			return err
		}
	}
	return k.SetDWordValue(sasPolicyValue, uint32(old|1))
}

func restoreSoftwareSAS() error {
	pk, err := registry.OpenKey(registry.LOCAL_MACHINE, svcParamsKey, registry.QUERY_VALUE)
	if err != nil {
		return nil // nothing recorded
	}
	prev, _, err := pk.GetIntegerValue(prevSASValue)
	pk.Close()
	if err != nil {
		return nil
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, sasPolicyKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if prev == noConsoleSession {
		return k.DeleteValue(sasPolicyValue)
	}
	return k.SetDWordValue(sasPolicyValue, uint32(prev))
}

// ---------- install / uninstall ----------

func installDir() (string, error) {
	pf, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return "", err
	}
	return filepath.Join(pf, "MyDesk"), nil
}

// installService installs or updates the service. importFrom is the desktop
// app's settings folder to take the ID from (Settings → service mode passes
// it: the elevated process may run as another account, whose own folder
// holds a different ID); "" = the current account's. With a keepID nothing
// is changed unless the service will have that ID.
func installService(importFrom, keepID string) error {
	if !isElevated() {
		return errors.New("run this from an elevated (Run as administrator) prompt")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	idir, err := installDir()
	if err != nil {
		return err
	}
	target := filepath.Join(idir, "mydesk.exe")
	if keepID != "" {
		dir, err := machineConfigDir()
		if err != nil {
			return err
		}
		if err := checkKeepsID(dir, importFrom, keepID); err != nil {
			return err
		}
	}

	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	existing, err := m.OpenService(svcName)
	if err == nil {
		fmt.Println("Updating the existing MyDesk service...")
		stopService(existing)
	}

	// The service runs as SYSTEM, so its program must live where only
	// administrators can write (never in Downloads or the build folder).
	if err := os.MkdirAll(idir, 0o755); err != nil {
		return err
	}
	if !strings.EqualFold(filepath.Clean(self), filepath.Clean(target)) {
		if err := copyExe(self, target); err != nil {
			if existing != nil {
				_ = existing.Start() // the old version goes on
			}
			return fmt.Errorf("copy program: %w", err)
		}
	}

	dir, err := machineConfigDir()
	if err != nil {
		return err
	}
	if err := prepareMachineDir(dir); err != nil {
		return err
	}
	imported, err := importUserConfig(dir, importFrom)
	if err != nil {
		return err
	}

	var s *mgr.Service
	if existing != nil {
		s = existing
		c, err := s.Config()
		if err != nil {
			return err
		}
		c.BinaryPathName = windows.ComposeCommandLine([]string{target, "-service", "run"})
		c.StartType, c.DisplayName, c.Description = mgr.StartAutomatic, svcDisplayName, svcDescription
		if err := s.UpdateConfig(c); err != nil {
			return err
		}
	} else {
		s, err = m.CreateService(svcName, target, mgr.Config{
			StartType: mgr.StartAutomatic, DisplayName: svcDisplayName, Description: svcDescription,
		}, "-service", "run")
		if err != nil {
			return err
		}
	}
	defer s.Close()
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 60 * time.Second},
	}, 24*60*60); err != nil {
		fmt.Println("  warning: recovery actions:", err)
	}
	_ = s.SetRecoveryActionsOnNonCrashFailures(true)
	if err := allowUsersToStart(s.Handle); err != nil {
		fmt.Println("  warning: opening MyDesk after Exit will need an administrator:", err)
	}
	if err := allowFirewall(target); err != nil {
		fmt.Println("  warning: firewall rule:", err)
	}
	if err := enableSoftwareSAS(); err != nil {
		fmt.Println("  warning: could not allow Ctrl+Alt+Del for services:", err)
	}
	err = s.Start()
	if errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) { // someone opened MyDesk meanwhile: maybe the old program
		stopService(s)
		err = s.Start()
	}
	if err != nil {
		return fmt.Errorf("start service: %w", err)
	}

	cfg, _ := loadConfig(dir)
	fmt.Println("MyDesk service installed and started.")
	fmt.Println("  Program:  ", target)
	fmt.Println("  Settings: ", dir, "(SYSTEM and Administrators only)")
	if imported != "" {
		fmt.Println("  Imported your ID, name and server (not the password) from", imported)
	}
	if cfg != nil && cfg.ServerURL == "" {
		fmt.Println("  No server set yet:   mydesk.exe -machine -server https://your-server")
	}
	if cfg != nil && !cfg.hasPassword() {
		fmt.Println("  No password set (only 'request access' works):   mydesk.exe -machine -set-password")
	}
	fmt.Println("  Control window:      mydesk.exe -ui")
	fmt.Println("  If you set up the user-mode autostart before, remove it:  scripts\\uninstall-autostart.ps1")
	return nil
}

// allowFirewall lets other devices reach exe directly, as the installer does.
// Windows can't ask anybody for a service.
func allowFirewall(exe string) error {
	_ = netsh("delete", "rule", "name=MyDesk", "program="+exe) // there may be none
	return netsh("add", "rule", "name=MyDesk", "dir=in", "action=allow", "program="+exe, "enable=yes", "profile=any")
}

func netsh(args ...string) error {
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "netsh.exe"), append([]string{"advfirewall", "firewall"}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// copyExe installs src as dst. A running old copy is renamed out of the way
// (Windows allows renaming a running program, not overwriting it).
func copyExe(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	tmp := dst + ".new"
	if err := os.WriteFile(tmp, data, 0o755); err != nil {
		return err
	}
	removeOldExes(dst)
	old := dst + ".old"
	for i := 2; i < 100 && fileExists(old); i++ { // a window of the version before still runs from it
		old = fmt.Sprintf("%s.old%d", dst, i)
	}
	if fileExists(dst) {
		if err := os.Rename(dst, old); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Rename(old, dst)
		return err
	}
	return nil
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// removeOldExes deletes what copyExe renamed, except what still runs.
func removeOldExes(exe string) {
	old, _ := filepath.Glob(exe + ".old*")
	for _, p := range old {
		os.Remove(p)
	}
}

// checkKeepsID: the service would have the ID keepID, from its own settings if
// it has been here before, else from those in from. Only reads.
func checkKeepsID(dir, from, keepID string) error {
	if _, err := os.Stat(filepath.Join(dir, "config.json")); errors.Is(err, os.ErrNotExist) {
		dir = from
	}
	if !filepath.IsAbs(dir) {
		return errors.New("-keep-id needs -import-from with a full path")
	}
	c, err := loadConfig(dir)
	if err != nil {
		return err
	}
	if c.NoInteractive { // settings of an earlier time as a service
		return errors.New("the service would let nobody ask to connect")
	}
	if ok, err := c.identityKeyReady(); !ok {
		return fmt.Errorf("no usable device key in %s: %v", dir, err)
	}
	ident, err := identityFromPKCS8(c.IdentityKey)
	if err != nil {
		return err
	}
	if deriveID(ident.spki) != keepID {
		return errors.New("the service would have another MyDesk ID")
	}
	return nil
}

// importUserConfig copies the desktop app's settings (identity, name,
// server) into the machine settings, once, so the PC keeps its ID. from is
// that app's settings folder; "" = the current account's.
func importUserConfig(dir, from string) (string, error) {
	dst := filepath.Join(dir, "config.json")
	if _, err := os.Stat(dst); err == nil {
		return "", nil
	}
	if from == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return "", nil
		}
		from = filepath.Join(base, "MyDesk")
	} else if !filepath.IsAbs(from) {
		return "", errors.New("-import-from needs a full path")
	}
	src := filepath.Join(filepath.Clean(from), "config.json")
	if _, err := os.Stat(src); err != nil {
		return "", nil
	}
	c, err := loadConfig(filepath.Dir(src))
	if err != nil {
		return "", err
	}
	// The user's folder is writable by any program the user runs, so the
	// password must not travel from there into the SYSTEM service: it is set
	// again with an elevated `mydesk -machine -set-password`.
	c.PassHash, c.Salt, c.Iter = nil, nil, 0
	// The same goes for trusted devices and their settings: none may come
	// from a user-writable file (an admin sets them with -machine -trust...).
	c.Trusted, c.TrustRemember, c.TrustRememberDays, c.TrustOff = nil, false, nil, false
	if c.keyErr != nil {
		// Another administrator approved the elevation and can't read the
		// user's encrypted key: the service starts with a new ID instead.
		fmt.Fprintln(os.Stderr, "the desktop app's device key is encrypted for its own account; the service gets a new ID")
		c.IdentityKeyDP, c.keyErr, c.DeviceID = nil, nil, "" // the old server ID belongs to the old key
	}
	c.path = dst
	unlock, err := lockConfigDir(dir)
	if err != nil {
		return "", err
	}
	defer unlock()
	if _, err := os.Stat(dst); err == nil {
		return "", nil // created meanwhile
	}
	if err := c.save(); err != nil {
		return "", err
	}
	return src, nil
}

func stopService(s *mgr.Service) {
	st, err := s.Query()
	if err != nil || st.State == svc.Stopped {
		return
	}
	s.Control(svc.Stop)
	for i := 0; i < 60; i++ {
		if st, err := s.Query(); err != nil || st.State == svc.Stopped {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func uninstallService() error {
	if !isElevated() {
		return errors.New("run this from an elevated (Run as administrator) prompt")
	}
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(svcName)
	if err != nil {
		return errors.New("the MyDesk service is not installed")
	}
	stopService(s)
	if err := restoreSoftwareSAS(); err != nil {
		fmt.Println("  warning: could not restore the Ctrl+Alt+Del policy:", err)
	}
	err = s.Delete()
	s.Close()
	if err != nil {
		return err
	}
	fmt.Println("MyDesk service removed.")
	if idir, err := installDir(); err == nil {
		exe := filepath.Join(idir, "mydesk.exe")
		removeOldExes(exe)
		if self, _ := os.Executable(); strings.EqualFold(filepath.Clean(self), filepath.Clean(exe)) {
			fmt.Println("  Delete", idir, "after this program exits.")
		} else {
			_ = netsh("delete", "rule", "name=MyDesk", "program="+exe)
			if waitFor(10*time.Second, func() bool { err := os.Remove(exe); return err == nil || errors.Is(err, os.ErrNotExist) }) { // its window closes itself a moment after the service
				os.Remove(idir)
			}
		}
	}
	if dir, err := machineConfigDir(); err == nil {
		fmt.Println("  Settings (ID, password) were kept in", dir, "- delete that folder to remove them.")
	}
	return nil
}
