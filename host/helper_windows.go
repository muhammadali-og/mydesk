//go:build windows

package main

// The desktop helper (`mydesk.exe -service-helper`), started by the service
// as SYSTEM in the console session. It runs the remote sessions (capture,
// input, clipboard, files, chat) and the control window. It holds no keys:
// the service did the handshake and authentication.
//
// Everything that acts for the person at the PC runs as that person, never
// as SYSTEM: file access impersonates the signed-in user, and the control
// window / browser are started with the user's token.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const uiURLFile = "service-ui.url" // in the user's %LOCALAPPDATA%\MyDesk

func runHelper(pipeName string, svcPID int) error {
	if pipeName == "" || svcPID <= 0 {
		return errors.New("-service-helper is started by the MyDesk service")
	}
	dir, err := machineConfigDir()
	if err != nil {
		return err
	}
	logger, lf, err := openLogFile(filepath.Join(dir, "helper.log"))
	if err != nil {
		return err
	}
	defer lf.Close()
	cfg, err := loadConfig(dir)
	if err != nil {
		logger.Printf("FATAL: %v", err)
		return err
	}
	var session uint32
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &session); err != nil {
		return err
	}
	if err := enablePrivileges("SeTcbPrivilege", "SeAssignPrimaryTokenPrivilege", "SeIncreaseQuotaPrivilege"); err != nil {
		logger.Printf("privileges: %v", err)
	}
	setDPIAware()
	followInputDesktop = true

	f, err := dialPipe(pipeName, uint32(svcPID))
	if err != nil {
		logger.Printf("FATAL: connect to service: %v", err)
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	auth := newAuthManager(cfg)
	auth.readOnly = true // the service is the only writer of the machine config (B3b)
	srv := newServer(auth, options{}, logger)
	if id, err := identityFromPKCS8(cfg.IdentityKey); err == nil {
		srv.ident = id                // public part only matters here (fingerprint display)
		srv.p2pID = deriveID(id.spki) // the ID the control window shows (the service owns P2P)
	}
	srv.managed = true
	srv.userFS = func() (fsWorker, error) { return startUserWorker(session) }
	srv.rv = newRendezvous(srv) // status mirror; the service owns the connection
	go auth.watchConfig(ctx)

	if ui, err := startLocalUI(srv); err != nil {
		logger.Printf("control window: %v", err)
	} else {
		ui.launch = func(name string, args ...string) error { return startAsSessionUser(session, name, args...) }
		ui.profileDir = func() (string, error) { return sessionUserLocalDir(session, "uiprofile") }
		srv.ui = ui
		go publishUIURL(ctx, session, ui.url(), logger)
	}
	// SYSTEM has no tray of its own on the user's desktop: a short-lived
	// `-notify` process, run as the signed-in user, shows the notification.
	notify := func(title, text string) {
		exe, err := os.Executable()
		if err == nil {
			err = startAsSessionUser(session, exe, "-notify", title+"\n"+text)
		}
		if err != nil {
			logger.Printf("connect notification: %v", err) // e.g. nobody signed in
		}
	}
	srv.onConnect.Store(&notify)
	// The tray icon that tells the user MyDesk keeps running after its window is closed
	// (single-instance: a second launch, e.g. from Start with Windows, just exits).
	if exe, err := os.Executable(); err == nil {
		if err := startAsSessionUser(session, exe, "--minimized"); err != nil {
			logger.Printf("tray icon: %v", err)
		}
	}

	logger.Printf("desktop helper %s started in session %d", version, session)
	err = serveHelperConn(ctx, srv, newPipeConn(f, false))
	logger.Printf("service connection closed (%v); exiting", err)
	return nil
}

// ---------- acting as the signed-in user ----------

func sessionUserToken(session uint32) (windows.Token, error) {
	var tok windows.Token
	if err := windows.WTSQueryUserToken(session, &tok); err != nil {
		return 0, errors.New("nobody is signed in on this PC")
	}
	return tok, nil
}

// userWorker runs functions on one OS thread that impersonates the user.
// The thread is never handed back to the Go scheduler: when the worker
// stops, the goroutine exits while still locked and the thread is destroyed.
type userWorker struct {
	jobs chan func()
	quit chan struct{}
	once sync.Once
}

func startUserWorker(session uint32) (*userWorker, error) {
	primary, err := sessionUserToken(session)
	if err != nil {
		return nil, err
	}
	defer primary.Close()
	var imp windows.Token
	if err := windows.DuplicateTokenEx(primary, windows.MAXIMUM_ALLOWED, nil, windows.SecurityImpersonation, windows.TokenImpersonation, &imp); err != nil {
		return nil, err
	}
	w := &userWorker{jobs: make(chan func()), quit: make(chan struct{})}
	ready := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // deliberately never unlocked
		err := windows.SetThreadToken(nil, imp)
		imp.Close()
		ready <- err
		if err != nil {
			return
		}
		for {
			select {
			case f := <-w.jobs:
				f()
			case <-w.quit:
				windows.RevertToSelf()
				return
			}
		}
	}()
	if err := <-ready; err != nil {
		return nil, fmt.Errorf("impersonate user: %w", err)
	}
	return w, nil
}

func (w *userWorker) do(f func()) {
	done := make(chan struct{})
	select {
	case w.jobs <- func() { defer close(done); f() }:
		<-done
	case <-w.quit:
	}
}

func (w *userWorker) stop() { w.once.Do(func() { close(w.quit) }) }

// startAsSessionUser starts a program as the signed-in user (never as
// SYSTEM: a browser running as SYSTEM would hand out full control).
func startAsSessionUser(session uint32, name string, args ...string) error {
	tok, err := sessionUserToken(session)
	if err != nil {
		return err
	}
	defer tok.Close()
	env, err := tok.Environ(false)
	if err != nil {
		return err
	}
	cmd := exec.Command(name, args...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(tok)}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// sessionUserLocalDir is %LOCALAPPDATA%\MyDesk\<sub> of the signed-in user.
func sessionUserLocalDir(session uint32, sub string) (string, error) {
	tok, err := sessionUserToken(session)
	if err != nil {
		return "", err
	}
	defer tok.Close()
	env, err := tok.Environ(false)
	if err != nil {
		return "", err
	}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "LOCALAPPDATA") && v != "" {
			return filepath.Join(v, "MyDesk", sub), nil
		}
	}
	prof, err := tok.GetUserProfileDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(prof, "AppData", "Local", "MyDesk", sub), nil
}

// publishUIURL writes the control window address where `mydesk.exe -ui`
// (run by the signed-in user) finds it. The file is written while
// impersonating the user, so links planted in the user's folder cannot
// redirect a SYSTEM write.
func publishUIURL(ctx context.Context, session uint32, url string, logger interface{ Printf(string, ...any) }) {
	written := ""
	for {
		if path, err := sessionUserLocalDir(session, uiURLFile); err == nil && path != written {
			if err := writeAsUser(session, path, url); err != nil {
				logger.Printf("control window address: %v", err)
			} else {
				written = path
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func writeAsUser(session uint32, path, content string) error {
	w, err := startUserWorker(session)
	if err != nil {
		return err
	}
	defer w.stop()
	var werr error
	w.do(func() {
		if werr = os.MkdirAll(filepath.Dir(path), 0o700); werr != nil {
			return
		}
		tmp := path + ".tmp"
		if werr = os.WriteFile(tmp, []byte(content+"\n"), 0o600); werr != nil {
			return
		}
		werr = os.Rename(tmp, path)
	})
	return werr
}

// openServiceUI opens the installed service's control window (`-ui`).
func openServiceUI() error {
	base, err := os.UserCacheDir() // %LOCALAPPDATA%
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(base, "MyDesk", uiURLFile))
	if err != nil {
		return errors.New("the MyDesk service has not published its control window yet (is it installed and running?)")
	}
	u := strings.TrimSpace(string(data))
	if !strings.HasPrefix(u, "http://127.0.0.1:") {
		return errors.New("unexpected control window address")
	}
	return openAppWindow(u, filepath.Join(base, "MyDesk", "uiprofile"), func(name string, args ...string) error {
		return exec.Command(name, args...).Start()
	})
}
