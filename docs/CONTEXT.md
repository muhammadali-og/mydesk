# MyDesk — project context / handoff (read this first)

Last updated 2026-12-05. Purpose: let a fresh session (after compaction) continue without re-deriving anything.

## What MyDesk is
The user's own AnyDesk-style remote desktop, **free and serverless**. Devices find each other by a **10-digit ID** through free public MQTT brokers, then connect **directly with WebRTC**. Everything is **end-to-end encrypted** (MDP). Repo: https://github.com/muhammadali-og/mydesk (public, branch `main`). Web app: https://muhammadali-og.github.io/mydesk/ (GitHub Pages; `.github/workflows/pages.yml` publishes `clientweb/` on push).

Status: Windows app, Android app and web app all work. The user installed the APK and connected **phone→PC and PC→phone successfully**. The next phase is **testing every feature like a real user and fixing bugs** (list below).

## Components and key files
| Area | Path | Notes |
|---|---|---|
| Windows host + desktop app (Go 1.27, package main) | `host/` | `main.go` (modes/flags), `gui_windows.go` (Wails v2 window, `wailsHandler` injects the UI token), `tray_windows.go`, `autostart_windows.go`, `single_windows.go`, `console_windows.go`, `localui.go` (loopback UI API `127.0.0.1:47823` `/ui/api/*` with token header `X-MyDesk-UI`, `/app/` serves the embedded web app from `host/webapp/` which the build copies from `clientweb/`), `p2p.go` + `mqtt.go` + `p2p_client.go` (serverless P2P), `mdp.go` (E2E crypto), `incoming.go` (`authAndServe`, askUser), `session.go` (screen/input/clipboard/chat/perm), `fsproto.go` (files), `auth.go` (lockout), `capture_windows.go`/`input_windows.go`/`clipboard_windows.go`/`encoder.go`, `service_windows.go`/`helper_windows.go`/`svc*.go` (Windows service mode for UAC/lock screen, built in a separate session), `rendezvous.go` (optional own-server mode, legacy) |
| Unified UI (browser + Windows + Android) | `clientweb/` | `app.js` (screens, connect flow, tabs), `host.js` (this-device panels: ID, sessions, chat, request modal, host settings), `hostbridge.js` (detects bridge: `window.MyDeskHost` → desktop `/ui/api` same-origin → Android `window.MyDeskAndroid`), `p2p.js` (MQTT signaling + WebRTC client), `mqtt.js`, `mdp.js` (client crypto; security core), `viewer.js` (canvas, gestures, keys), `files.js`, `book.js` (address book + network settings), `presence.js`. Tests: `p2p.test.mjs`, `ui.test.mjs`, `mdp.test.mjs` (driven by Go) |
| Android | `android/` | Gradle 9.1, AGP 8.13.2, Kotlin 2.2.21, minSdk 26, target 35. `core/` = pure-JVM Kotlin protocol core (`MyDeskHost.kt`, `Channel.kt`, `Crypto.kt`, `Mqtt.kt`, `Session.kt`, `Encoder.kt`, `Auth.kt`, `Json.kt`, `Platform.kt` interfaces). `app/` = `AppCore.kt` (owns MyDeskHost), `HostService.kt` (foreground service), `ScreenCapturer.kt` (MediaProjection), `MyDeskAccessibilityService.kt` (input), `WebRtcFactory.kt` (stream-webrtc-android), `MainActivity.kt` (WebView + `MyDeskAndroid` JS bridge), `KeystoreIdentity.kt`, `Receivers.kt` |
| Optional relay server | `server/` | Legacy and not needed |
| Installer | `installer/mydesk.iss` | Inno Setup → `installer/Output/MyDesk-Setup-3.0.0.exe` |
| Docs | `docs/` | `PROTOCOL_P2P.md` (serverless protocol), `PROTOCOL_V2.md` (MDP §B), `PROTOCOL.md` (session messages + frame format), `PLAN_NATIVE.md` (native-app design + HostBridge contract), `ANYDESK_RE.md`, `ANYDESK_WINDOWS_APP_RE.md`, `ANYDESK_ANDROID_RE.md` (reverse engineering), `test-vectors.json` (cross-language crypto vectors) |

## Protocol in one paragraph
* **ID:** `deriveID(spki) = u64be(PBKDF2-SHA256(spki,"mydesk-id-v1",100000,8)) mod 9e9 + 1e9`.
* **Finding a host:** the host subscribes to `mydesk/v1/h/<id>` on 3 brokers (emqx, hivemq, mosquitto) and keeps a retained presence `mydesk/v1/p/<id>` = "1" or "0".
* **Handshake:** the client sends HELLO_C, the host replies HELLO_H (ECDH P-256 plus a signed transcript), then HKDF → AES-256-GCM sealed records with strict counters. The client verifies the derived ID and signature, pins the key, and asks for a fingerprint check on first contact.
* **Direct link:** a sealed `rtc_offer`/`rtc_answer` exchange (non-trickle), then the channel rebinds onto the data channel `mydesk`, framed in 16 KiB fragments (flag 0/1/2). Records are capped at 64 KiB before auth.
* **Auth:** a password proof `HMAC(PBKDF2(pw), "MDP1 auth"||TH)`, or an interactive ask → `auth_ok{perm}`. Then the session messages from PROTOCOL.md.

## Build / run / test (exact commands and quirks)
* **Windows:**
  * `.\scripts\build.ps1` runs the Go tests and builds `dist\mydesk.exe` (GUI), `dist\mydesk-console.exe`, the server binaries and the installer.
  * GUI exe build flags: `-tags desktop,production -ldflags "-s -w -H=windowsgui"`.
  * ISCC: `C:\Users\Muhammad Ali\AppData\Local\Programs\Inno Setup 6\ISCC.exe`.
* **Go tests (`cd host`):**
  * `go test ./...`
  * real P2P over the public brokers: `go test -tags public -run "Public|P2P" -v .`
  * LAN: `-tags e2e`
  * regenerate vectors: `-tags vectors`
* **Android:**
  * `JAVA_HOME=C:\Program Files\Android\Android Studio1\jbr`. The other Studio's jbr is broken.
  * **Always** set `JAVA_TOOL_OPTIONS=-Djdk.net.unixdomain.tmpdir=C:\Android\tmp`, otherwise the JDK fails with "Unable to establish loopback connection" because the temp path has a space.
  * SDK: `C:\Android\SDK`; adb at `C:\Android\SDK\platform-tools\adb.exe`.
  * Build: from PowerShell `Push-Location D:\REA\mydesk\android; [Environment]::CurrentDirectory='D:\REA\mydesk\android'; & .\gradlew.bat :core:test -PskipLive :app:assembleDebug`. `cmd /c` starts in the wrong folder.
  * APK: `android\app\build\outputs\apk\debug\app-debug.apk`.
  * Install: `adb install -r <apk>`.
* **JS tests:** `cd clientweb; node p2p.test.mjs; node ui.test.mjs`.
* **REA:**
  * The MCP server was disconnected; use the CLI: `npx -y rea-agents@6.10.1 <cmd> --json`, run from a scratch folder.
  * JADX provider: `REA_JADX_MCP_JAR=D:\REA\tools\jadx-headless-mcp-0.7.1-all.jar`; apktool: `D:\REA\tools\apktool.jar`.
  * Targets (gitignored, never commit): `D:\REA\mydesk\AnyDesk.exe`, `D:\REA\mydesk\AnyDesk.apk`.
* **Editing pitfall:** Python/bash heredocs on this machine mangle `\n` escapes and write CRLF. Use the Write/Edit tools for code, or Python with `open(..., newline='')`, then `gofmt -w`.

## How to test (helpers in `scripts/test/`)
* **Second instance on one PC (PC→PC):** set `MYDESK_CONFIG_DIR=<folder>`. Run host A headless with `dist\mydesk-console.exe -headless -noui -lan=false -keepawake=false -name PC-A` and set its password first with `-password ...`. Run app B with `dist\mydesk.exe` and another `MYDESK_CONFIG_DIR`. The local UI port falls back to random when 47823 is taken. **The single-instance mutex blocks two GUI instances**, so add a `--profile` flag if two GUIs are needed.
* **Realistic second PC:** Windows Sandbox. Enable once (admin + reboot): `Enable-WindowsOptionalFeature -Online -FeatureName Containers-DisposableClientVM`, then run the installer inside the sandbox.
* **Driving the Wails window:** **use UI Automation** with `scripts/test/uia.ps1 -ProcessId <pid> -Action list|set|click -Name <accessible name> [-Value v]`. It works while the window is visible and not minimized, and it also clicks native dialogs (e.g. the confirm "OK"). **Never use SendKeys/mouse injection:** keystrokes leaked into another window once. Screenshot with `scripts/test/winshot.ps1 -ProcessId <pid> -Out x.png`, then Read the PNG.
* **WebView2 DevTools:** `MYDESK_WEBVIEW_TEST=1` plus `WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS=--remote-debugging-port=9333` did NOT expose the port (likely a reused WebView2 process). `scripts/test/cdp.mjs` is ready if it ever works.
* **Browser pane:** `/app/` on `127.0.0.1:47823` loads client-only (no token). The GitHub Pages site is the phone path.
* **Phone:** the user installed the APK and is willing to hand the phone over USB. If adb shows nothing, the cable is charge-only or USB-debugging authorization is pending. Tell the user exactly what to tap.

## Known bugs / requests (from the user, 2026-12-05) — next work
1. **Android viewer controlling the PC:** tapping the remote-control/toolbar button sends the app to the home screen (backgrounds it) instead of acting. Hypothesis: the WebView back/navigation handling or a native dialog (`window.confirm` needs a `WebChromeClient.onJsConfirm`), or a key mapping (Meta/Home) executed locally. Check `MainActivity.kt` and `viewer.js`.
2. **"Start sharing this phone" off:** the UI says off but the "stop sharing" notification (MediaProjection/foreground) stays. Desired: hosting can stay enabled (listening), but **capture should run only while someone is connected**. Turning sharing off must stop the projection and remove the notification.
3. **Address book:** only shows devices *I* connected to. Also record **devices that connected to me** (incoming history). This needs the client to send its own ID/name in HELLO_C or after auth.
4. **PC app chat:** chat from earlier phone sessions stays under Sessions after they end. It should be per-session, or cleared/archived when the session ends.
5. More to find by exercising **every feature** in all directions (PC→phone, phone→PC, PC→PC):
   * input and gestures;
   * keyboard/IME;
   * special keys;
   * clipboard both ways;
   * file manager upload/download (Android files are disabled by design in v1);
   * chat;
   * permission toggles mid-session;
   * view-only;
   * disconnect from both sides;
   * multi-monitor;
   * quality presets;
   * recording;
   * presence dots;
   * request access with Accept / View only / Reject (including notification actions on Android);
   * unattended password;
   * lockout;
   * reconnect after network change and mobile data;
   * tray menu, autostart, the installer and uninstaller, service mode.

   Then propose improvements and new features.

## Progress log (newest first — update after every piece of work)
* **2026-12-05, round 1 verified on the user's phone** (Red Magic 5G / nubia NX659J, Android 11, phone ID 9943545557, adb serial 0123456789ABCDEF):
  * **Phone→PC passed:** Back opens and closes the toolbar and never leaves the app (bug 1 fixed); the FAB tap works; immersive mode is on in-session and off after; disconnect works; the PC history shows the phone with its ID.
  * **PC→phone passed:** sharing on with no capture and the notification "Ready for connections"; the in-app request plus a heads-up notification; accepting triggers the system capture consent, the user taps Start now, and the PC sees the live screen; on disconnect the projection count drops to 0 and the notification returns to "Ready"; switching sharing off removes the notification and stops the service (bug 2 fixed). The phone's history shows PC-A.
  * **Fixed during this test:**
    * Android JS dialogs now use our own AlertDialog titled "MyDesk" (`onJsAlert`/`onJsConfirm`/`onJsPrompt` in `MainActivity`).
    * The pill shows "Not sharing" on Android when hosting is off.
    * The 'rejected' auth message now names the device and mentions a timeout.
  * **Phone test method:** the WebView DevTools socket `webview_devtools_remote_<pid>` is exposed by the debug APK, then `adb forward tcp:9333 localabstract:webview_devtools_remote_<pid>` and `node scripts/test/cdp.mjs 9333 eval "<js>"` drive the UI exactly. Screenshot with `adb shell screencap -p /sdcard/x.png` plus `adb pull` (in Git Bash set `MSYS_NO_PATHCONV=1`). The screen timeout is 15 s, so with the user's OK use `adb shell svc power stayon usb` and restore it with `svc power stayon false`. PC windows hidden behind others: `scripts/test/winprint.ps1` (PrintWindow).
  * **Not tested yet:**
    * Controlling the phone from the PC: the Accessibility service is off and the user must enable it.
    * Mobile data.
    * Upload.
    * The installer and uninstaller.
    * Lockout in the GUI.
  * Seen once: the PC-A WebView2 crashed on start right after force-killing the previous instance. Not reproduced.
* **2026-12-05, round 1 verified PC→PC** with `dist\test\mydesk.exe --profile A` and `--profile B`, driven by UIA (IDs: A = 1205311129, B = 8594461761; profiles live in `%AppData%\MyDesk\profiles\`).
  * **Passed:** P2P connect and fingerprint check; interactive Accept, View only, and the first-contact confirm; password auth with wrong and right passwords; live stream (15 fps, 1920×1080); chat both ways; file browsing and download (hash match); permission toggle mid-session (viewer switches to view-only live); disconnect from host and from viewer; per-session chat cleared; incoming history on both sides with IDs; connect back from history.
  * **Fixed during testing:** the "From p2p." and "p2p, relayed" labels (now "Direct peer-to-peer"; Go `Relay: ip != "p2p"`, Kotlin `relay:false`, and the native message box drops "(p2p)"); the stale "session ended" home notice is cleared on tab change.
  * **Not GUI-tested:** upload (the Windows Open dialog's file-name box isn't exposed to UIA here), clipboard set (it would overwrite the user's real clipboard), and lockout (unit-tested only).
  * **Android:** all of the below builds, but is **not yet verified on the phone**. Needs the phone on USB.
  * Profile mode still shows the "Start with Windows" switch, which is a no-op there (minor).
  * `uia.ps1 click` now falls back to TogglePattern for `role=switch` checkboxes.
* **2026-12-05, round 1 of bug fixing:**
  * Bug 1 root cause: Android `OnBackPressedCallback` always did `moveTaskToBack`, and the toolbar FAB sat 12 px from the right edge, inside the system back-gesture zone. Fix: JS `window.__mydeskBack()` in `app.js` handles Back (closes panel/sheet/keyboard, opens the toolbar during a session, cancels connecting/auth, returns to Home tab) and native only backgrounds when it returns false. The FAB keeps a 28 px margin. Android session uses immersive mode (bridge `setImmersive`), and the toolbar's "Fullscreen" toggles it.
  * Bug 2 root cause: race in `HostService` — `stopHosting()` removed the foreground notification, then an async `refresh()` re-posted it with `nm.notify`. New capture mode: `capture_mode` = `connect` (default; projection only while a session exists, consent asked on connect) or `always` (unattended: one consent kept alive). Bridge: `setCaptureMode`, state `platform.captureMode`. UI: "Unattended access" switch under "Share this phone".
  * Bug 3: client sends its own ID as `from` inside the encrypted `auth` message (`authMsg()` in `app.js`). Hosts record `history` (cap 30, dedupe, unverified ID) in state; `POST /ui/api/history/clear` and Android bridge `clearHistory`. The address book shows "Connected to this device" (connect back / Save).
  * Bug 4: `host.js` keeps chat only for live sessions (`pruneChat`), and the chat card is hidden when nobody is connected.
  * New: `--profile <name>` flag (own config dir under `profiles\<name>`, own mutex, random UI port, no autostart) for two GUI instances on one PC.

## Decisions already made (don't relitigate)
* Serverless only. The user explicitly does not want to run a server, and free is required.
* One UI (`clientweb`) for every platform via HostBridge. Wails v2 + own Win32 tray; Inno Setup.
* Android host in native Kotlin (not gomobile, not Capacitor), with Accessibility input. AnyDesk instead uses OEM-signed plugin APKs, which we can't.
* Android MediaProjection: one consent, kept alive while sharing. Android files are off in v1.

## Working agreements with the user
* Follow CLAUDE.md model routing: Opus for design/security, Sonnet for implementation and review, Haiku for simple tasks. Use up to 8 sub-agents and verify their results.
* Ask only when truly blocked; otherwise act. Downloads and licenses were approved for this project (Android SDK, Gradle/Maven deps, Inno Setup, Wails, REA engines).
* Commit and push to `muhammadali-og/mydesk` when work is verified. Never commit `.apk`, `.exe`, configs or secrets.
* The user may ask to shut down the PC at the end: `shutdown /s /t 120` (cancel with `shutdown /a`).
