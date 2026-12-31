package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func main() {
	var (
		port        = flag.Int("port", 7777, "port to listen on")
		bind        = flag.String("bind", "0.0.0.0", "address to bind (use 127.0.0.1 with -tunnel to hide from LAN)")
		setPassword = flag.Bool("set-password", false, "prompt for a new access password and exit")
		password    = flag.String("password", "", "set the access password non-interactively and exit")
		tunnel      = flag.Bool("tunnel", false, "expose via a Cloudflare quick tunnel (needs cloudflared)")
		useTLS      = flag.Bool("tls", false, "serve HTTPS with a self-signed certificate")
		viewOnly    = flag.Bool("viewonly", false, "allow watching only; ignore all remote input")
		noFiles     = flag.Bool("no-files", false, "disable file browsing/transfer")
		logPath     = flag.String("log", "", "also write the log to this file")
		background  = flag.Bool("background", false, "no console output; log to %AppData%\\MyDesk\\mydesk.log")
		awake       = flag.Bool("keepawake", true, "prevent the PC from sleeping while MyDesk runs")
		serverURL   = flag.String("server", "", "MyDesk server URL for ID-based access over the internet (saved)")
		serverKey   = flag.String("server-key", "", "registration key of the MyDesk server, if it requires one (saved)")
		devName     = flag.String("name", "", "device name shown to others (saved)")
		noUI        = flag.Bool("noui", false, "don't open the control window at start")
		lanMode     = flag.Bool("lan", true, "also serve the v1 LAN web app on -port")
		svcCmd      = flag.String("service", "", "Windows service mode: install | uninstall (run as administrator); run = started by Windows")
		keepID      = flag.String("keep-id", "", "internal, with -service install: change nothing unless this PC keeps this ID")
		importFrom  = flag.String("import-from", "", "with -service install: take the ID from this desktop-app settings folder (full path)")
		machine     = flag.Bool("machine", false, "with -password/-set-password/-server/-server-key/-name or the trust flags: change the installed service's settings (as administrator)")
		applyFile   = flag.String("apply", "", "internal, with -machine: a settings change the window prepared")
		applySum    = flag.String("apply-sum", "", "internal: its SHA-256")
		trustedList = flag.Bool("trusted", false, "with -machine: list the service's trusted devices")
		untrust     = flag.String("untrust", "", "with -machine: remove a trusted device (its key from -trusted, or its device ID)")
		untrustAll  = flag.Bool("untrust-all", false, "with -machine: remove all trusted devices")
		trustSw     = flag.String("trust", "", "with -machine: trusted devices on | off")
		trustRem    = flag.String("trust-remember", "", "with -machine: a password sign-in may ask to trust its device: on | off (default off)")
		trustRemDay = flag.String("trust-remember-days", "", "with -machine: how long a remembered device stays trusted: 7 | 30 | 90 | 0 (no expiry)")
		totpSw      = flag.String("totp", "", "two-step codes for the password: on (shows a QR code for your authenticator app) | off; with -machine: for the service")
		idleMin     = flag.Int("idle-minutes", -1, "end a remote session after this many minutes without activity: 0 (never), 5, 15, 30, 60 or 240 (saved)")
		lockEnd     = flag.String("lock-on-end", "", "lock this PC when a remote session ends: on | off (saved)")
		unattAdmin  = flag.String("unattended-admin", "", "the password and trusted devices may answer Windows' own prompts when nobody is there: on | off (saved, default on)")
		soundSw     = flag.String("sound", "", "let connected devices hear this PC's sound: on | off (saved, default on)")
		openUI      = flag.Bool("ui", false, "open the control window of the installed MyDesk service")
		helper      = flag.Bool("service-helper", false, "internal: desktop helper started by the service")
		pipeName    = flag.String("pipe", "", "internal: service pipe name")
		svcPID      = flag.Int("svcpid", 0, "internal: service process ID")
		headless    = flag.Bool("headless", false, "console mode without the desktop window and tray (the classic behaviour)")
		minimized   = flag.Bool("minimized", false, "desktop app: start hidden in the tray (used by Start with Windows)")
		profile     = flag.String("profile", "", "run an isolated instance (own config, window and UI port; no autostart) for testing; letters, digits, _ -")
		autostart   = flag.String("autostart", "", "Start with Windows for the current user: on | off, or keep (on unless it was switched off) | remove (both used by the installer), then exit")
		notifyMsg   = flag.String("notify", "", "internal: show a notification (title, newline, text) for the service, then exit")
		svcSwitch   = flag.String("service-switch", "", "internal: turn service mode off from its control window (asks for administrator approval)")
	)
	if len(os.Args) > 1 {
		attachParentConsole() // the GUI exe still prints to the console it was started from
	}
	flag.Parse()
	if err := validateProfile(*profile); err != nil {
		fatal(nil, "%v", err)
	}
	profileName = *profile
	// plain `mydesk.exe` (or --minimized) is the desktop app; anything else is console mode
	nflag := flag.NFlag()
	if *profile != "" {
		nflag-- // -profile alone still means the desktop app
	}
	gui := guiMode(*headless, *background, *minimized, nflag, flag.NArg())

	switch {
	case *helper:
		if err := runHelper(*pipeName, *svcPID); err != nil {
			fatal(nil, "%v", err)
		}
		return
	case *svcCmd != "":
		if err := serviceCommand(*svcCmd, *importFrom, *keepID); err != nil {
			fatal(nil, "%v", err)
		}
		return
	case *openUI:
		if err := openServiceUI(); err != nil {
			fatal(nil, "%v", err)
		}
		return
	case *notifyMsg != "":
		if err := runNotify(*notifyMsg); err != nil {
			fatal(nil, "%v", err)
		}
		return
	case *svcSwitch != "":
		if *svcSwitch != "off" {
			fatal(nil, "-service-switch takes off (turn it on from the desktop app's Settings)")
		}
		if err := serviceModeOff(); err != nil {
			os.Exit(1) // serviceModeOff showed the error: this process has no console
		}
		return
	case *autostart != "":
		var err error
		switch *autostart {
		case "on", "off":
			err = setAutostart(*autostart == "on")
		case "keep":
			if !autostartOff() {
				err = setAutostart(true)
			}
		case "remove":
			err = removeAutostart()
		default:
			fatal(nil, "-autostart takes on, off, keep or remove")
		}
		if err != nil {
			fatal(nil, "start with Windows: %v", err)
		}
		return
	}

	var showSignal func(context.Context, func())
	if gui {
		first, watch := acquireSingleInstance(!*minimized)
		if !first {
			return // the running instance shows its window
		}
		showSignal = watch
		*lanMode = false // the desktop app serves the window and P2P only
	}

	var (
		dir string
		err error
	)
	if *applyFile != "" {
		os.Unsetenv("MYDESK_CONFIG_DIR") // the user's environment doesn't decide which settings an administrator approved
	}
	if *machine {
		if !isElevated() {
			fatal(nil, "-machine changes the service settings: run this as administrator")
		}
		if dir, err = machineConfigDir(); err == nil {
			err = prepareMachineDir(dir)
		}
	} else {
		dir, err = configDir()
	}
	if err != nil {
		fatal(nil, "config dir: %v", err)
	}
	var out io.Writer = os.Stdout
	if *background || gui {
		out = io.Discard
		if *logPath == "" {
			*logPath = filepath.Join(dir, "mydesk.log")
		}
	}
	var logW io.Writer = out
	if *logPath != "" {
		f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			fatal(nil, "open log: %v", err)
		}
		defer f.Close()
		logW = io.MultiWriter(out, f)
	}
	logger := log.New(logW, "", log.LstdFlags)
	if *background || gui {
		// Libraries (Wails, WebView2) log through the standard logger; without this their
		// startup errors go to a stderr nobody sees and the app just vanishes.
		log.SetOutput(failLog{logW})
	}

	tc := trustCLI{list: *trustedList, untrust: *untrust, untrustAll: *untrustAll,
		trust: *trustSw, remember: *trustRem, rememberDays: *trustRemDay}
	if err := tc.checkPasswordCombo(*password != "" || *setPassword); err != nil {
		fatal(nil, "%v", err)
	}
	// Every change below is a locked load -> modify -> save of the config
	// file (updateConfigFile), so it can't race the running app or service.
	switch {
	case *applyFile != "":
		if !*machine {
			fatal(nil, "-apply needs -machine")
		}
		if err := applyMachinePatch(dir, *applyFile, *applySum); err != nil {
			fatal(nil, "%v", err)
		}
		return
	case *password != "":
		mustSetPassword(logger, dir, *password)
		fmt.Fprintln(out, "Password updated.")
		return
	case *setPassword:
		fmt.Print("New access password (min 10 chars, visible while typing): ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		mustSetPassword(logger, dir, strings.TrimSpace(line))
		fmt.Println("Password updated.")
		return
	case *totpSw != "":
		if err := totpCLI(dir, *totpSw, os.Stdin, os.Stdout); err != nil {
			fatal(nil, "%v", err)
		}
		return
	}

	// persistent settings given on the command line
	settings := *serverURL != "" || *serverKey != "" || *devName != "" || *idleMin >= 0 || *lockEnd != "" || *soundSw != "" || *unattAdmin != ""
	if *idleMin >= 0 && !idleChoices[*idleMin] {
		fatal(nil, "-idle-minutes takes 0 (never), 5, 15, 30, 60 or 240")
	}
	lockOn, soundOn, adminOn := false, false, false
	if *unattAdmin != "" {
		if adminOn, err = parseOnOff("unattended-admin", *unattAdmin); err != nil {
			fatal(nil, "%v", err)
		}
	}
	if *soundSw != "" {
		if soundOn, err = parseOnOff("sound", *soundSw); err != nil {
			fatal(nil, "%v", err)
		}
	}
	if *lockEnd != "" {
		if lockOn, err = parseOnOff("lock-on-end", *lockEnd); err != nil {
			fatal(nil, "%v", err)
		}
	}
	if *serverURL != "" {
		if _, err := wsBase(*serverURL); err != nil {
			fatal(logger, "-server: %v", err)
		}
	}
	if settings {
		_, err := updateConfigFile(dir, func(c *Config) (bool, error) {
			if *serverURL != "" {
				c.ServerURL = strings.TrimRight(*serverURL, "/")
			}
			if *serverKey != "" {
				c.ServerKey = *serverKey
			}
			if *devName != "" {
				c.DeviceName = cleanName(*devName)
			}
			if *idleMin >= 0 {
				c.IdleMin = *idleMin
			}
			if *lockEnd != "" {
				c.LockOnEnd = lockOn
			}
			if *soundSw != "" {
				c.NoAudio = !soundOn
			}
			if *unattAdmin != "" {
				c.NoUnattendedAdmin = !adminOn
			}
			return true, nil
		})
		if err != nil {
			fatal(logger, "save config: %v", err)
		}
	}
	trustSaved := false
	if tc.any() {
		if !*machine {
			fatal(nil, "-trusted, -untrust, -untrust-all, -trust and -trust-remember(-days) are for the installed service: add -machine (as administrator)")
		}
		var text string
		_, err := updateConfigFile(dir, func(c *Config) (bool, error) {
			t, changed, err := applyTrustCLI(c, tc, time.Now())
			text, trustSaved = t, changed
			return changed, err
		})
		if err != nil {
			fatal(nil, "%v", err)
		}
		fmt.Fprint(out, text)
	}
	if *machine {
		if !settings && !tc.any() {
			fatal(nil, "-machine needs a setting: -password, -set-password, -server, -server-key, -name, -totp, -idle-minutes, -lock-on-end, -sound, -unattended-admin, "+
				"-trusted, -untrust, -untrust-all, -trust, -trust-remember or -trust-remember-days")
		}
		if settings || trustSaved {
			fmt.Fprintln(out, "Service settings saved; the service applies them within a few seconds.")
		}
		return
	}

	// The installed service already hosts this PC (same identity): show its
	// control window instead of starting a second host. A -profile test
	// instance has its own identity, so it may run beside the service.
	if profileName == "" && *minimized && autostartOff() && !serviceRunning() { // the logon task doesn't know the switch
		logger.Printf("Start with Windows is off; not starting")
		return
	}
	if profileName == "" && serviceOff() { // "Exit MyDesk": until a person opens it, or signs in with Start with Windows on
		if *background || *minimized && !autostartEnabled() {
			logger.Printf("MyDesk was exited on this PC; not starting")
			return
		}
		if err := turnServiceOn(!*minimized); err != nil {
			logger.Printf("start the service: %v", err)
			if *minimized {
				return
			}
			if gui {
				guiError("MyDesk is switched off on this PC and could not be started: " + err.Error())
				return
			}
			fatal(nil, "start the service: %v", err)
		}
	}
	if serviceRunning() && profileName == "" {
		if *background {
			logger.Printf("the MyDesk service is running; not starting a user-mode host")
			return
		}
		if gui { // the service hosts this PC; this process is its window, tray icon and session bar
			logger.Printf("the MyDesk service is running; this is its window (pid %d, minimized=%v)", os.Getpid(), *minimized)
			go migrateAutostart(true, logger.Printf)
			if err := runServiceFront(context.Background(), *minimized, showSignal, logger); err != nil {
				logger.Printf("window: %v", err)
				guiError("MyDesk could not open its window: " + err.Error() + webView2Hint)
			}
			if openAgain.Load() {
				singleRelease()
				_ = startApp()
			}
			return
		}
		fmt.Fprintln(out, "The MyDesk service is running on this PC; opening its control window.")
		fmt.Fprintln(out, "(To run MyDesk in user mode instead, uninstall the service: mydesk.exe -service uninstall)")
		if err := openServiceUI(); err != nil {
			fatal(nil, "%v", err)
		}
		return
	}

	// device identity: the server binds our ID to this key
	cfg, err := updateConfigFile(dir, func(c *Config) (bool, error) {
		if ok, err := c.identityKeyReady(); ok || err != nil {
			return ok && (len(c.IdentityKeyDP) == 0 || c.passPlain), err // a key or password hash still in plain text gets encrypted now
		}
		id, err := newIdentity()
		if err != nil {
			return false, err
		}
		c.IdentityKey, err = id.pkcs8()
		return err == nil, err
	})
	if err != nil {
		fatal(logger, "identity: %v", err)
	}
	ident, err := identityFromPKCS8(cfg.IdentityKey)
	if err != nil {
		fatal(logger, "identity key: %v", err)
	}

	generated := ""
	if !cfg.hasPassword() && cfg.ServerURL == "" && cfg.NoP2P && *lanMode {
		if *background {
			fatal(logger, "no password set. Run once:  mydesk.exe -set-password")
		}
		generated = randomPassword(12)
		cfg = mustSetPassword(logger, dir, generated)
	}

	setDPIAware()
	if *awake {
		keepAwake()
	}
	auth := newAuthManager(cfg)
	srv := newServer(auth, options{viewOnly: *viewOnly, noFiles: *noFiles, secureCk: *useTLS}, logger)
	srv.ident = ident
	srv.p2pID = deriveID(ident.spki)
	srv.adminPC = isElevated()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go auth.watchConfig(ctx)

	srv.rv = newRendezvous(srv)
	go srv.rv.run(ctx)
	if !cfg.NoP2P {
		srv.p2p = newP2PService(srv, srv.p2pID)
		go srv.p2p.run(ctx)
	}

	if ui, err := startLocalUI(srv); err != nil {
		logger.Printf("control window: %v", err)
	} else {
		srv.ui = ui
		fmt.Fprintf(out, "  Control window: %s\n", ui.url()) // console only, never the log file
		if !*noUI && !*background && !gui {
			if err := ui.open(); err != nil {
				logger.Printf("control window: %v", err)
			}
		}
	}

	printNetBanner(out, cfg, ident)
	if gui {
		if srv.ui == nil {
			guiError("MyDesk could not start its control server (see mydesk.log).")
			return
		}
		logger.Printf("window starting (pid %d, minimized=%v)", os.Getpid(), *minimized)
		go migrateAutostart(false, logger.Printf)
		if err := runGUI(ctx, srv, srv.ui, *minimized, showSignal, logger); err != nil {
			logger.Printf("window: %v", err)
			guiError("MyDesk could not open its window: " + err.Error() + webView2Hint)
		}
		logger.Printf("window closed, exiting")
		if profileName == "" && (serviceRunning() || openAgain.Load()) { // service mode was just switched on: come back as its window
			singleRelease()
			if err := startApp(); err != nil {
				logger.Printf("restart: %v", err)
			}
		}
		return
	}
	if !*lanMode {
		fmt.Fprintln(out, "  LAN web app disabled (-lan=false). Press Ctrl+C to stop.")
		<-ctx.Done()
		return
	}

	ln, err := net.Listen("tcp", net.JoinHostPort(*bind, strconv.Itoa(*port)))
	if err != nil {
		fatal(logger, "listen on port %d: %v (is MyDesk already running?)", *port, err)
	}
	httpSrv := &http.Server{
		Handler:           srv.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          log.New(io.Discard, "", 0), // silence TLS handshake noise
	}
	scheme := "http"
	if *useTLS {
		cert, err := loadOrCreateCert(dir)
		if err != nil {
			fatal(logger, "tls: %v", err)
		}
		httpSrv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		scheme = "https"
	}

	srv.lanURLs = printBanner(out, scheme, *bind, *port, generated, *viewOnly)
	if *tunnel {
		local := fmt.Sprintf("%s://127.0.0.1:%d", scheme, *port)
		err := startTunnel(ctx, local, *useTLS, logger.Printf, func(u string) {
			fmt.Fprintf(out, "\n  Internet URL (Cloudflare tunnel): %s\n", u)
			printQR(out, u)
			logger.Printf("tunnel ready: %s", u)
		})
		if err != nil {
			logger.Printf("tunnel: %v", err)
		} else {
			fmt.Fprintln(out, "  Starting Cloudflare tunnel...")
		}
	}

	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shCtx)
	}()
	logger.Printf("MyDesk %s LAN app on %s://%s", version, scheme, ln.Addr())
	if *useTLS {
		err = httpSrv.ServeTLS(ln, "", "")
	} else {
		err = httpSrv.Serve(ln)
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		fatal(logger, "server: %v", err)
	}
}

// printNetBanner shows the ID-based (internet) access details.
func printNetBanner(w io.Writer, cfg *Config, ident *identity) {
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  ==============================================")
	fmt.Fprintf(w, "   MyDesk %s\n", version)
	fmt.Fprintln(w, "  ==============================================")
	if cfg.NoP2P {
		fmt.Fprintln(w, "  Serverless P2P mode is off (no_p2p in config).")
	} else {
		fmt.Fprintf(w, "  Your ID:     %s   (direct P2P, no server needed)\n", formatID(deriveID(ident.spki)))
	}
	if cfg.ServerURL != "" {
		id := "(registering...)"
		if cfg.DeviceID != "" {
			id = formatID(cfg.DeviceID)
		}
		fmt.Fprintf(w, "  Server ID:   %s   via %s\n", id, cfg.ServerURL)
	}
	fmt.Fprintf(w, "  Fingerprint: %s\n", fingerprint(ident.spki))
}

// mustSetPassword sets the password in the config file in dir (locked
// load -> modify -> save, see updateConfigFile).
func mustSetPassword(logger *log.Logger, dir, pw string) *Config {
	cfg, err := updateConfigFile(dir, func(c *Config) (bool, error) { return true, c.setPassword(pw) })
	if err != nil {
		fatal(logger, "%v", err)
	}
	return cfg
}

func printBanner(w io.Writer, scheme, bind string, port int, generated string, viewOnly bool) []string {
	var urls []string
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  ==============================================")
	fmt.Fprintf(w, "   MyDesk %s - remote access to this PC\n", version)
	fmt.Fprintln(w, "  ==============================================")
	if generated != "" {
		fmt.Fprintf(w, "\n  First run: your access password is   %s\n", generated)
		fmt.Fprintln(w, "  (change it any time:  mydesk.exe -set-password)")
	}
	if viewOnly {
		fmt.Fprintln(w, "\n  VIEW-ONLY mode: remote input is ignored.")
	}
	best := ""
	if bind == "0.0.0.0" || bind == "" || bind == "::" {
		fmt.Fprintln(w, "\n  Open on your phone:")
		primary := primaryIP()
		lanBest, tsBest := "", ""
		for _, a := range localAddrs() {
			u := fmt.Sprintf("%s://%s:%d", scheme, a.IP, port)
			label := "LAN (other adapter)"
			switch {
			case a.Tailscale:
				label = "Tailscale (works anywhere)"
				tsBest = u
			case a.IP == primary:
				label = "LAN / home Wi-Fi"
				lanBest = u
			case lanBest == "" && primary == "":
				label = "LAN"
				lanBest = u
			}
			fmt.Fprintf(w, "    %-28s %s\n", label, u)
		}
		best = lanBest
		if tsBest != "" {
			best = tsBest
		}
	} else {
		best = fmt.Sprintf("%s://%s:%d", scheme, bind, port)
		urls = append(urls, best)
		fmt.Fprintf(w, "\n  Listening on %s\n", best)
	}
	if best != "" {
		fmt.Fprintln(w)
		printQR(w, best)
	}
	fmt.Fprintln(w, "  Press Ctrl+C to stop.")
	fmt.Fprintln(w)
	return urls
}

const webView2Hint = "\n\nThe Microsoft Edge WebView2 runtime is required (https://go.microsoft.com/fwlink/p/?LinkId=2124703)."

// exitFailed is the exit code of a failure: 0 and 1 are what a process gets
// that a person ends (watchEndTask).
const exitFailed = 3

// failLog gives log.Fatal, which Wails uses, that exit code too.
type failLog struct{ io.Writer }

func (w failLog) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	pc := make([]uintptr, 16)
	for fs, more := runtime.CallersFrames(pc[:runtime.Callers(2, pc)]), true; more; {
		var f runtime.Frame
		if f, more = fs.Next(); strings.HasPrefix(f.Function, "log.Fatal") {
			os.Exit(exitFailed)
		}
	}
	return n, err
}

func fatal(logger *log.Logger, format string, args ...any) {
	if logger != nil {
		logger.Printf("FATAL: "+format, args...)
	} else {
		fmt.Fprintf(os.Stderr, "FATAL: "+format+"\n", args...)
	}
	os.Exit(exitFailed)
}
