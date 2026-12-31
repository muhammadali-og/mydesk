# MyDesk — your own AnyDesk, no server needed

Install MyDesk on two devices and connect by **ID** over the internet, **free**: no server to rent or run, and no accounts.

**Download:** [latest release](https://github.com/muhammadali-og/mydesk/releases/latest)
* **Windows:** `MyDesk-Setup-x.y.z.exe` (installer), or `mydesk.exe` (portable, no install).
* **Android:** `MyDesk-x.y.z.apk` (sideload; see [2b](#2b-install-on-android-sideload-no-play-store)). To let others *control* the phone, not only see it: [`MyDesk-x.y.z-phone-control.apk`](#control-this-phone).
* **Any browser:** the web app at **https://muhammadali-og.github.io/mydesk/**. Nothing to install.
* **Advanced:** `mydesk-console.exe` (headless host), `mydesk-server*` (the optional self-hosted relay for Windows and Linux).

```
  PC / phone A                  free public infrastructure                  PC B (mydesk.exe)
  ┌──────────────┐  1. "who is 4 705 903 595?"  ┌──────────────────┐        ┌──────────────┐
  │ MyDesk app   │ ───────────────────────────▶ │ public MQTT      │ ◀───── │ listens on   │
  │              │ ◀─────────────────────────── │ brokers (3, free)│        │ its ID topic │
  │              │  2. encrypted handshake       └──────────────────┘        │              │
  │              │  3. direct WebRTC connection (NAT traversal via free STUN) │              │
  │              │ ◀════════════════ screen, input, files, chat ═════════════▶ │              │
  └──────────────┘          end-to-end encrypted, peer to peer               └──────────────┘
```
* **Finding each other:** free public MQTT brokers (emqx, HiveMQ, Mosquitto). They pass only the first few messages, and those are encrypted or public keys.
* **Connection:** **directly between the two devices** with WebRTC. Free STUN servers (Google, Cloudflare) help get through home routers, and MyDesk asks your router for a port of its own where the router offers that (UPnP or NAT-PMP; the port is given back when MyDesk ends).
* **ID:** each device computes its own 10-digit ID from its own key. Nobody hands out IDs, and nobody else can answer for your ID.
* **Honest limit:** if **both** sides are on very strict networks (some mobile carriers, corporate Wi-Fi), a direct connection is impossible. You'll see a clear message. Settings has an optional TURN relay field for those cases. Most home internet and phones work.

| AnyDesk feature | MyDesk |
|---|---|
| ID to connect over the internet | ✅ 10-digit ID derived from the device key, no server |
| Direct connection, NAT traversal | ✅ WebRTC + public STUN |
| End-to-end encryption, verify the remote | ✅ ECDH + AES-256-GCM, fingerprint shown and pinned |
| Accept window (accept / view only / reject) | ✅ |
| Unattended password | ✅ password never sent (proof only), lockout |
| Screen, mouse, keyboard, multi-monitor | ✅ touch and trackpad modes on phones |
| File manager, chat, recording | ✅ drag files onto the picture to upload them |
| Copy and paste between the devices | ✅ Ctrl+C / Ctrl+V: text, pictures, files and whole folders, both ways between PCs, with progress, speed and time left; text with phones |
| Hear the remote PC | ✅ Windows and Android 10+ hosts |
| One-time support code | ✅ helps someone once, without their password |
| Two-step codes for the password | ✅ any authenticator app, with backup codes |
| Draw on the remote screen | ✅ show someone where to click |
| Wake a sleeping PC | ✅ Wake-on-LAN through another of your devices on its network |
| Lock, sign out, shut down, system info | ✅ (sign out, shut down and restart need administrator mode) |
| End idle sessions, lock when a session ends | ✅ Settings |
| Switch sides, several viewers at once | ✅ |
| Address book: who is online, groups, export and import | ✅ (presence via the brokers) |
| PC user controls permissions and disconnects | ✅ |
| Light and dark | ✅ like the device, or always day or night (*Settings → Look*) |
| UAC / lock / login screen | ✅ with administrator mode (see below) |
| Administrator access only when somebody allows it | ✅ asked for during the session, answered at the PC |
| Smooth video | ✅ up to 60 pictures a second. Windows: encoded by the graphics chip, the speed follows the connection. Android: hardware H.264 or VP8. Falls back to JPEG pictures |
| The PC always shows who is connected | ✅ a bar on top of everything, with Disconnect. Closing MyDesk ends the session |
| Privacy mode (black screen, block local input) | ✅ Windows 10 2004+ |
| Remote restart, then auto-reconnect | ✅ in administrator mode |
| Trusted devices (connect with no one present) | ✅ change the time or remove them any time |
| Device key protected at rest | ✅ Windows DPAPI |
| Updates | ✅ Windows and Android: a daily check of GitHub Releases, installed from inside the app |
| Control an **Android phone** | ✅ Android app (sideload the APK) |

How AnyDesk was reverse-engineered: [docs/ANYDESK_RE.md](docs/ANYDESK_RE.md). Protocols: [docs/PROTOCOL_P2P.md](docs/PROTOCOL_P2P.md), [docs/PROTOCOL_V2.md](docs/PROTOCOL_V2.md).

---

## 1. Build (once)
* **Windows app + installer:** needs Go 1.24+ and Inno Setup 6.
  ```powershell
  .\scripts\build.ps1
  ```
  Produces `installer\Output\MyDesk-Setup-<version>.exe` and `dist\mydesk.exe`. The version for every platform is `AppVersion` in `installer\mydesk.iss`.
* **Android app:** needs the Android SDK (path in `android\local.properties`, `sdk.dir=...`) and a JDK 17.
  ```powershell
  $env:JAVA_HOME='C:\Program Files\Microsoft\jdk-17.0.21.103-hotspot'; android\gradlew.bat -p android :app:assembleDebug
  ```
  Produces `android\app\build\outputs\apk\standard\debug\app-standard-debug.apk` (and `control`). If your user folder name has a space and the JDK fails with "Unable to establish loopback connection", also set `$env:JAVA_TOOL_OPTIONS='-Djdk.net.unixdomain.tmpdir=C:\Android\tmp'`.
  A signed release APK: set `MYDESK_KEYSTORE` (path to the release key) and `MYDESK_KEYSTORE_PASSWORD`, then run `:app:assembleRelease`.

## 2. Install on Windows
Run **`MyDesk-Setup-<version>.exe`** from the [releases](https://github.com/muhammadali-og/mydesk/releases/latest) and click **Install**. There is nothing to choose, and Windows doesn't ask for an administrator:
* MyDesk is installed for you, gets a desktop shortcut and starts with Windows. All of that can be changed in its Settings.
* To reach the PC at the lock screen or after a restart too, choose **Administrator** in Settings (see [below](#administrator-mode-uac--lock--login-screen)). Only then Windows asks.
* An older MyDesk that an administrator installed (4.0.0 and before) is updated where it is, so there Windows still asks.
* Windows' firewall may ask once about MyDesk. Either answer works: devices connect without a rule too, a rule only makes a direct connection easier in some networks.

The **MyDesk app** then:
* shows your **ID** (for example `1 968 122 273`), "Online" and your fingerprint;
* has a box to connect to another device, and a list of your devices showing who is online;
* can create a **support code** (one connection, no password);
* has tabs for **Sessions** (who is connected, permissions, disconnect, chat) and **Settings** (unattended password, two-step codes, idle timeout, sound, device name, network).

While someone is connected, a **bar at the top of the screen** says who it is and has a **Disconnect** button.

Closing the window keeps MyDesk running in the **tray** (right-click: Open, Copy my ID, Start with Windows, Exit).

**Exit** in the tray menu or under Settings **switches MyDesk off completely**: every session ends and nobody can connect any more, not even trusted devices, until you open MyDesk again. In administrator mode the PC then also stays unreachable after a restart, until somebody signs in with *Start with Windows* on, or opens MyDesk. **End task** (on the taskbar or in the Task Manager) does the same. Closing the window does not, and after a crash MyDesk comes back by itself. *Start with Windows* starts MyDesk again at the next sign-in. It is in Windows' own list too (Settings > Apps > Startup, or the Task Manager), and switching it off there works just as well.

Incoming requests pop up with **Allow full control / Allow viewing only / Reject**. **Copy link** next to your ID copies a link that opens MyDesk in the other person's browser with your ID filled in. They still need your yes or your password.

Without the installer: `dist\mydesk.exe` (GUI) or `dist\mydesk-console.exe -headless` (console).

## 2b. Install on Android (sideload, no Play Store)
1. Download `MyDesk-<version>.apk` from the [releases](https://github.com/muhammadali-og/mydesk/releases/latest) on the phone and open it, or with USB debugging on run `adb install -r MyDesk-<version>.apk`. Allow *Install unknown apps* for your browser or file manager if asked.
   * **Coming from a self-built `app-debug.apk`?** Release APKs are signed with the project's release key, so Android refuses to install one over a debug build ("App not installed" / "package conflicts"). Uninstall the old app first. The phone then gets a **new ID**, and PCs must trust it again. Later releases update in place.
2. Open **MyDesk** → **Allow** notifications. The app shows the phone's own 10-digit ID.
3. **To control other devices:** type their ID on Home → **Connect**. This is the same viewer as the web app.
4. **To let your PC control this phone** (needs the [phone-control APK](#control-this-phone); with the normal one your PC sees the screen):
   1. Turn on **Share this phone**, then tap **Start now** on Android's screen-recording prompt (one consent; sharing stays on until you press **Stop sharing** or reboot).
   2. In the **Remote control** row tap **Enable** → *Installed apps* → **MyDesk** → On → **Allow**. Without this, the phone is view-only.
   3. Optional: in the **Battery** row, tap **Allow** so Android doesn't kill MyDesk in the background.
5. Incoming requests show a notification with **Accept / View only / Reject**. Accept requires unlocking the phone. Set an unattended password in Settings to connect without anyone at the phone.

6. **Files:** Settings → *Shared folders* → **Share a folder**. Connected devices reach only the folders you pick; until you add one, file transfer is off.
7. **Sound** (Android 10+): Android asks for the *microphone* permission, because it covers playback capture too. MyDesk sends only what the phone plays, never the microphone. Apps may refuse to be captured. With the phone's media volume at 0, nothing is sent.
8. **Updates:** MyDesk looks once a day and shows *Update available* on Home; tap **Update now**. The first time, Android asks you to allow MyDesk to install apps. Version 3.5.0 and older can't do this: install 3.6.0 by hand once.
9. **Ending a session:** **Disconnect**, **Stop** in the notification, or swiping MyDesk away from the recent apps. With *Unattended access* on, swiping it away doesn't end the session.

If Android says *App scan recommended* or *unknown app*, choose **Scan app**. That is normal for an app that isn't in the Play Store.

### Control this phone
There are two APKs of the same app:

| | `MyDesk-x.y.z.apk` | `MyDesk-x.y.z-phone-control.apk` |
|---|---|---|
| Control PCs and other devices from this phone | yes | yes |
| Show this phone's screen to others | yes | yes |
| Others can tap and type on this phone | no | yes |

**"App blocked to protect your device":** in many countries Google Play Protect refuses every *downloaded* app that contains an accessibility service, whoever made it. Android has no other way to let an app tap and type for you, so only the phone-control APK contains one. If you see this message, install `MyDesk-x.y.z.apk` instead.

To install the phone-control APK where it is blocked, use a PC and a USB cable: turn on *USB debugging* on the phone (Settings → About phone → tap *Build number* 7 times → Developer options), then run `adb install -r MyDesk-x.y.z-phone-control.apk`. Google's block is meant for apps opened from browsers, chat apps and file managers, so this way usually works. Either APK installs over the other and keeps the ID and settings.

Android 13 and newer may also grey out the *Remote control* switch: open Settings → Apps → MyDesk → ⋮ → **Allow restricted settings** first.

A phone that is being watched keeps its screen on until the session ends.

Android limits: after a reboot you must tap **Tap to resume sharing** (Android requires a new screen-capture consent). iPhones can't be controlled; Apple doesn't allow it.

## 3. Connect
* **From another PC with MyDesk:** type the other device's ID under *Connect to a device* in the MyDesk window and click **Connect**. The web app is built into `mydesk.exe`, so no website is needed.
* **From a phone (or any computer without MyDesk):** open **https://muhammadali-og.github.io/mydesk/** and tap **Add to Home screen**.
  * It's the web app from `clientweb/`, published for free with GitHub Pages by `.github/workflows/pages.yml` on every push. It's only static files and runs no server.
  * HTTPS is required because browsers only allow the encryption on secure pages.
  * Forked this repo? Enable *Settings → Pages → Source: GitHub Actions*, or use `.\scripts\publish-webapp.ps1` to publish to a separate repo.
* Then:
  1. Type the ID and tap **Connect**.
  2. The first time, check that the **fingerprint** matches the one in the PC's MyDesk window.
  3. Enter the password, or tap **Ask them to accept**.

| Gesture | Action |
|---|---|
| Tap / double-tap | Left click / double click |
| Long-press or two-finger tap | Right click |
| Hold, then drag | Drag |
| Two-finger drag | Scroll |
| One-finger drag when zoomed in, in *Touch* | Move the picture |
| Pinch | Zoom |
| Three-finger tap | Show or hide the keyboard |
| *Right-click* in the toolbar | Your next tap is a right-click, once |
| *Input* in the toolbar | *Trackpad* (the default when a phone controls a PC: slide anywhere, also below the picture, to move the pointer) or *Touch* (tap where you want to click; the default otherwise) |
| *Rotation* in the toolbar | Turn the picture to landscape or portrait, whatever the phone's own setting is |

Every button in the toolbar shows its current state, for example *Input: Trackpad*, *Quality: Balanced* or *Sound: On, silent* ("silent": the PC isn't playing anything right now).

**Each device keeps its own settings:** quality, fill screen, match my window, monitor and sound are remembered for every device you connect to.

**On a PC:**
* ***Fullscreen*** fills the whole monitor: no window frame, no taskbar. Leave it with the round MyDesk button → *Fullscreen*, or with **Ctrl+Alt+Shift+F11**. Esc goes to the remote PC. Ending the session leaves it too.
* **Shortcuts** with **Ctrl+Alt+Shift** and: the arrow keys (another monitor), **S** (sound), **P** (save a picture of that screen), **I** (view only), **F11** (full screen). The *Keys* panel lists them.
* ***Fill screen*** removes the black borders when the two screens have different shapes (the picture is stretched a little). It shows only when there are borders, and MyDesk remembers it.
* **Quality:** *Balanced* suits most connections. *Sharp* is finest while things move, *Smooth* and *Data saver* use less data. With all four, the picture turns fully sharp a moment after it stops moving.
* ***Match my window*** changes the resolution of the other screen to the shape of your window, so the borders go without stretching the picture. It changes back when you switch it off or leave. Only resolutions that screen offers can be chosen; if none suits better, it stays as it is and MyDesk says so. Not offered on phones: no PC screen has their shape. Use *Fill screen* there.
* **Extra-sharp text** (under *Quality*, on by default): when the screen rests, small and coloured text is sent once more without any loss.

**Is it the internet or the PC?** Open *Connection* in the toolbar. It says in one sentence what is slow right now (the internet, the other PC or your own device), shows the delay, the speed and the pictures per second, and lists the problems of this session with their time. *Show on the picture* keeps a small line with the numbers; drag it to where it suits you.

***Balanced, lowered for now*:** your own device is too busy to show every picture, so MyDesk sends fewer for a while. It goes back to full quality by itself; *Quality* → **Full quality now** does it at once.

## Administrator access
Windows' own prompts ("Do you want to allow this app to make changes?") and programs run as administrator are a permission of their own, like files or the clipboard.

* **Let in with *Allow* or a support code:** without it. The mouse and keyboard work everywhere else. At such a window nothing happens, and the viewer reads why, with a button **Ask to allow**.
* **The person at the PC answers** in a MyDesk prompt that the viewer can't click. The access ends with the session. It can also be ticked right away in the prompt for the incoming connection, and taken away again in the *Sessions* tab.
* **With the password, and for trusted devices:** with it, because nobody may be there to answer. Switch that off under Settings, or elevated with `mydesk.exe -machine -unattended-admin off`.
* **Needs administrator mode** on that PC. Without it, the same button offers to switch it on: the person there agrees, Windows asks them once, and the session comes back by itself. The PC then stays in service mode until you switch it off, and its password and trusted devices have to be set again.

It is as strong as Windows' prompts on that PC: where they are switched off, it protects nothing.

## Administrator mode (UAC / lock / login screen)
A normal program can't see or control the **lock screen, the sign-in screen or UAC prompts**: Windows puts them on a separate *secure desktop*. Installed as a service, MyDesk works like an installed AnyDesk, and the PC is reachable from boot, before anyone signs in.

**Easiest way:** Settings → *Administrator and exit* → **Administrator** (Windows asks for approval once; the PC keeps its ID). **Normal** in the same place goes back. The desktop app's password and trusted devices are not carried over and are removed when you turn it on: set a password again under Settings, and approve your devices once more.

**When someone connects** without anyone clicking Accept (a trusted device or the password), Windows shows a notification ("MyDesk: a device connected"). Click it to open MyDesk and see or end the session.

By hand:

From an **elevated** PowerShell (*Run as administrator*):
```powershell
.\dist\mydesk.exe -service install
```
This:
* copies the program to `C:\Program Files\MyDesk\mydesk.exe` (a SYSTEM service must never run from a folder users can write to);
* imports your device key and name (**not the password**) from `%AppData%\MyDesk` into `C:\ProgramData\MyDesk`, which only SYSTEM and Administrators can read, so the PC keeps its ID;
* adds a Windows Firewall rule for that program;
* registers and starts the `MyDesk` service (automatic start, restarts on failure);
* allows services to send **Ctrl+Alt+Del** (policy `SoftwareSASGeneration`; the old value is restored on uninstall).

Afterwards:

| | |
|---|---|
| Open the control window | `mydesk.exe -ui` (or just `mydesk.exe`: it notices the service and opens its window) |
| Set the unattended password | Settings in the window (Windows asks for administrator approval), or elevated: `mydesk.exe -machine -set-password` |
| Change the name | Settings in the window (no administrator needed), or elevated: `mydesk.exe -machine -name "Home PC"` (`-server …`, `-server-key …`) |
| Trusted devices | Trust a device in the MyDesk prompt on the PC when you allow it (pick 1, 7 or 30 days, or Always). Elevated: `mydesk.exe -machine -trusted` lists them, `-untrust <device ID or key>`, `-untrust-all`, `-trust on\|off`, `-trust-remember on\|off` (`-trust-remember-days 7\|30\|90\|0`) |
| Switch off until you open MyDesk again | **Exit** in the tray menu or Settings (no administrator needed) |
| Remove | elevated: `mydesk.exe -service uninstall` (settings stay in `C:\ProgramData\MyDesk`; delete that folder to forget the ID) |
| Logs | `C:\ProgramData\MyDesk\service.log`, `helper.log` |

How it works: the service (SYSTEM, session 0) holds the device key and does the encrypted handshake and password check. A helper runs in the signed-in user's session and follows whichever desktop has the input (the normal desktop, the lock/sign-in screen, or a UAC prompt), so the screen and input keep working. The two talk over a SYSTEM-only named pipe. Details: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md), "Service mode".

Notes:
* The password and the other settings are machine-wide, so Windows asks for administrator approval each time you change one in the window. *Check for updates* is the exception.
* **The window, the tray icon and the bar belong to a program you can see and end** (`mydesk.exe` in the Task Manager). When it ends, all sessions end. The PC stays reachable: the next connection starts it again. At the sign-in screen, where no program of yours runs, sessions work without it.
* Incoming requests are **allowed only in the MyDesk prompt box**. It belongs to SYSTEM, so other programs on the PC can't click it. The control window can reject requests, chat, disconnect and reduce a session's permissions, but not grant them.
* **Trusted devices** reconnect with no prompt and no password, even at the sign-in screen. Only the MyDesk prompt on the PC or an administrator can grant trust. The control window can remove trusted devices or give them less time (and Disconnect removes that device's trust), but can't add any.
* Remote **file access runs as the signed-in Windows user**, never as SYSTEM, so it's unavailable while nobody is signed in.
* The viewer's **Ctrl+Alt+Del** button (or pressing Ctrl+Alt+Del in the viewer) sends the real secure attention sequence.
* If you used the user-mode autostart, remove it: `.\scripts\uninstall-autostart.ps1`. A user-mode copy started while the service runs just opens the service's window.

**Manual check after installing** (needs a second device as the viewer):
1. Connect by ID, then press **Win+L** on the PC (or *Lock PC* in the viewer). The viewer keeps showing the lock screen. Click or press a key, type the Windows password and press Enter: the desktop comes back.
2. Tap **Ctrl+Alt+Del** in the viewer. The Windows security screen appears, and *Cancel* closes it.
3. In the session, start an elevated program (for example right-click *Terminal* → *Run as administrator*). The UAC prompt shows in the viewer; click **Yes** remotely (with [administrator access](#administrator-access)).
4. Reboot the PC. Without signing in locally, it shows as online in the address book; connect and sign in from the viewer.
5. Sign out and sign in as another user. The session drops, the PC is back within a few seconds, and you see the new user's session.

If something fails, check `C:\ProgramData\MyDesk\service.log` and `helper.log`.

## Settings (web app ⚙)
Under *Settings → Connecting to others → Network servers*:
* **Brokers:** the free MQTT brokers used to find devices. The defaults work; add your own if you like.
* **STUN:** NAT-traversal helpers (Google, Cloudflare by default).
* **TURN (optional):** a relay for networks where direct connection is impossible. Free tiers exist, for example metered.ca's Open Relay; paste its `urls`, `username` and `credential`.

## Clipboard, files and wake-up
* **Copy and paste:** copy on one side (Ctrl+C, or right-click → Copy) and paste on the other with Ctrl+V. Text, pictures, files and folders work both ways between two PCs in the MyDesk app.
  * From the remote PC, up to 100 MB come over by themselves. For more, press **Copy to this PC** on the card that appears. To the remote PC, Ctrl+V sends any size (up to 4 GB a file).
  * **A card shows each copy:** the file, how many of how many, the size, the speed, the time left, and Cancel. If something can't be copied, it says why.
  * After a lost connection the copy starts again at its first file (not when that PC is in administrator mode: there you connect and copy again).
  * Up to 2000 files at once; empty folders are left out. A browser can't put files on your clipboard, so there they are offered as downloads.
  * A password that a password manager marks as hidden is never sent.
  * Connecting changes neither clipboard. Switch sharing off under *Clipboard* in the toolbar.
* **Drop files** on the picture to upload them: into the folder open under *Files*, or else into *Downloads* on the other device.
* **Wake-on-LAN:** connect to the PC once while it is on, so your address book learns its network address. When it is asleep, press **Wake** next to it. The signal must come from its own network: this device if it is there, or another trusted MyDesk device that is online there (an Android phone left at home works). The PC's BIOS and network card must allow Wake-on-LAN.

## Security
* **End-to-end encryption:**
  * Fresh ECDH P-256 keys every session, a handshake signed by the host's device key, and AES-256-GCM with strict counters.
  * Brokers and STUN servers never see screen content, keystrokes, files or passwords.
  * WebRTC adds its own DTLS encryption underneath.
* **Nobody can claim your ID:**
  * The ID is derived from the device's public key with a deliberately slow function (PBKDF2, 100k rounds), and the client recomputes it.
  * Faking an ID would need a key that hashes to it, which costs enormous computation.
  * You also confirm the fingerprint once, after which the key is pinned. A changed key raises a red warning.
  * If two devices answer for one ID, the connection is aborted.
* **Password:**
  * It never leaves your device. The client sends an `HMAC(PBKDF2(password), handshake)` proof bound to that session.
  * Lockout: 5 failures, then 5 min, doubling. Each failure costs 1 s, and the minimum length is 10. Common and easily guessed passwords are refused.
  * Add **two-step codes** (Settings) so a leaked password alone lets nobody in.
* **Permissions are enforced on the PC.** The fallback accept dialog defaults to *Reject*.
* **What public services learn:**
  * Brokers see that an ID is online and that someone knocked.
  * STUN servers see IP addresses.
  * The two peers see each other's IP addresses, which is inherent to direct connections, AnyDesk included.

## Optional: your own relay server (advanced)
The `server/` folder holds a self-hosted ID and relay server from an earlier design. You don't need it. It's only useful if you want a guaranteed relay for networks where P2P fails. See [server/README.md](server/README.md).

## Releasing
1. Bump `AppVersion` in `installer/mydesk.iss` and commit (the app's version comes from it).
2. Tag and push: `git tag vX.Y.Z && git push origin vX.Y.Z`.
3. The *Release* workflow (`.github/workflows/release.yml`) builds and publishes the release with generated notes:
   * the installer, `mydesk.exe` and `mydesk-console.exe`;
   * the relay server for Windows and Linux (amd64, arm64);
   * the signed Android APK.
   Running Windows apps check for releases once a day and show "Update available" (switch off under Settings).

The APK is signed with the project's release key, kept **outside the repo**. The workflow reads it from the repo secrets `ANDROID_KEYSTORE_B64` (the `.jks` file, base64) and `ANDROID_KEYSTORE_PASSWORD`, and skips the APK if they're missing. **Back the key up:** an APK signed with any other key can't update the installed app.

## Tests
```powershell
cd host
go test ./...                                   # unit + crypto + Go/JS interop
go test -tags public -run "Public|P2P" -v .     # real P2P over the free brokers + STUN
go test -tags e2e -run E2E -v .                 # LAN mode on the real desktop
$env:MYDESK_DIAL_ID='1234567890'; go test -tags public -run DialDevice -v .   # this PC -> another device (accept it there)
cd ..\clientweb; node p2p.test.mjs; node ui.test.mjs; node presence.test.mjs                         # web app
cd ..\android; .\gradlew.bat :core:test -PskipLive :app:lintDebug           # Android core + lint
```

## Layout
```
host/        mydesk.exe: capture, input, MDP crypto, P2P (mqtt.go, p2p.go, WebRTC), sessions, files, chat,
             control window (ui/), built-in web app (webapp/, copied from clientweb/)
clientweb/   the web app (PWA): mqtt.js, p2p.js, presence, viewer, files, chat, recording
docs/        AnyDesk reverse-engineering notes, architecture, protocols
scripts/     build, autostart, publish-webapp (GitHub Pages)
server/      optional self-hosted relay (not needed)
```
