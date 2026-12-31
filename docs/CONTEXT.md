# MyDesk — project context / handoff (read this first)

Last updated 2026-12-31. Purpose: let a fresh session (after compaction) continue without re-deriving anything.

## What MyDesk is
The user's own AnyDesk-style remote desktop, **free and serverless**. Devices find each other by a **10-digit ID** through free public MQTT brokers, then connect **directly with WebRTC**. Everything is **end-to-end encrypted** (MDP). Repo: https://github.com/muhammadali-og/mydesk (public, branch `main`). Web app: https://muhammadali-og.github.io/mydesk/ (GitHub Pages; `.github/workflows/pages.yml` publishes `clientweb/` on push).

Status (2026-12-31): **v4.1.0** (Windows installer + exes, two signed Android APKs, relay servers) at https://github.com/muhammadali-og/mydesk/releases. New: a one-page installer without administrator, Normal or Administrator chosen in the app, End task closes MyDesk completely, new names show everywhere, steadier online status and clicks. 4.0.0 brought the new look (rules in `DESIGN.md`). See the newest progress-log entry, which also says what still needs a real device. ROADMAP tiers 1 and 2 are done except #17 (code signing needs the owner).

## Components and key files
| Area | Path | Notes |
|---|---|---|
| Windows host + desktop app (Go 1.27, package main) | `host/` | `main.go` (modes/flags), `gui_windows.go` (Wails v2 window, `wailsHandler` injects the UI token), `tray_windows.go`, `autostart_windows.go`, `single_windows.go`, `console_windows.go`, `localui.go` (loopback UI API `127.0.0.1:47823` `/ui/api/*` with token header `X-MyDesk-UI`, `/app/` serves the embedded web app from `host/webapp/` which the build copies from `clientweb/`), `p2p.go` + `mqtt.go` + `p2p_client.go` (serverless P2P), `mdp.go` (E2E crypto), `incoming.go` (`authAndServe`, askUser), `session.go` (screen/input/clipboard/chat/perm), `fsproto.go` (files), `auth.go` (lockout), `capture_windows.go`/`input_windows.go`/`clipboard_windows.go`/`encoder.go`, `service_windows.go`/`helper_windows.go`/`svc*.go` (Windows service mode for UAC/lock screen), `admin_windows.go` (administrator access: every injected click and key goes through `injectInput`'s `ok(...)`), `portmap*.go` (a port from the router), `fspace.go` (files beside the mouse), `scale_windows.go` (sharp scaling on the graphics chip), `rendezvous.go` (optional own-server mode, legacy) |
| Unified UI (browser + Windows + Android) | `clientweb/` | `app.js` (screens, connect flow, tabs), `host.js` (this-device panels: ID, sessions, chat, request modal, host settings), `hostbridge.js` (detects bridge: `window.MyDeskHost` → desktop `/ui/api` same-origin → Android `window.MyDeskAndroid`), `p2p.js` (MQTT signaling + WebRTC client), `mqtt.js`, `mdp.js` (client crypto; security core), `viewer.js` (canvas, gestures, keys), `files.js` (one card per copy: `startJob`), `clipsync.js`, `pace.js`, `info.js` (connection panel, `judge()`), `book.js` (address book + network settings), `presence.js`. Tests: `p2p.test.mjs`, `ui.test.mjs`, `mdp.test.mjs` (driven by Go) |
| Android | `android/` | Gradle 9.1, AGP 8.13.2, Kotlin 2.2.21, minSdk 26, target 35. `core/` = pure-JVM Kotlin protocol core (`MyDeskHost.kt`, `Channel.kt`, `Crypto.kt`, `Mqtt.kt`, `Session.kt`, `Encoder.kt`, `Auth.kt`, `Json.kt`, `Platform.kt` interfaces). `app/` = `AppCore.kt` (owns MyDeskHost), `HostService.kt` (foreground service), `ScreenCapturer.kt` (MediaProjection), `MyDeskAccessibilityService.kt` (input), `WebRtcFactory.kt` (stream-webrtc-android), `MainActivity.kt` (WebView + `MyDeskAndroid` JS bridge), `KeystoreIdentity.kt`, `Receivers.kt` |
| Optional relay server | `server/` | Legacy and not needed |
| Installer, release | `installer/mydesk.iss`, `.github/workflows/release.yml` | Inno Setup → `installer/Output/MyDesk-Setup-<AppVersion>.exe`. `AppVersion` is the one version for Windows, Android (`versionName`, `versionCode` 3.1.0 → 30100) and the update check. A `v*` tag builds and publishes the release |
| Docs | `docs/` | `PROTOCOL_P2P.md` (serverless protocol), `PROTOCOL_V2.md` (MDP §B), `PROTOCOL.md` (session messages + frame format), `PLAN_NATIVE.md` (native-app design + HostBridge contract), `ANYDESK_RE.md`, `ANYDESK_WINDOWS_APP_RE.md`, `ANYDESK_ANDROID_RE.md` (reverse engineering), `test-vectors.json` (cross-language crypto vectors) |

## Protocol in one paragraph
* **ID:** `deriveID(spki) = u64be(PBKDF2-SHA256(spki,"mydesk-id-v1",100000,8)) mod 9e9 + 1e9`.
* **Finding a host:** the host subscribes to `mydesk/v1/h/<id>` on 3 brokers (emqx, hivemq, mosquitto) and keeps a retained presence `mydesk/v1/p/<id>` = "1" or "0".
* **Handshake:** the client sends HELLO_C, the host replies HELLO_H (ECDH P-256 plus a signed transcript), then HKDF → AES-256-GCM sealed records with strict counters. The client verifies the derived ID and signature, pins the key, and asks for a fingerprint check on first contact.
* **Direct link:** a sealed `rtc_offer`/`rtc_answer` exchange (non-trickle), then the channel rebinds onto the data channel `mydesk`, framed in 16 KiB fragments (flag 0/1/2). Records are capped at 64 KiB before auth.
* **Auth:** a password proof `HMAC(PBKDF2(pw), "MDP1 auth"||TH)`, or an interactive ask → `auth_ok{perm}`. Then the session messages from PROTOCOL.md.

## Build / run / test (exact commands and quirks)
* **Second laptop (since 2026-12-21; the paths below for `C:\Android` and Android Studio are the first PC's):**
  * Repo at `D:\mydesk`. Go at `C:\Program Files\Go\bin`. JDK 17 at `C:\Program Files\Microsoft\jdk-17.0.21.103-hotspot` (set `JAVA_HOME`; no `JAVA_TOOL_OPTIONS` needed).
  * Android SDK at `D:\Android\sdk` (`android\local.properties`, gitignored). Emulator AVD `mydesk35` (Android 15, x86_64) in `D:\Android\avd`: set `ANDROID_AVD_HOME=D:\Android\avd` and run `D:\Android\sdk\emulator\emulator.exe -avd mydesk35 -gpu swiftshader_indirect`. For a second look at it from Chrome on this PC, start Chrome with `--disable-features=WebRtcHideLocalIpsWithMdns` (the emulator can't resolve `.local` names). If its screen goes black (little free memory), `adb reboot` helps.
  * **Android release key:** `D:\Android\mydesk-release.jks` (alias `mydesk`, SHA-256 `8E:94:A4:CD:…:D2:0C`), password in `D:\Android\mydesk-release-password.txt`. Never commit them, and keep a backup: an APK signed with another key can't update the installed app. Build: set `MYDESK_KEYSTORE` and `MYDESK_KEYSTORE_PASSWORD`, then `gradlew :app:assembleRelease`.
  * The MyDesk service is installed on this laptop too. A test host must use `-profile <name>` (for example `mydesk-console.exe -profile pcb -headless -noui -lan=false`), or it just opens the service's window.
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
  * APK: `android\app\build\outputs\apk\standard\debug\app-standard-debug.apk` (and `control`).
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
* **2026-12-31, v4.1.0: the owner's list of the same day:**
  * **Old names:** a trusted device kept the name it was approved with, on Windows and Android. Its key proves who it is, so the name in its hello counts now and is stored (`touchTrusted`, `TrustStore.touch`). A resumed session keeps the approved name on purpose (`TestResumeKeepsApprovedName`). In the app there is one name for both directions (*Your name* is only on the web page). The address book follows a device that is renamed unless the user named it (`aliasFor`, `host` in the entry); entries from before 4.1 are asked about once, after the session.
  * **Renaming asked for an administrator** in administrator mode: a change of the name alone goes to the helper, which saves it (`onlyName`, `saveOwn`). After any Windows prompt the window comes to the front again (`serviceFront.back`).
  * **"Offline" although it is on:** the app asked only the first broker that answered. Now all (`presence.js`), and hosts repeat "online" every 3 minutes; Android also corrects a late last will.
  * **Left button:** a press or release that gets lost with nothing after it is sent again only after 0.4 s or more, and so long the button is held there. Six empty messages (`nop`) follow each one (`nudge` in `viewer.js`). Measured between two browsers, 10 % loss, 50 ms there and back: later than 0.2 s without them 48 of 480, with them 4 of 479.
  * **End task** (taskbar, Task Manager) is the same as Exit now: the front sends its process number, the helper reads its exit code (`watchEndTask`). Windows' `EndTask` leaves 0, the Task Manager 1; MyDesk's own failures end with 3 (`exitFailed`), so a crash never switches the service off. **New code in the front must not exit with 0 or 1 without `front/quit`.**
  * **Installer:** one page with *Install*, for this user, no administrator (`PrivilegesRequired=lowest`). A MyDesk that an administrator installed is updated in Program Files as before. The service, chosen in the app as *Administrator* (was *service mode*), still runs from Program Files and sets its firewall rule itself (`allowFirewall`).
  * **Changed settings went unnoticed** when two saves fell in the same tick of the clock (up to 15 ms): the other process compared only the file's time. It compares the file itself too now (`configFile` in `auth.go`; every save makes a new file).
  * **Tested:** all host, web and Android core tests; `service.yml` on throwaway PCs: End task both ways and a crash, a new install, an update with the service, uninstall, 4.0.0 with its service updated to this version.
  * **Not tested:** the "End task" entry of a real Windows 11 taskbar (Windows' `EndTask` function was), whether Windows' firewall asks after an install without administrator, two real devices.
* **2026-12-30, v4.0.0: the new look** (asked for by the owner on 2026-12-28, tried and approved by them on 2026-12-30). What the apps do is unchanged except where it says so. Rules, colours and movements: `DESIGN.md`.
  * **Every device is a place:** a picture drawn from its key (`place.js`), day when it is online, night when it is not. Connecting is a road between two places, then a "Connected" card that moves into the session bar.
  * **Settings** show one topic at a time, with what is set now beside each. **New there:** *Look* (like this device, day, night; `look.js`, kept on this device only; the Windows title bar follows). The change spreads from the button with a soft, glowing edge (`setLook` in `app.js`).
  * **Side menu:** the round button on its edge folds it to its pictures (`foldNav` in `app.js`, remembered on this device). A phone keeps its tabs at the bottom.
  * **Session:** the three lines open the *Menu* (was *More*); the bar shows signal, a word for the connection, delay and time.
  * **Controlled PC:** the small bar is drawn new (`host/sessionbar_windows.go`): what they can do, for how long, who. Android notifications and the local network page follow the same look.
  * **Security:** an uninvited `auth_ok` could skip the comparison of the fingerprint on a first contact, and with two requests waiting a click could let in the wrong one. 3.7.1 and older have both faults.
  * **Tested:** every screen on test data (computer and phone, light and dark) for contrast, sizes and overflow; every button pressed; what the main tasks send compared with the old version; the real Windows window on a hidden desktop; host, server and Android core tests.
  * **Not tested:** a real phone, a session between two real devices, the bar during a real session. The first change of day and night after a start can hesitate for a moment (the graphics chip prepares the blur).
* **2026-12-29 (evening), v3.7.1: mouse and keyboard** (the owner's report: side buttons do nothing there, the left button clicks by itself):
  * **Side buttons:** the viewer sent every button it didn't know as the left one, and the host pressed the left one for every number it didn't know. Now 3 and 4 are back and forward (`sidebuttons` in `hello`; an older host gets Alt+Left/Right, a phone's Back is pressed).
  * **Clicks by themselves:** Windows tells a double-click by when presses arrive, and after a stall of the connection several arrive at once. The viewer says which press is a click of its own (`new`), and the host keeps it apart (`keepApart`).
  * **Found in a review of the whole input path:** the second press of a double-click lands where the first did (a slip of 2 px in a smaller picture was too far there); drags go on past the edge of the picture; a character whose key would give another one there is typed (`typedAs`: numpad `*` and `+`, Caps Lock on one side only, letters that keyboard lacks); Ctrl and Shift are let go when the focus leaves the picture; no input while a session is being resumed; swapped mouse buttons on the PC; AltGr; PrtSc; browser and media keys.
  * **Known limits:** the button is really held down there until its release arrives, so while the connection stalls a scroll arrow can go on; accents made with a dead key arrive without the accent.
  * **Tested:** `TestMousePC` (`host/mouse_pc_test.go`, run by `service.yml`) with a real window on a throwaway PC, unit tests, the viewer page in Chrome with real presses, the phone's core tests.
* **2026-12-29, v3.7.0: the owner's list of 2026-12-28:**
  * **Administrator access** (`admin_windows.go`, PROTOCOL_V2 B4b): in service mode the injected input is SYSTEM's, so a viewer let in with Accept could answer Windows' prompts. Now `perm.admin` is a permission of its own: off after Accept and support codes, on for the password and trusted devices (Settings, `-unattended-admin`). Without it each click and key is checked right before it is sent. The viewer sees why and can ask; MyDesk's prompt on its private desktop answers. Without service mode the same button offers to switch it on. **New code that injects input must go through `ok(...)` in `injectInput`.**
  * **The crash:** Wails ends the program when WebView2's browser process dies, with a message box owned by the hidden window, so it showed up when opening from the tray. The patched `go-webview2` (`MYDESK_PATCH.md`) starts the engine again; sessions go on.
  * **Startup list:** MyDesk starts from the `Run` key now, so Windows Settings and the Task Manager show it, and their switch (`StartupApproved`) counts, in service mode too (controls 201/202). The tray icon is retried at sign-in and comes back when Explorer restarts.
  * **One Exit** in the tray menu; it is the complete one.
  * **"That PC is busy"** was a guess from missing pictures and processor load. The host is now told how many pictures are wanted (`want` in `stat`) and says how the picture is made (`via`); `judge()` blames a side only on evidence and after 3 seconds.
  * **Smoothness:** the encoder no longer waits for the next screen change; pictures follow the screen's own rhythm; fewer and finer quality steps without restarting the encoder; no waiting buffer at the viewer (`playout-delay`); text tiles don't flip; AMD's padding (NAL type 12) no longer looks like a full line. Pictures made smaller are scaled with Lanczos on the graphics chip.
  * **Copying files:** OneDrive files (reparse points) were refused, and over 20 MB nothing was said. Both work now, and every copy has a card (name, n of m, size, speed, time left, Cancel, why not). Files share the line with the mouse (`filePace`: about 80 ms of data under way).
  * **Direct connections more often** (`portmap.go`): a port from the router by NAT-PMP or UPnP while a viewer connects, given back at the end (`no_port_map` switches it off).
  * **Phone:** the picture stays clear of round corners, swipes reach a controlled phone as swipes, typing with autocorrect, Back opens the toolbar, the screen stays on, sessions survive other apps (`ViewService.kt`), chat and Disconnect in the notifications, a warning about scams in the request prompt.
  * **Also:** settings per device, shortcuts with Ctrl+Alt+Shift, *Copy link*, "This PC has no active screen" instead of a dead session.
  * **AnyDesk studied again** (its Windows and Android builds, help pages): ideas only, no code, texts or artwork.
  * **Measured** on this laptop, viewer and host on the same machine, 3.6.0 against 3.7.0: delay from a change on the screen to the change in the viewer 116 to 166 ms → 50 to 66 ms (three runs, median); pictures shown 45 to 49 → 42 to 52 a second; when a simulated line drops to half its speed, the worst delays (95th percentile) 2.3 s → 0.5 s.
  * **How it was tested:** all host, web and Android tests; four reviews of the parts and two of the whole.
    * **On throwaway Windows PCs at GitHub:** administrator access with real programs and Windows' own prompt, dimmed or not, up to the lock screen (`host/admin_pc_test.go`, `scripts/test-admin.ps1`, both run by `service.yml`); install, Exit, crash, two updates in a row and Start with Windows for the service (`scripts/test-service.ps1`); two copies of MyDesk with a clipboard each: text, a file, a folder and 60 MB in both directions with Ctrl+C and Ctrl+V in Explorer.
    * **On the laptop:** every tool and panel at PC and phone size, a 30 MB upload and download, a forced drop with resume, the window after its browser engine was ended again and again.
    * **Update from 3.6.0** with the real installers on a throwaway PC, as an app and as a service: settings, password and ID stay, MyDesk appears in Windows' startup list, and an update leaves it switched off when it was off. The Android app over 3.6.0 likewise.
    * **On an emulated phone (Android 15):** as viewer (picture below the round corners, toolbar with Back, Files, the session survives 20 s in the background) and controlled from a browser (swipe, wheel, tap, typing). `uiautomator` switches accessibility services off while it reads the screen, so check with screenshots.
  * **Not tested:** two real PCs over the internet, a real phone, a real router with a free port (this laptop's offers none), a real OneDrive file, NVIDIA and AMD, HDR, several monitors, the switch from the normal app to service mode at a viewer's request.
  * **Known limits:** a program that the viewer started can swap windows between the check and the click (`shortcut:` in `admin_windows.go`; the full fix is to inject with the user's rights). An interrupted copy starts again at its first file, and a PC in service mode offers no resume at all. The clipboard number is read after the page has read the clipboard (`beforePaste`): a program that hands over its data only when asked could make an old copy look new (not seen on Windows 10).
* **2026-12-23 (evening), v3.6.0: the owner's test report of 3.5.0:**
  * **Exit completely** (`serviceexit_windows.go`): closing the window or ending the task never stopped the service, so trusted devices could still connect. A private service control (200), which Windows lets signed-in users send, makes the service set itself to manual start and stop. "Manual and not running" is the only record of "off". Opening MyDesk starts it again (users get SERVICE_START and nothing else), and it sets itself back to automatic. **Never send control 200 or `-service start` to the owner's installed service in a test.** `.github/workflows/service.yml` tests install, exit, reopening, crash and uninstall on a throwaway Windows runner.
  * **Second pointer while dragging a window:** Windows draws the pointer into the picture then (`PointerVisible` = 0 in desktop duplication while the cursor is showing). The host says `drawn` in `cur` and the viewer hides its own.
  * **Phone as viewer** (`viewer.js`): picture at the top, trackpad by default, the pointer as large as in the picture (at least 13 px). A device that has no pointer to show (phones) gets Touch, also from a PC.
  * **"Balanced, reduced":** the viewer's own decoder check, not the internet. Dropped frames count only when decoding fills the time. It goes back up after 20 calm seconds; a failed try doubles the wait. The Quality panel says so.
  * **"Slow internet" on good lines:** a processor at its limit delays answers just as a slow line does, so `judge()` now looks at the load of both sides first. The service's own process ran at normal priority (now raised in `svclink.go`, like the helper's).
  * **Match my window** took the largest resolution that fits into the window, which made everything big. Now the closest shape at about the usual size, or no change. Not offered on phones.
  * **Android host:** the captured texture goes straight to the encoder, up to 60 pictures a second and 1920 px where the chip can; a Wi-Fi lock during sessions. `noinput` and `touch` in `hello` replace an error for every mouse move. A muted phone is silent for the viewer. Stop and swiping the app away say goodbye, so the PC doesn't try to reconnect (swiping: only when the screen is captured per connection).
  * **Android updater** (`Updater.kt`): asks GitHub once a day, downloads this build's APK on a tap, checks SHA-256 (from GitHub's API), package, version and signing key, then Android asks.
  * **AnyDesk's iOS app** (static look at the .ipa): a viewer plus a broadcast extension that shows the iPhone's screen. Nothing that controls the iPhone; Apple has no way for it.
  * **Measured** on this laptop (host and viewer on the same machine): 1080p at 59 pictures a second sent, 54 shown; with all four threads busy 38 to 56 sent, no freezes.
  * **A hang when a session ended while sound was on** (`WebRtcFactory.kt` `fireClosed`; 3.5.0 has the same code): the closing ran on WebRTC's own thread and could wait for itself forever. The phone then kept its screen capture and "Connected" with nobody there. Closing now runs on another thread.
  * **Tested live:** viewer at phone size and in a PC window against this laptop; the signed phone-control app on the emulator with a Chrome viewer: picture and colours, turning the phone, a tap, "view only" with one notification, volume 0 is silent, Disconnect and swiping away (3 times, with sound), the JPEG fallback, finding, allowing and downloading an update up to Android's question. The service on a GitHub runner.
  * **Not tested:** smoothness on a real phone (the emulator draws in software, 4 to 9 pictures a second; no comparison with 3.5.0 was possible); H.264 on a phone's chip; whether Play Protect minds the new "install apps" permission; the pointer while dragging a real window; AMD and NVIDIA; two real internet lines; Exit on an owner's own PC.
* **2026-12-23, v3.5.0: sharp in every window size, and an answer to "why did it lag":**
  * **The owner's reports:** good in full screen but blurry in the window (the browser shrank the picture); after full screen a maximized window's page stayed too large; a session to a friend's laptop lagged and stopped, with no way to tell why. The normal APK of 3.4.1 installs on the friend's phone after Google's "Scan app".
  * **Picture fits the window** (`fit` in `hello`, `viewer.js` `fit4host`): the host scales to exactly the window's pixels before encoding, shown 1:1. The wanted scale comes from the monitor's shape, never from the rounded picture (that looped at some zoom levels).
  * **Window after full screen** (`gui_windows.go`): Wails' last WM_SIZE came before the frame was back, so one more is posted.
  * **Match my window** (`screenfit_windows.go`): a temporary resolution (CDS_FULLSCREEN), undone at the session's end. Windows refuses changes while the PC is locked or shows UAC, so undoing is retried every 2 s.
  * **Connection panel** (`info.js`, `linkstat_windows.go`): speed, delay, frame rate, a verdict (internet, that PC, this device), a history, and an optional line on the picture. The message after a lost connection says the likely cause.
  * **Extra-sharp text** (`fine.go`): parts at rest that 4:2:0 would blur come once more as PNG tiles over the video.
  * **Video on the graphics chip** (`gpu_windows.go`): capture, scaling, NV12 and encoding without copies. On this laptop 1080p went from 31 to 55 fps and from 27.5 to 3.2 ms of processor time a frame. Falls back to copying, then software, then JPEG.
  * **Fixed on the way:** about 55 MB leaked at every encoder re-open (in 3.4.1 too; IMFShutdown was missing). A quality change re-opened the encoder. On a busy viewer a new picture size could freeze for seconds: browsers queue 8 frames while the decoder starts, then drop them all and ask again; the host now sends few frames for 600 ms (`videoCalm`).
  * **Measured** in Chrome against a view-only host on the same laptop: 56 fps received, 51 shown, no freezes; 45 window sizes in a row with two cores busy: at most 1.4 s to the new size, nothing dropped.
  * **Not tested:** a real resolution change (only CDS_TEST and unit tests), two monitors, AMD and NVIDIA chips, service mode with UAC and lock screen, two real PCs over the internet.
  * **Test hosts need `-noui`:** without it the control page opens in a browser on the laptop's screen, and its Disconnect ends the test.
* **2026-12-22 (night), v3.4.1: an APK that friends can install:**
  * **Report:** Play Protect said "App blocked to protect your device" on the phones of the owner and a friend (Android 11 and 12), from every file manager and WhatsApp.
  * **Cause:** Google's rule, not the signature or the Android version: in selected countries a downloaded app that declares an accessibility service, SMS access or a notification listener is refused (https://developers.google.com/android/play-protect/warning-dev-guidance). The dialog text is word for word the one on that page.
  * **Fix:** two product flavours of the same app and key. `standard` (`MyDesk-x.y.z.apk`) has no accessibility service, neither in the manifest nor in the code; `control` (`MyDesk-x.y.z-phone-control.apk`) is the app as before. `CONTROLLABLE` tells the page which one it is. Sources in `android/app/src/standard` and `src/control`.
  * **Build paths:** `outputs/apk/<flavour>/<type>/app-<flavour>-<type>.apk`; lint is `:app:lintStandardDebug`.
  * **Not tested:** Play Protect itself. It depends on the country and can't be reproduced on the emulator: the friend's phone is the real test.
* **2026-12-22 (evening), v3.4.0: sharp picture, one pointer, real full screen:**
  * **What the owner reported** (their main PC controls this laptop, installed 3.3.0, service mode), **and what was done:**
    | Report | Cause | Fix |
    |---|---|---|
    | Bad picture with every quality setting, small stalls | a constant bitrate that never grew past its start: after a page change the picture stayed at 22–29 dB, even on a fast link, and refining stopped after 10 frames | a quantizer per frame and finer frames once the screen rests (`videoqp.go`), High profile, up to 40 Mbit/s (`netrate.go`) |
    | A second cursor follows the mouse | the pointer was painted into the picture | pointer sent apart (`cursor_windows.go`, `viewer.js`) |
    | Full screen isn't full | WebView2 only fills its own window | the window itself goes full screen (`gui_windows.go windowAPI`), plus *Fill screen* against borders |
    | The update switch asks for the administrator; no "check now" | it was a machine-wide setting like the password | own calls `/ui/api/update/auto` and `/update/check` (`update.go`), no approval needed |
    | (found while testing) reds and greens slightly off | converted as BT.601, shown as BT.709 | BT.709 (`bgraToNV12`) |
  * **Measured over simulated links** (real encoder and sending code): after a page change the old build never got sharp (38 dB); the new one needs 0.1–0.6 s at 25 Mbit/s and 0.8–1.4 s at 5 Mbit/s, and ends at 43–46 dB; at 1 Mbit/s it takes a few seconds. Scrolling: 41 instead of 35 dB with less data.
  * **Tested live:** emulator (Android 15) as the viewer: picture and pointer. Chrome viewer against a `-viewonly` test host (50 of 60 frames a second presented, no freezes, colours, pointer); the real app window on a separate Windows desktop (full screen 1920×1080 without a frame, Esc stays, shortcut, leaves when the session ends, *Fill screen*, *Check now*).
  * **Review (Opus):** 9 findings, all fixed. The worst: a viewer could crash the host with `{"t":"mon","i":-1}` sent twice; a small change right after a new page held up a slow link for seconds; pointers larger than 128 px vanished for touch viewers.
  * **Test trick:** the app can run on its own desktop (`CreateDesktop`, `STARTUPINFO.lpDesktop`), so nothing shows on the owner's screen. For DevTools build with a Go `-overlay` that adds the port to `browserArgs` in `third_party/go-webview2/pkg/edge/chromium.go`; the environment variable alone does nothing.
  * **Not tested:** the owner's real pair of PCs; the switch without approval in an installed service (automated test only); AMD and NVIDIA encoders; everything under "Not tested" of 3.3.0.
* **2026-12-22, v3.3.0: the owner's bug list, smooth video, copy and paste like AnyDesk:**
  * **What the owner reported, and what was done:**
    | Report | Cause | Fix |
    |---|---|---|
    | The phone stayed in control after MyDesk was closed or ended in the Task Manager | in service mode the session lives in the SYSTEM service; window and tray were decoration | the **front** (`host/front.go`, `servicefront_windows.go`): sessions end when it ends. An always-on-top bar shows who is connected (`sessionbar_windows.go`) |
    | Browser menu on right-click, many windows from the tray | the service's window was an Edge app window | the front uses the desktop app's WebView2 window, one per user |
    | No way to change lasting access | only Remove existed | "Change time" per device (`trust.go`); in service mode the window can only shorten |
    | Password and settings locked in service mode | machine-wide settings | the window asks Windows for administrator approval (`machinepatch.go`); password and two-step codes only while nobody is connected |
    | Phone: no landscape, toolbar doesn't fit, right-click toggles by itself, states unclear | | Rotation tool, short-screen layouts, one-shot right-click, every tile shows its state (`viewer.js`, `app.js`, `style.css`, `MainActivity.kt`) |
    | No sound on the phone | restarted timestamps after a pause; a refused autoplay said nothing | `audio.go`; the Sound tile says "On, silent" when the PC sends nothing |
    | Video not smooth | pion's GCC took a still screen for a slow link; 30 fps; software encoder; JPEG for good after a slow start; every frame copied to a canvas | `netrate.go`, `backlog.go`, graphics-chip encoder, 60 fps, 20 s before JPEG, the `<video>` element is shown directly (`viewer.js showVideo`) |
    | Copy and paste of files and folders | upload only, no folders | `clipfiles*.go`, `localclip.go`, `clipsync.js`; the host announces copies |
  * **AnyDesk study:** `docs/ANYDESK_BEHAVIOUR_RE.md`.
  * **Reviews of the whole repo (Opus):** 15 findings in viewer and Android, 11 + 6 in the Windows host; fixed except those in ROADMAP. The worst: files queued for one PC went to the next one connected; a stranger could fill the host's memory with extra data channels before signing in; locking an Android host ended sharing; downloads and recordings on Android vanished.
  * **Measured** (one laptop, moving text at 1080p): 48 of 50 decoded frames reach the screen, 26 before the canvas copy was removed. **Measure `presentedFrames`, not decoded frames.** A hidden browser pane draws ~3 frames a second: use puppeteer with Chrome.
  * **Tested live:** PC→PC (video, recording, copy and paste of text, folders and 30 MB both ways on two window stations); emulator→PC (landscape, keyboard with toolbar, Back, right-click tile, file download, recording); viewer→emulator with a lock and unlock in between; settings in service mode through a stand-in for the UAC prompt.
  * **Not tested:** a real phone; sound by ear; the new service mode as an installed service (front, bar, UAC prompt, sign-out); the installer step of the one-click update (3.2.0 → 3.3.0 is the first chance); AMD and NVIDIA encoders; Wake-on-LAN; power actions; two real screens.
  * **Known:** in service mode the address book of the old Edge window is not carried over. Two browser profiles, no import.
* **2026-12-21 (night), v3.2.0: tier 2, tier 3 and a new look:**
  * **Messages and permissions:** PROTOCOL_V2 B3d (support codes), B3c (two-step codes) and B4a (everything else).
  * **Where things are:**
    | Feature | Windows host | Android host | Viewer |
    |---|---|---|---|
    | Two-step codes, weak passwords | `totp.go`, `password.go` | `Totp.kt`, `WeakPassword.kt` | `app.js` (sign-in), `host.js` (setup) |
    | Support code, switch sides | `support.go` | `SupportCode.kt`, `Session.kt` | `host.js`, `app.js switchSides` |
    | Sound (Opus) | `audio_windows.go` | `Sound.kt` (playback capture; the microphone is never read) | `p2p.js`, `app.js applySound` |
    | Clipboard pictures and files, drop to upload | `clipfiles*.go`, `fsproto.go` (`@clipboard`, `@downloads`) | drop to upload only | `clipsync.js`, `files.js` |
    | Pointer strokes | `draw_windows.go` | `DrawBoard` in `Extras.kt` | `viewer.js` |
    | Wake-on-LAN | `wake.go` | `Wake` in `Extras.kt` | `wake.js`, `book.js` (`macs`) |
    | Power, system info | `service_windows.go`, `sysinfo_windows.go` | `Device.kt` (info only) | `app.js` (`p-power`, `p-system`) |
    | Files | `fsproto.go` | `Files.kt`, `SafStore` in `Device.kt` | `files.js`, `host.js` (shared folders) |
    | One-click update | `update.go` (SHA-256 from the release) | none | `host.js` |
  * **Look: read `DESIGN.md` first (the rules and why).** Every device has a landscape drawn from its key (`place.js`, tested by `place.test.mjs`): sun = online, moon = offline, dashed = never reached. `stage.js` lets it grow out of its tile while connecting. It helps to recognise a device and is never called proof: the first contact still compares the fingerprint. Colours, sizes and spacing are tokens in `:root` of `clientweb/style.css`, light and dark, following the device or Settings > Look (`look.js`, a plain script in the head so that the first picture is right; `mydesk.look` in this device's storage, `<html data-look>`); hex because older Android WebViews can't read oklch. The font is shipped with the app (`atkinson.woff2`, Atkinson Hyperlegible Next, licence in `atkinson-OFL.txt`), so it works offline and asks no third party.
  * **Settings:** one topic at a time (`topics()`, `showTopic()`, `openTopic()` in `app.js`). A topic is a `<section class="topic" data-group="name" data-ic="sign">` in `index.html`; the list builds itself from the ones that are not hidden, and `data-sub` is the line under the name (`say()` in `host.js`). `placeOf(id)` gives the picture of a device in the address book, null for anybody else.
  * **Small bar on the controlled PC** (`host/sessionbar_windows.go`): a layered window, drawn in memory with smooth edges (`round`) and shown with `UpdateLayeredWindow`; slides in unless Windows' animation switch is off. `frontSession.Since` gives the minutes. Picture of it without touching the owner's screen: `MYDESK_BAR_SHOT=x.png` with the test binary on its own desktop.
  * **Session layouts (class on `#app`):** `desk` (bar on top), `up` (phone upright: state on top, tools below), `wide` (phone sideways: tools at the side), `float` (bar hidden behind the small button). One panel shows at a time.
  * **Security rules in the page:** `auth_ok` counts only while the page waits for it and only after the fingerprint was compared on a first contact; a key that came from an imported file is compared once too. The request window never changes the device it asks about, takes a yes only after 0.7 s, and sends one answer. (3.7.1 and older lack these.)
  * **Reviews (Opus):** design, 8 findings, all fixed. Security, no critical ones; 2 medium and 4 low, all fixed:
    * A view-only viewer could read the support code off the screen. No code can be made during a session now, and any new session ends one.
    * In service mode a viewer could click the "create a code" box and the plain accept box. Remote input and capture pause while either shows.
    * Turning two-step codes on or off signs LAN page logins out; taking Clipboard away stops a running clipboard transfer; 50 wrong support codes instead of 5 end a code; a late clipboard answer no longer replaces the viewer's clipboard.
  * **Tested live** (browser pane and `-profile` hosts on one laptop): PC to PC both ways, two viewers at once with different permissions, switch sides, request dialog, files, drop to upload, sound, pointer, system info, two-step and support-code sign-in, all screens at 1280 and 375 px.
  * **Tested live on the Android 15 emulator** (signed 3.2.0 APK installed over 3.1.0, ID and address book kept):
    * **PC to phone:** `MYDESK_DIAL_ID=<id> MYDESK_DIAL_CODE=<code> go test -tags public -run DialSupport -v .` offers video and sound tracks like a real viewer: support-code sign-in, VP8 picture, Opus packets, a file both ways in the shared folder, system info.
    * **Phone to PC:** password sign-in, picture, toolbar, System and Files panels, Disconnect.
    * **Bugs this found, both fixed:** every read of `pc.transceivers` disposes the objects of the last read, so a viewer that offered video and sound could not connect to a phone at all; and an app updated with sharing already on never asked for the sound permission (now asked when it is opened from its icon).
    * A **browser on this PC can't reach the emulator** (it hides its local address, the emulator is behind its own NAT); use the Go dialer. Whether captured sound is audible on a real phone is not checked.
  * **Not tested, needs real devices or service mode:** Wake-on-LAN on a sleeping PC; restart, sign out and shut down; the one-click update (first possible from 3.2.0 to the next version); clipboard between two PCs; Win and Alt+F4 keys on a real keyboard; idle end and lock on end in a live session; sound, support code and clipboard files in service mode; a real phone.
  * **Known:** a phone or PC trusted before v3.2.0 without the Files permission must be trusted again to reach an Android phone's files. A device shows a different ID in requests than on its own Home screen: viewers have one key per host, by design.
* **2026-12-21 (later), after v3.1.0: remote shortcuts, security review, feature tour:**
  * **Win+V opened the viewer PC's own clipboard (user report).** Windows acts on Win, Alt+Tab, Alt/Ctrl+Esc before any window. Fix:
    * `host/keyhook_windows.go`: a low-level keyboard hook. While the viewer says its session has the keyboard (`POST /ui/api/keycapture`, sent on stage focus and blur, not in view-only) **and** a window whose title starts with "MyDesk" is in front, it swallows those keys and re-sends them as F24/F23/F22. `viewer.js` maps them back to Meta/Tab/Escape.
    * Works in the Wails window and in the service-mode Edge app window (the helper serves that window's API). In a plain browser, fullscreen now calls `navigator.keyboard.lock()`.
    * Unit-tested only: injected keys are ignored by design, so it **needs a real-keyboard test**.
    * Alt+F4 followed in v3.2.0 (sent as F21).
  * **Security review (Opus, whole repo).**
    * Nothing critical. Fixed: network/UNC paths in remote Files, stuck keys after a session ends, the password hash encrypted at rest (`pass_hash_dpapi`, migrated on start), secrets scoped to the APK step.
    * The rest is listed under ROADMAP "Security follow-ups (2026-12-21)".
  * **Live tour.**
    * PC→PC, browser viewer → `-profile pcb` host:
      * password sign-in after the hash migration;
      * H.264;
      * folder browsing;
      * 3 MB upload and download, byte-identical;
      * Files permission removed mid-session (the button hides);
      * viewer Disconnect;
      * Request access → Reject;
      * lockout after 5 wrong passwords ("Too many failed attempts. Try again in 5 min.");
      * keycapture API (401 without the token).
    * PC→phone with the Go dialer:
      * Accept, full control;
      * MediaProjection Start;
      * frames;
      * clipboard set and read back;
      * chat;
      * remote Home (the launcher came to the front).
    * `TestP2PDialDevice` with `MYDESK_DIAL_FULL=1` repeats these.
  * **Not live-tested** (the test host is this laptop, so they'd hit the user's real screen and clipboard): PC keyboard and mouse, PC clipboard, privacy, restart.
  * The notification's Accept button collapsed before an adb tap reached it. Still untested by hand.
* **2026-12-21, v3.1.0 (second laptop): roadmap tier 1 finished, merged and released:**
  * **Merged into `main`:**
    * #1 H.264 video track on Windows (Media Foundation, GCC bandwidth estimation, JPEG fallback).
    * #2 UX fixes (connected-device banner, service-mode tray icon, End task ends the session, fast "device not found").
    * #3 DXGI Desktop Duplication capture (about 3 ms instead of about 45 ms per 1080p frame).
    * #4 update check from GitHub Releases.
    * #5 remote restart and auto-reconnect.
    * #6 privacy mode.
    * #7 device key encrypted with DPAPI.
    * #8 Android host video: libwebrtc encoder, hardware H.264 or VP8. The video hello waits for the first captured frame.
  * **Release pipeline:** `release.yml` now also builds and publishes the signed APK (repo secrets `ANDROID_KEYSTORE_B64`, `ANDROID_KEYSTORE_PASSWORD`; skipped without them; both set on 2026-12-21, so from v3.1.1 on the APK is built by the workflow. v3.1.0's APK was uploaded by hand), `mydesk-console.exe` and the relay servers. Gradle: one version source, and env-based signing. Lint's task dependency now covers every lint task (the release lint failed before).
  * **Automated tests on merged main:**
    * Go `go test ./...` passes.
    * Web `ui.test.mjs` and `p2p.test.mjs` pass.
    * Android: 106 core tests (`-PskipLive`), `assembleDebug`/`assembleRelease` and `lintDebug` pass.
  * **Live tests on one laptop**, with the test host `-profile pcb`, the browser pane viewer, the emulator and the Go dialer:
    * **PC→PC:** H.264 1920×1080 with DXGI, files (drives listed), chat both ways, the host's Disconnect ("ended the session" on the viewer).
    * **Phone→PC:** password sign-in and Request access, accepted through `/ui/api/pending`.
    * **PC→phone:** new opt-in test `MYDESK_DIAL_ID=<id> go test -tags public -run DialDevice -v .`. Request, then View only on the phone, then 5 frames.
    * **Phone→phone:** the emulator connected to its own ID, with VP8 video.
    * The release APK installs and connects.
    * Not tested live here, because the host is this laptop: remote mouse and keyboard, and privacy mode. Both are unit-tested.
  * **Open issues:**
    * On the **emulator**, the phone viewer falls back to JPEG after 5 s on a PC's H.264 stream: the decoder produces frames, but WebView shows none in time (the software GPU). Needs a check on a real phone. So does the Android host's hardware H.264.
    * A request approved through the control API while the service's private-desktop prompt is still open starts with the picture paused, so that session falls back to JPEG and GDI. Normal use answers the prompt itself.
    * The viewer's status says "H.264" for any video track, VP8 included.
    * **Phones with a self-built debug APK must uninstall it before installing the release APK** (different signing key), so they get a new ID.
  * **GitHub quirk:** merging a PR with `--delete-branch` **closes** the PRs stacked on that branch; GitHub doesn't retarget them. Retarget dependents to `main` first, or delete branches only at the end.
* **2026-12-07, round 7: ROADMAP #2 (service mode switch) and #6 (connect notification), verified on the real PC and phone:**
  * **Service mode switch:** Settings → *Service mode*. `POST /ui/api/service {on}` (`localui.go handleServiceMode`, `servicemode_windows.go`).
    * **On** (desktop app only, not a `-profile`): runs `mydesk.exe -service install -import-from <app config dir>` through UAC (`ShellExecuteExW runas`, owner = app window). Once the service runs, it removes the desktop app's password and trusted devices (so turning off later cannot bring back an old password or a device an admin has since removed), frees port 47823 (the helper retries that port for 10 s, so the service window keeps the origin, address book and keys), waits for a fresh `service-ui.url`, opens the service window, and quits. Errors after the service started are message boxes, never a second host.
    * **Off** (service window): the helper starts `mydesk.exe -service-switch off` as the signed-in user, which runs `-service uninstall` through UAC and then starts the desktop app. One off request per 2 minutes. Errors are message boxes (no console).
    * `-import-from` exists because a standard user who types an admin's credentials runs the install as that admin, whose own folder holds a different ID.
  * **Connect notification:** `notify.go connectNotice`, called from `runSession` via `srv.onConnect`. Fixed title "MyDesk: a device connected"; body has the quoted name (clipped at 40), access, and how it signed in. None for `resume` and `interactive` (someone just accepted). `sessionInfo.Mode` carries the mode over the service pipe. Desktop app: tray balloon (shown as a toast). Service: the helper starts `mydesk.exe -notify "title
text"` as the signed-in user (temporary tray icon, exits when the toast closes or after 30 s; click opens the service window). Tray now handles `NIN_BALLOONUSERCLICK/TIMEOUT/HIDE`.
  * **Service window shows the full app now:** the old `host/ui` control page is deleted. `/ui/?t=<token>` sets a cookie `mydesk_ui_<port>` (HttpOnly, SameSite=Strict) and redirects to `/app/`; the API accepts that cookie only with `Sec-Fetch-Site: same-origin` (a page on another 127.0.0.1 port is same-site, not same-origin). Before this, service mode showed a simple page without trusted devices or settings (round 5 tested those through the API).
  * **Presence fix (Windows host):** the host subscribes to its own presence topic and answers a "0" with "1" (at most once per 5 s). A closing instance's goodbye or a late will no longer leaves the PC shown offline. The Android host still has the old behaviour.
  * **Opus security review:** no critical findings. Fixed: credentials coming back on "off", two hosts after a partial "on", ID change with admin credentials (`-import-from`), off-request flood, UI waiting state, viewer name in the title, republish throttle, random first port, `-profile` guard. Accepted (documented): the desktop app elevates its own exe (UAC is not a boundary against same-user code); the "off" UAC prompt may open in the taskbar (the UI says so).
  * **Real test:** new build installed; phone reconnected as trusted to the service → toast "nubia NX659J is connected (full control). Trusted device: nobody had to accept." Service window: full app, Settings → Turn off service mode → UAC (user) → service removed, desktop app started with the same ID, 3/3 brokers. Desktop app Settings → Turn on service mode → UAC (user) → service running, app quit, service window on port 47823, app password removed. Phone reconnected → toast again.
  * **Tests:** `notify_test.go`, `servicemode_test.go` (import folder, switch guards), `localui_entry_test.go` (cookie entry, Sec-Fetch-Site), `ui.test.mjs` (viewModel, bridge). `clientweb/mdp.test.mjs` needs a running server (fails the same without these changes).
* **2026-12-07, round 6: reboot test passed; hidden cursor after sign-in fixed:**
  * **Ctrl+Alt+Del and UAC from the phone (service mode, passed, no bugs):** with the phone viewer in a live session (driven over CDP plus `adb shell input tap`):
    * The viewer's **Ctrl+Alt+Del** button brought up the Windows security screen (Lock / Switch user / Sign out / Change a password / Task Manager) live on the phone, cursor included. Tapping **Cancel** on the phone closed it.
    * A harmless UAC prompt (`Start-Process cmd.exe /c exit -Verb RunAs`; the PC uses the secure desktop, `PromptOnSecureDesktop=1`) showed live on the phone with the cursor. Tapping **No** on the phone cancelled it ("The operation was canceled by the user"). Yes was not clicked by Claude (rule: never approve OS prompts); the user approved an earlier test prompt at the PC.
    * Test tip: tap targets on the phone only line up in **touch** mode; trackpad taps click at the remote cursor. The mode is `localStorage['mydesk.mode']`; restore the user's choice afterwards.
  * **Reboot test (user-driven, passed):** phone trusted in the SYSTEM prompt, PC restarted, nobody signed in. The phone connected with no approval, showed the sign-in screen, and the user signed in to Windows from the phone; the session stayed up. The "mom switches on the PC" scenario works end to end.
  * **Bug (user report):** after signing in from the phone, the PC cursor was missing from the picture in trackpad mode. It came back only after a tap in touch mode (opening Explorer). **Cause:** moves used `SetCursorPos`, which Windows does not treat as mouse input, so a pointer hidden since the keyboard-only sign-in stayed hidden (`GetCursorInfo` not showing, so `drawCursor` skipped it). Clicks use `SendInput`, which is why a tap revealed it. **Fix:** `mouseMoveTo` now sends an absolute `SendInput` move on the virtual desktop (`MOUSEEVENTF_MOVE|ABSOLUTE|VIRTUALDESK`), with `SetCursorPos` as the fallback if the move did not land. `absMouseCoord` rounds up so every pixel round-trips (`TestAbsMouseCoordRoundTrip`); `TestE2E` (`-tags e2e`) confirms the real cursor lands on the pixel. **Verified by the user on the phone:** after the reinstall, they locked the PC, unlocked it from the phone and stayed in trackpad mode; the cursor showed straight away.
* **2026-12-07, round 5: trusted devices in Windows service mode (PROTOCOL_V2 B3b, service subsection), verified on the real PC:**
  * **Rule:** only the person at the PC (SYSTEM prompt) or an administrator (`mydesk -machine ...`) can grant trust; the control window (runs as the user; any user program can call it) can only remove it (Remove, Remove all, Disconnect). The service is the only writer of the machine config: the helper is read-only and asks the service over the pipe (`untrust`, `untrust_all`, `history_clear`).
  * **Prompt:** a task dialog (radio buttons Don't trust / 1 / 7 / 30 days / Always trust, buttons Allow full control / View only / Reject, countdown, Always confirm) shown on a **private SYSTEM-only desktop** (`MyDeskPrompt-<hex>`, like UAC), only while the input desktop is "Default". Remote input, SAS and capture pause while it shows (the viewer sees "The PC user is answering a MyDesk prompt"). Code: `trustprompt.go`, `trustprompt_windows.go`, `securedesk_windows.go`.
  * **Admin CLI:** `-machine -trusted | -untrust <key or ID> | -untrust-all | -trust on|off | -trust-remember on|off | -trust-remember-days N` (`trustcli.go`). A cross-process `LockFileEx` lock on `config.lock` guards every config write (`configlock_windows.go`); temp files are unique.
  * **Two Opus security reviews:**
    * First review, findings fixed:
      * A remote controller could click the SYSTEM prompt (fixed with the private desktop and the input pause).
      * Lost CLI revokes (fixed with the lock).
      * Password and trust flags in one command (now refused).
      * Remember days imported from the user config (now dropped and validated).
      * Bidi and zero-width characters in names, and non-IP addresses (now stripped).
      * A stale config at device sign-in (now refreshed).
      * Prompt timeouts under 1 s (now skipped).
    * Residual, documented: an attacker who is a local admin, SYSTEM or has UIAccess is out of scope.
  * **Real test (installed with the `service` task):**
    * The phone reached the service with the same ID and fingerprint.
    * The user trusted it for 7 days in the new prompt: `via:interactive`, session `trusted_until` set, the phone got its flag.
    * Viewer closed, PC locked with `LockWorkStation`, phone reconnected: no approval, the phone showed the **lock screen** live, history mode `trusted`.
    * Through the control window API, card trust and trust settings gave "An administrator changes this setting with mydesk.exe -machine". Remove worked through the service, the phone was told live, and its next connect needed approval.
  * **Bug found and fixed:** the service-mode control window showed no ID and 0/0 brokers (looked offline). The helper now derives the ID, and the service mirrors its P2P counts in the pipe `status` message (`TestHelperShowsServiceP2PStatus`). Verified: `id 4382485007`, 3/3 brokers.
  * **Testing helpers:** the service control window URL and token are in `%LOCALAPPDATA%\MyDesk\service-ui.url` (readable by the user). `scratchpad/sapi.sh` calls its API. The service logs in `C:\ProgramData\MyDesk` need admin to read.
  * **Reboot test:** passed in round 6. Service mode is **installed on the user's PC** (`mydesk.exe -service uninstall` as admin removes it).
* **2026-12-06/07, round 4: trusted devices (PROTOCOL_V2 B3b), done and verified on the real PC and phone:**
  * **What it does:** a host (PC or phone) can trust a viewer's device key for 1/7/30/90 days or forever. That device then connects with no Accept and no password (mode `device`). Trust is granted from the Accept dialog, from the session card, or with password + "Remember this device" (a host setting, off by default). It is revoked in Settings → Trusted devices (one device or all); a password change drops trust granted with the password. "Allow trusted devices" off means fully off: the list is kept, but nothing is trusted and grants are refused.
  * **Code:** Go `host/trust.go` (+ auth/incoming/session/resume/localui/config changes); Android `core/Trust.kt` (+ Crypto/Channel/Resume/MyDeskHost/MainActivity); web `clientweb/devicekey.js` (non-extractable WebCrypto key per host ID in IndexedDB) + app/book/host/hostbridge. Service mode has no device auth yet (needs a design: important for the "mom switches on the PC" case when Windows has a password).
  * **Tests:** Go `trust_test.go`; Android `TrustTest`, `TrustProtocolTest` (90 core tests pass); `ui.test.mjs`, `p2p.test.mjs` pass.
  * **Real-user test on the PC, Go test host + browser viewer (all pass):** Accept with "7 days" → device ID shown on both sides; reload (= app closed) → reconnect shows "Connected as a trusted device", no approval; revoke while connected → the viewer is told live and the session stays; trust forever from the session card → the viewer learns it live; revoke all while the viewer was away → the host refuses and the viewer falls back to sign-in with "no longer trusts this device"; password + Remember (7 days) → `via:password`; password change → that trust is dropped live; switch off → the session loses trusted, grants give "Trusted devices are switched off in Settings"; switch on → restored live.
  * **Quirk:** the test host serves `/app/` from `host/webapp/`, a copy that only `scripts/build.ps1` refreshes. After changing `clientweb/`, copy it there (`cp clientweb/*` minus `*.test.mjs`) before testing with `go build`, or the old client runs. Android bundles `clientweb/` directly.
  * **Security review (Opus): no critical or high findings.** All fixed in Go and Android with regression tests (Go `trust_review_test.go`; Android `TrustProtocolTest`, 102 core tests):
    * M2: card trust of a session that rests on the password (password sign-in, a `via:password` device entry, or a resume of either) is stored `via:password`, and is refused once the password changed since sign-in.
    * M3: the host user's Disconnect also removes that device's trust (the confirm says so; the viewer is told `until:-1` before the bye).
    * M4: removing trust, Remove all and switching off revoke the resume tickets of device sign-ins; such a resume also re-checks trust.
    * L1 (Go): `apply` reloads the config first, so a background trust write can't undo `mydesk -set-password`. L2 (Android): lookups compare the full SPKI. L3 (Android): a remember grant racing a password change is refused. L4: the 100k-PBKDF2 device ID is derived only after the rate limits.
    * M1 (web origin shared by all of the account's GitHub Pages sites) and L5 (33-bit device ID can be ground) are documented in PROTOCOL_V2 B3b and ROADMAP "Security follow-ups". `mydesk` is the only Pages site on the account (checked).
  * **Real-device test (2026-12-07, installed 3.0.0 on the PC, new APK on the nubia):**
    * Phone → PC (done by the user, watched in the logs): accept, trust 7 days from the session card, swipe the phone app away, reopen and connect → `trusted device nubia NX659J (1300016715) signed in`, no request. Connected again later the same way. The PC session card shows "Trusted device · Expires in 6 days".
    * PC Disconnect on that trusted session: confirm "This also stops trusting that device…" → trust removed, the phone shows "Ali's PC ended the session (disconnected by the PC user)" and its flag is cleared; the next connect shows the normal sign-in form.
    * PC → phone (viewer = the PC app's `/app/` in the browser pane, phone driven over CDP): the phone's request dialog shows the viewer's device ID and the trust choice; Accept with 7 days → reconnect gives "Connected as a trusted device. Allowed: control, clipboard", phone history mode `trusted`. Android still shows its own screen-capture consent for every new session (OS rule). Phone Disconnect → "Disconnected. That device is no longer trusted."; a stale viewer flag falls back with "no longer trusts this device. Sign in again."
    * **Bug found and fixed:** Android sent the bye before telling the viewer `until:-1`, so the viewer kept a stale flag. It now tells the viewer first (test added); re-verified on the phone.
  * **Test-tooling limits found:** UI Automation can't see or choose the options of an HTML `<select>` in the PC app's WebView2, and `WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS` (with `MYDESK_WEBVIEW_TEST=1`) has no effect, because go-webview2 uses its own Go loader that ignores that env var. So PC dropdowns need the user, or a future test hook. Starting MyDesk right after killing it once showed "The WebView2 process crashed"; killing leftover `msedgewebview2` processes of MyDesk's data dir and starting again fixed it.
  * **Next:** trusted devices in service mode (for the "mom switches on the PC" case when Windows has a password), then the ROADMAP testing backlog.
* **2026-12-05, round 3: auto-reconnect (session resume, PROTOCOL_V2 B3a):**
  * **Design:**
    * `auth_ok` carries a one-time `resume` ticket. The client, keeping it in memory only, retries with backoff of 1/2/4/8 s for up to 90 s against the pinned host key, and also on the browser's `online` event. It shows a `#reconn` banner with Cancel.
    * The host keeps only SHA-256(ticket). A ticket is valid while its session runs, or for 120 s after an abnormal end. It is revoked by bye, by the host user's Disconnect (the whole grant), by a password or interactive change, and by stop.
    * Resumes are limited to 3 per minute per grant. The name and permissions come from the original approval, and the old session's permissions are frozen. There is a store epoch and a monotonic clock. Resume is not offered in service mode.
  * **Code:** `host/resume.go` (+ `resume_test.go`, 20 tests); `android/core/Resume.kt` (+ `ResumeTest.kt`, 19 tests); `clientweb/app.js` (reconnect block), `viewer.js` (`suspend`/`resumed`), `index.html`/`style.css` (`#reconn`). On Android, `HostService` keeps the projection alive only while a resume is pending ("Waiting for <name> to reconnect…"); if anyone else connects first, it asks for consent again.
  * **Security review (Opus):** all findings are fixed in Go and Android, each with a regression test.
    * H1: Disconnect could be dodged by resuming.
    * M1: one ticket could start two sessions.
    * M2: a resume could get more permissions than were last set.
    * M3: Android's kept-alive capture could be reused by another viewer.
    * L2–L7: name taken from the new hello, epoch, wall clock, ordering when a send fails, log flood.
    * Not done: a timeout on Android's bye send.
  * **Verified on PC:**
    * After a forced WebRTC close, the banner appeared and the session resumed in about 2 s; the host logged `resume from …` with the same permissions.
    * After a host restart, the client went home with "needs you to sign in again".
    * Host Disconnect gives no reconnect; client Disconnect gives no reconnect.
    * Go, JS and Android unit tests pass.
  * **Verified on the phone (2026-12-06, nubia, Wi-Fi, viewer = the live GitHub Pages client):**
    * Phone as host: after a forced drop, the session resumed in about 7.6 s. During the gap the phone showed `resuming:1` and the capture stayed on (no second consent prompt). The session is marked `resumed`, and 547 kB of frames arrived after a scroll. Phone-side Disconnect gives no reconnect, and capture stops.
    * Phone as viewer, connected to the PC test host: the session resumed in about 6.5 s, the host logged `resume from nubia NX659J`, and the stream ran at about 47 kB/s. The viewer's Disconnect gives no reconnect.
    * Test notes: turn sharing on with `MyDeskAndroid.call('setHosting','{"on":true}')`. The browser pane auto-cancels `confirm()`, so set `window.confirm=()=>true` for the first-connection fingerprint prompt. Phone restored afterwards (sharing off, `stayon false`).
  * `LiveBrokerTest` fails only because `broker.emqx.io` returns no retained presence (a network problem); it passed earlier the same day.
  * **Fixed (verified at sign-in 20:08): MyDesk now autostarts with Windows** via the logon task. It started at 20:08:25 minimized (`window starting (pid 9880, minimized=true)`), and the task status is Running. The `RunNotification` theory was **disproved**: `ZProbePlain` was still skipped with `StartupTNotiZProbePlain=1`. Why Explorer skips new Run entries on this PC is unknown, and the logon task does not depend on it. The test entries, marker and `profiles\ftest` were removed. History of the investigation:
    * Missed both boots since its Run entry was created on 12-05: 16:25 and 12-06 17:50.
    * In 12 boots, Shell-Core/Operational event 9707 ("Started execution of command") shows only `grass.exe` and `DesktopClock.exe`. Explorer never even tries MyDesk, and there is no skip or error event.
    * The entry looks normal: HKCU Run `MyDesk` = REG_SZ `"C:\Program Files\MyDesk\mydesk.exe" --minimized`. The manifest is `asInvoker`, `MYDESK_CONFIG_DIR` is not set, and there is no MyDesk value in `StartupApproved\Run` or `Run32`.
    * DesktopClock also has no StartupApproved value and does run. The disabled entries (IDMan, Discord, Spotify, all HKLM ones) have odd first bytes and are skipped as expected.
    * 2026-12-06 18:46: the new build was installed (silent, UAC approved, exit 0). Started manually exactly as the Run entry would, it logs `window starting (pid …, minimized=true)` to `%AppData%\MyDesk\mydesk.log`.
    * **Rebooted 18:57:** still not started (no 9707, no `window starting`). Explorer is skipping the entry; the cause is unknown. MyDesk is the first value in the Run key. The markers that make Explorer run startup only once are `HKCU\…\Explorer\SessionInfo\<sid>\RunStuffHasBeenRun` and `StartupHasBeenRun`; clearing them and restarting explorer.exe was expected to replay the Run key without a reboot. **Tested on 2026-12-06: it does not.** Even with `UserInitHasBeenRun` cleared too, the restarted Explorer replays only RunOnce, so a Run-key test needs a real logon (sign out and back in is enough).
    * **Sign-out/in at 19:59:** Explorer ran only Grass and DesktopClock. MyDesk and all three test entries were skipped, even plain `cmd.exe`, so Windows skips every newly added Run entry here.
      * Every entry Explorer still handles has a `StartupTNoti<name>` value under `HKCU\…\CurrentVersion\RunNotification` (1 = known; disabled ones too). New entries never get one.
      * The startup-app toast is off (`Notifications\Settings\Windows.SystemToast.StartupApp` Enabled=0, the Windows default).
      * Undocumented. To confirm, `StartupTNotiZProbePlain=1` was added by hand before the next logon test.
    * **Fix (2026-12-06):** "Start with Windows" is now a per-user Task Scheduler logon task, `MyDesk autostart (<user>)`, which needs no admin rights (`host/autostart_windows.go`).
      * The task XML uses the user's SID, a 10 s delay (so the taskbar exists for the tray icon), no 72 h limit, priority 5, and runs on battery.
      * `mydesk.exe -autostart on|off` sets it and exits. The installer runs it as the original user (task "autostart") and the uninstaller runs `off`.
      * On GUI start, the app moves its own legacy Run entry to the task (only if the entry's command is this exe).
      * Tests: `TestAutostartTaskXML`, `TestAutostartTask`, `TestMigrateAutostart` (real schtasks, scratch names).
      * Installed at ~20:10: the task was created for the user and the old Run value removed.
    * Test Run entries added 19:47 (remove after the test): `ZProbeQuoted` = `"C:\Windows\System32\cmd.exe" /c exit`, `ZProbePlain` = the same unquoted, and `ZProbeMyDeskCopy` = MyDesk's exact command under another value name. After a logon, event 9707 shows which ones Explorer runs. If the copy runs but `MyDesk` doesn't, the cause is the value name or its position (MyDesk is the first value).
    * **Found and fixed along the way: the "intermittent silent exit".** Wails calls go-webview2 `Chromium.Focus()` on every WM_SETFOCUS. While the window is hidden, `MoveFocus` fails ("not in the correct state"), and go-webview2's `errorCallback` calls `os.Exit(1)`. Reproduced by sending WM_SETFOCUS to a hidden `--profile` instance. Fixed in b5d1a97 with a patched copy at `host/third_party/go-webview2` (`replace` in go.mod; see `MYDESK_PATCH.md`). The installed copy still has the bug until the next install.
    * **Next:** if the log has no new `window starting` line, Explorer is skipping the entry. Then try: Autoruns/`AutorunsDisabled`, a test user profile, or switching autostart (installer + `autostart_windows.go`) to a Startup-folder shortcut or a logon scheduled task.
* **2026-12-05, round 2 (after commit a5783b9):**
  * **Passed:**
    * Upload through the browser client (1.5 MB, SHA match).
    * Clipboard both ways, unicode included.
    * Quality presets.
    * The GitHub Pages client.
    * The phone on mobile data (LTE) connecting directly P2P.
    * A silent install after the user approved UAC: `C:\Program Files\MyDesk\mydesk.exe`, Run key `"…\mydesk.exe" --minimized`, firewall rule "MyDesk", clean setup log.
  * **Found:** switching networks mid-session drops it ("Connection to PC-A was lost"). Next improvement: auto-reconnect or ICE restart.
  * **Phone control is blocked by the phone's own firmware.** The nubia NX659J Settings app crashes as it builds the Accessibility list (`IndexOutOfBoundsException` in `AccessibilitySettings.updateServicePreferences`), so neither the user nor `am start -a android.settings.ACCESSIBILITY_SETTINGS` can reach MyDesk's toggle. `ACCESSIBILITY_DETAILS_SETTINGS` needs the system-only permission `OPEN_ACCESSIBILITY_DETAILS_SETTINGS`, so the app can't deep-link past the list either. Possible workaround, only with the user's OK: `adb shell settings put secure enabled_accessibility_services com.mydesk.app/.MyDeskAccessibilityService` plus `accessibility_enabled 1`.
  * **Phone Accessibility enabled over adb** (with the user's OK). The setting survives `adb install -r`.
    * The nubia crash is in nubia's own code and not caused by MyDesk. `updateServicePreferences` loops over `getInstalledAccessibilityList()`, which holds services plus accessibility-shortcut activities, but calls `get(i)` on `getInstalledAccessibilityServiceList()`, which holds services only. So it crashes whenever any shortcut activity is installed.
    * Settings search ("MyDesk", then Accessibility) goes through the same page and also crashes.
    * Normal phones are unaffected. Idea: after returning from Settings with the service still off, show help text.
  * **PC→phone control:** tap and swipe from the web viewer work.
  * **Fixed: typing on a physical keyboard did nothing on Android.**
    * Cause: the viewer sends `kd`/`ku` and Android's `Session` ignored them.
    * New `core/KeyState.kt`: printable keys become text; Shift upper-cases letters; Ctrl/Alt/Meta shortcuts are ignored, but AltGr (Ctrl+Alt) still types; named keys go to `pressKey`.
    * `viewer.js` also sends `ch` (the typed character) when it differs from `k`, for Caps Lock. The Go host ignores `ch`.
    * Covered by `KeyStateTest` (6 tests).
  * **Fixed: sharing stayed off after an app update** (the service only restarted on boot). `BootReceiver` now also handles `MY_PACKAGE_REPLACED`, and `MainActivity.onResume` restarts the service when sharing is on but it isn't running. Verified: after `install -r`, the foreground service and notification come back without opening the app.
  * **Fixed: the screen stayed frozen after "Start now".**
    * In connect mode the system capture prompt was launched twice, 14 ms apart. The user's answer went to the orphaned copy, so no projection started: the input worked but the viewer kept its first frame.
    * Fix: `MainActivity.requestCapture` holds an `askingCapture` guard (reset in the result callback) and skips the prompt when it is already capturing.
    * Verified: the log shows one `MediaProjectionPermissionActivity` start.
  * **Fixed:** the first-connection confirm now says "MyDesk on the other device" instead of "the MyDesk window on the PC". Needs `publish-webapp.ps1` to reach GitHub Pages.
  * **PC→phone control fully verified** after the fixes: tap, swipe, live stream, typing on a physical keyboard (`kd`), on-screen keyboard text, Backspace, Escape→Back. Capture stops on disconnect.
    * Test note: the browser pane's `type` action uses insertText and fires no key events, so use its `key` action to test `kd`.
  * **Installed app verified:** `C:\Program Files\MyDesk\mydesk.exe --minimized` starts in the tray; a second launch only shows the existing window; same ID 4382485007; online 3/3 brokers.
  * `build.ps1` re-run (Go tests pass); the installer now includes the web fixes.
  * Phone restored to `svc power stayon false`. MyDesk Accessibility is left ON (the user wants it).
  * **Uninstall verified** (silent, after the user approved UAC): the Program Files folder, Run key, installer firewall rule, process, service and Start menu entry are all removed; `%AppData%\MyDesk` (config and ID) is kept.
    * Two leftover "Query User" inbound rules belong to the dev build `D:\rea\mydesk\dist\mydesk.exe`. Windows created them when the user clicked Allow on the firewall prompt; they're not the installer's.
  * **Reinstall verified:** the new installer with `/TASKS="autostart,firewall"` puts back the Run key and firewall rule; same ID; online 3/3.
  * **Intermittent, not reproduced:** right after the uninstall's `taskkill /F`, the first launches of the reinstalled app exited silently. Five later attempts (force-kill, relaunch, second launch) all worked. It matches the earlier one-off PC-A WebView2 failure.
    * Fix for diagnosis: `main.go` now sends the standard `log` output (Wails and WebView2 errors) to `mydesk.log` in GUI and background mode, and logs "window starting (pid …)" and "window closed, exiting".
    * The installed copy predates this logging (rebuilding it needs UAC); `dist`/installer have it.
    * If it happens again, read `mydesk.log`.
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
