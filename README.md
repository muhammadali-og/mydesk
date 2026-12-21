# MyDesk — your own AnyDesk, no server needed

Install MyDesk on two devices and connect by **ID** over the internet, **free**: no server to rent or run, and no accounts.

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
* **Connection:** **directly between the two devices** with WebRTC. Free STUN servers (Google, Cloudflare) help get through home routers.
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
| File manager, chat, clipboard, recording | ✅ |
| Address book with online dots | ✅ (presence via the brokers) |
| PC user controls permissions and disconnects | ✅ |
| UAC / lock / login screen | ✅ with service mode (see "Service mode" below) |
| Control an **Android phone** | 🔜 needs an Android app (Android Studio) |

How AnyDesk was reverse-engineered: [docs/ANYDESK_RE.md](docs/ANYDESK_RE.md). Protocols: [docs/PROTOCOL_P2P.md](docs/PROTOCOL_P2P.md), [docs/PROTOCOL_V2.md](docs/PROTOCOL_V2.md).

---

## 1. Build (once)
* **Windows app + installer:** needs Go 1.24+ and Inno Setup 6.
  ```powershell
  .\scripts\build.ps1
  ```
  Produces `installer\Output\MyDesk-Setup-3.0.0.exe` and `dist\mydesk.exe`.
* **Android app:** needs the Android SDK (`C:\Android\SDK`) and Android Studio's JDK.
  ```powershell
  $env:JAVA_HOME='C:\Program Files\Android\Android Studio1\jbr'; $env:JAVA_TOOL_OPTIONS='-Djdk.net.unixdomain.tmpdir=C:\Android\tmp'; android\gradlew.bat -p android :app:assembleDebug
  ```
  Produces `android\app\build\outputs\apk\debug\app-debug.apk`. The `JAVA_TOOL_OPTIONS` line works around a JDK pipe bug when your user folder name has a space.

## 2. Install on Windows
Run **`MyDesk-Setup-3.0.0.exe`**. Options:
* Start with Windows (on by default).
* Firewall rule for direct connections (on by default).
* *Install as Windows service* (off by default): lets you see and control the lock screen and UAC prompts.

The **MyDesk app** then:
* shows your **ID** (for example `1 968 122 273`), "Online · 3/3 brokers" and your fingerprint;
* has a box to connect to another device;
* has tabs for **Sessions** (who is connected, permissions, disconnect, chat) and **Settings** (unattended password, device name, network).

Closing the window keeps MyDesk running in the **tray** (right-click: Open, Copy my ID, Start with Windows, Quit). Incoming requests pop up with **Accept / View only / Reject**. Without the installer: `dist\mydesk.exe` (GUI) or `dist\mydesk-console.exe -headless` (console).

## 2b. Install on Android (sideload, no Play Store)
1. Copy `app-debug.apk` to the phone, or with USB debugging on run `adb install -r app-debug.apk`. Allow *Install unknown apps* for your file manager if asked.
2. Open **MyDesk** → **Allow** notifications. The app shows the phone's own 10-digit ID.
3. **To control other devices:** type their ID on Home → **Connect**. This is the same viewer as the web app.
4. **To let your PC control this phone:**
   1. Turn on **Start sharing this phone**, then tap **Start now** on Android's screen-recording prompt (one consent; sharing stays on until you stop it or reboot).
   2. On the **Accessibility** chip tap **Enable** → *Installed apps* → **MyDesk** → On → **Allow**. Without this, the phone is view-only.
   3. Optional: on the **Battery** chip, tap **Allow** so Android doesn't kill MyDesk in the background.
5. Incoming requests show a notification with **Accept / View only / Reject**. Accept requires unlocking the phone. Set an unattended password in Settings to connect without anyone at the phone.

Android limits: no file transfer yet, and after a reboot you must tap **Tap to resume sharing** (Android requires a new screen-capture consent). iPhones can't be controlled; Apple doesn't allow it.

## 3. Connect
* **From another PC with MyDesk:** type the other device's ID under *Remote desk* in the MyDesk window and click **Connect**. The web app is built into `mydesk.exe`, so no website is needed.
* **From a phone (or any computer without MyDesk):** open **https://muhammadali-og.github.io/mydesk/** and tap **Add to Home screen**.
  * It's the web app from `clientweb/`, published for free with GitHub Pages by `.github/workflows/pages.yml` on every push. It's only static files and runs no server.
  * HTTPS is required because browsers only allow the encryption on secure pages.
  * Forked this repo? Enable *Settings → Pages → Source: GitHub Actions*, or use `.\scripts\publish-webapp.ps1` to publish to a separate repo.
* Then:
  1. Type the ID and tap **Connect**.
  2. The first time, check that the **fingerprint** matches the one in the PC's MyDesk window.
  3. Enter the password, or tap **Request access**.

| Gesture | Action |
|---|---|
| Tap / double-tap | Left click / double click |
| Long-press or two-finger tap | Right click |
| Hold, then drag | Drag |
| Two-finger drag | Scroll (pan when zoomed) |
| Pinch | Zoom |

## Service mode (UAC / lock / login screen)
A normal program can't see or control the **lock screen, the sign-in screen or UAC prompts**: Windows puts them on a separate *secure desktop*. Installed as a service, MyDesk works like an installed AnyDesk, and the PC is reachable from boot, before anyone signs in.

**Easiest way:** Settings → *Service mode* → **Turn on service mode** (Windows asks for administrator approval; the PC keeps its ID). In service mode the same place has **Turn off service mode**. The desktop app's password and trusted devices are not carried over and are removed when you turn it on: approve your devices once more, and set a password with `mydesk.exe -machine -set-password`.

**When someone connects** without anyone clicking Accept (a trusted device or the password), Windows shows a notification ("MyDesk: a device connected"). Click it to open MyDesk and see or end the session.

By hand:

From an **elevated** PowerShell (*Run as administrator*):
```powershell
.\dist\mydesk.exe -service install
```
This:
* copies the program to `C:\Program Files\MyDesk\mydesk.exe` (a SYSTEM service must never run from a folder users can write to);
* imports your device key and name (**not the password**) from `%AppData%\MyDesk` into `C:\ProgramData\MyDesk`, which only SYSTEM and Administrators can read, so the PC keeps its ID;
* registers and starts the `MyDesk` service (automatic start, restarts on failure);
* allows services to send **Ctrl+Alt+Del** (policy `SoftwareSASGeneration`; the old value is restored on uninstall).

Afterwards:

| | |
|---|---|
| Open the control window | `mydesk.exe -ui` (or just `mydesk.exe`: it notices the service and opens its window) |
| Set the unattended password | elevated: `mydesk.exe -machine -set-password` |
| Change the name (or the optional relay server) | elevated: `mydesk.exe -machine -name "Home PC"` (`-server …`, `-server-key …`) |
| Trusted devices | Trust a device in the MyDesk prompt on the PC when you allow it (pick 1, 7 or 30 days, or Always). Elevated: `mydesk.exe -machine -trusted` lists them, `-untrust <device ID or key>`, `-untrust-all`, `-trust on\|off`, `-trust-remember on\|off` (`-trust-remember-days 7\|30\|90\|0`) |
| Remove | elevated: `mydesk.exe -service uninstall` (settings stay in `C:\ProgramData\MyDesk`; delete that folder to forget the ID) |
| Logs | `C:\ProgramData\MyDesk\service.log`, `helper.log` |

How it works: the service (SYSTEM, session 0) holds the device key and does the encrypted handshake and password check. A helper runs in the signed-in user's session and follows whichever desktop has the input (the normal desktop, the lock/sign-in screen, or a UAC prompt), so the screen and input keep working. The two talk over a SYSTEM-only named pipe. Details: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md), "Service mode".

Notes:
* The control window can't change the password or other settings in service mode; they're machine-wide and need `-machine`.
* Incoming requests are **allowed only in the MyDesk prompt box**. It belongs to SYSTEM, so other programs on the PC can't click it. The control window can reject requests, chat, disconnect and reduce a session's permissions, but not grant them.
* **Trusted devices** reconnect with no prompt and no password, even at the sign-in screen. Only the MyDesk prompt on the PC or an administrator can grant trust. The control window can remove trusted devices (and Disconnect removes that device's trust), but can't add any.
* Remote **file access runs as the signed-in Windows user**, never as SYSTEM, so it's unavailable while nobody is signed in.
* The viewer's **Ctrl+Alt+Del** button (or pressing Ctrl+Alt+Del in the viewer) sends the real secure attention sequence.
* If you used the user-mode autostart, remove it: `.\scripts\uninstall-autostart.ps1`. A user-mode copy started while the service runs just opens the service's window.

**Manual check after installing** (needs a second device as the viewer):
1. Connect by ID, then press **Win+L** on the PC (or *Lock PC* in the viewer). The viewer keeps showing the lock screen. Click or press a key, type the Windows password and press Enter: the desktop comes back.
2. Tap **Ctrl+Alt+Del** in the viewer. The Windows security screen appears, and *Cancel* closes it.
3. In the session, start an elevated program (for example right-click *Terminal* → *Run as administrator*). The UAC prompt shows in the viewer; click **Yes** remotely.
4. Reboot the PC. Without signing in locally, it shows as online in the address book; connect and sign in from the viewer.
5. Sign out and sign in as another user. The session drops, the PC is back within a few seconds, and you see the new user's session.

If something fails, check `C:\ProgramData\MyDesk\service.log` and `helper.log`.

## Settings (web app ⚙)
* **Brokers:** the free MQTT brokers used to find devices. The defaults work; add your own if you like.
* **STUN:** NAT-traversal helpers (Google, Cloudflare by default).
* **TURN (optional):** a relay for networks where direct connection is impossible. Free tiers exist, for example metered.ca's Open Relay; paste its `urls`, `username` and `credential`.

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
  * Lockout: 5 failures, then 5 min, doubling. Each failure costs 1 s, and the minimum length is 10.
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
3. The *Release* workflow builds the installer and publishes the release (installer + `mydesk.exe`, notes generated). Running apps check it once a day and show "Update available" (switch off under Settings).

## Tests
```powershell
cd host
go test ./...                                   # unit + crypto + Go/JS interop
go test -tags public -run "Public|P2P" -v .     # real P2P over the free brokers + STUN
go test -tags e2e -run E2E -v .                 # LAN mode on the real desktop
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
