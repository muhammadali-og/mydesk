# MyDesk roadmap (2026-12-06)

What to build next, and why. This rests on three inputs:
* a feature-gap check against our AnyDesk reverse engineering (`ANYDESK_*_RE.md`);
* web research on AnyDesk, TeamViewer, RustDesk, Chrome Remote Desktop, Parsec, Jump Desktop and MeshCentral;
* what MyDesk is for: **free and serverless, so that you can reach your own PC from your phone, and help family members who are not technical.**

## How the ranking was done
Each idea was scored on five questions:
1. **Reach.** Does it make "I can get to my PC when I need it" more reliable? This counts most: a remote-access tool that can't connect is worth nothing.
2. **Frequency.** How often would a real user notice it, every session or once a year?
3. **Fit.** Can it be done with no server, using only public MQTT, STUN, WebRTC and the user's own devices?
4. **Risk.** Does it widen the attack surface? If so, it must come with its own safety rails.
5. **Cost.** Effort across three codebases (Go, Kotlin, web) plus real-device testing.

## Key insight from the "mom switches on my PC" scenario
Trusted devices (now being built) remove the Accept click. But **the desktop app only runs after someone signs in to Windows.** If the PC has a Windows password, mom would have to sign in, which defeats the point. The **service mode** we already have runs at boot, before sign-in, and can show the lock screen. Making service mode solid and easy to set up (it is untested on a real PC) is therefore part of the same feature, not a side project. The installer option exists; it needs a real-user test (sign-in screen, UAC prompts, Ctrl+Alt+Del) and a clear switch in Settings.

## Tier 1: next (high value, fits serverless)
| # | Feature | Why | Notes |
|---|---|---|---|
| 1 | ~~**Trusted devices**~~ ✅ 2026-12-07 | Connect to your own PC with no one present, and survive the phone app being closed or killed | Device-bound keys per host, chosen expiry, one-click revoke (PROTOCOL_V2 B3b) |
| 2 | ~~**Service mode, verified and promoted**~~ ✅ 2026-12-07 | Reach the PC at the sign-in screen, after a reboot, and through UAC prompts | Verified on the real PC (reboot, sign-in, Ctrl+Alt+Del, UAC). Settings switch on/off (UAC), and the service's window shows the full app |
| 3 | **Remote restart, then auto-reconnect** ✅ 2026-12-21 | Fix a stuck PC from far away. Pairs with resume and trusted devices | Done: "Restart PC" in the viewer's keys sheet, offered only in service mode (the service comes back at boot). The viewer waits up to 5 min, then signs in again: a trusted device with its key, others with the form. Any host restart now also reconnects a trusted device automatically (its resume ticket is gone, so it signs in with its key). Android host: not offered |
| 4 | **Privacy mode (black screen) + block local input** ✅ 2026-12-21 | Work on your PC at home without someone watching or touching it. Top request across all tools | Done (Windows): a black, click-through cover per monitor with `WDA_EXCLUDEFROMCAPTURE` (tested: neither desktop duplication nor GDI sees it) and low-level hooks that drop non-injected input. "Privacy" in the viewer's tools; it ends with the session. Ctrl+Alt+Del still works locally. Android: not offered |
| 5 | **Video as a WebRTC video track (H.264/VP8)** ✅ Windows and Android hosts 2026-12-21 | Far less data and smoother motion on mobile networks than per-frame images. Noticed in every session | Windows: Media Foundation H.264 + GCC bandwidth estimation, JPEG kept as the fallback (PROTOCOL_P2P §4 "Video track"). Capture uses DXGI Desktop Duplication (~3 ms per 1080p frame instead of ~45 ms with GDI, which stays the fallback). Android: libwebrtc's encoder (hardware H.264 where available, else VP8), fed the frames MediaProjection already captures |
| 6 | ~~**Windows toast when someone connects**~~ ✅ 2026-12-07 | Visibility is the main defence against scams and misuse, now that trusted devices skip the prompt | Name, "trusted device", and a Disconnect action |
| 7 | **Protect the identity key at rest** ✅ 2026-12-21 | `identity_key` sat in plain JSON. Anyone who copied config.json became this PC | Done: Windows keeps it as `identity_key_dpapi`, DPAPI user scope for the desktop app and machine scope for the service's folder (SYSTEM + Administrators only, and elevated installs must read it). Old plain keys are encrypted on the next start, same ID. A key that can't be decrypted stops the start instead of being replaced. Android already keeps its key in the AndroidKeyStore |
| 8 | **Update check from GitHub Releases** ✅ Windows host | Users run old builds forever otherwise | Serverless: GitHub's public API. Show "update available" with the changelog. Never install silently without a signature check |

## Tier 2: done in v3.2.0, except #17
Built 2026-12-21. What is tested and what is not: `docs/CONTEXT.md`, newest log entry. **#17 needs the project owner:** apply at the SignPath Foundation, then add signing to `release.yml`.
| # | Feature | Why | Notes |
|---|---|---|---|
| 9 | **Wake-on-LAN through a LAN helper** ✅ | Switch on a sleeping PC from outside | Serverless trick: another MyDesk device on the same LAN (a second PC, or an Android phone left at home) gets a sealed "wake" request over MQTT and broadcasts the magic packet. The host records its MAC while awake |
| 10 | **Audio** ✅ | Videos, calls and alerts on the remote PC | WebRTC audio track; Windows WASAPI loopback; Android `AudioPlaybackCapture` (Android 10+, limited by app policy) |
| 11 | **Drag-and-drop upload; images and files on the clipboard** ✅ | Everyday file moves without the file panel | The browser drop event goes into the existing upload path |
| 12 | **TOTP two-factor for the unattended password** ✅ | Defence in depth if the password leaks | Fully local (RFC 6238); a QR code for the authenticator app; backup codes |
| 13 | **Session timeout, and lock the PC when the session ends** ✅ | Don't leave the PC unlocked after a session | Host settings; AnyDesk has both |
| 14 | **"Help me" mode: one-time support code** ✅ | Helping mom: she reads out a short code, no password or account | A temporary password valid for one session, shown big on her screen (like Quick Assist) |
| 15 | **Whiteboard / pointer on the remote screen** ✅ | Show mom where to click | A transparent overlay window on the host that draws strokes sent by the viewer |
| 16 | **Mobile viewer gestures** ✅ | The phone is the main viewer | Two-finger scroll, a three-finger tap for the keyboard, a right-click button, zoom that follows the cursor |
| 17 | **Code-sign the Windows build** | SmartScreen warnings scare users | Free for open source through the SignPath Foundation (needs an application) |
| 18 | **Android host file transfer** ✅ | Files are off on Android today | Storage Access Framework picker; scoped storage |

## Tier 3: later or niche
**Done in v3.2.0:** switch sides; system info; sign out and shut down; address-book groups, export and import; several viewers at once, each with its own permissions.

**Not built, and why:**
* **Remote terminal** (PowerShell): a viewer with control can already open one on the screen. A hidden one adds risk and little else.
* **TCP port forwarding / tunnels**: a browser can't listen on a port, and it would open the PC's whole network to a viewer.
* **Address-book syncing**: export and import covers it for now. Idea: syncing between your own devices over MyDesk itself (no cloud).
* **Relay through one of your own devices** (a project of its own; until then the TURN field or `server/` covers these networks) for networks where direct P2P fails (strict CGNAT on both ends). A TURN-like role on a PC you trust, end-to-end encrypted.
* **Remote printing**: high effort, rare need.

## Next (after v3.7.0)
1. **Test 3.7.0 on the real PCs and phones** (the "Not tested" list in `docs/CONTEXT.md`): administrator access, copying from a OneDrive desktop, the picture with NVIDIA and AMD.
2. **#17 code signing:** the owner applies at the SignPath Foundation.
3. **Android installs without warnings (owner):** the standard APK installs after Google's *Scan app* (confirmed by the owner on 2026-12-23). To go further: file a Play Protect appeal for the phone-control APK (https://support.google.com/googleplay/android-developer/contact/protectappeals), and register for Android developer verification before it becomes worldwide (planned for 2027). The Play Store would end the warnings for the standard app.
4. **The look of the app:** being built on branch `ui-redesign`. It takes over 3.7.0 first, then the owner decides when it is switched on.
5. **The open security points below:** the pre-auth slots first.
6. **Android as a host:** pictures and files on the clipboard (text only today).
7. **iPhone and Mac apps:** the web app already works as a viewer on both. A Mac host needs a Mac to build and test on; an iPhone app needs an Apple developer account ($99 a year) and can show its screen, but Apple allows no app to control an iPhone.
8. **Ideas:** free window sizes for *Match my window* (needs a signed virtual display driver); start sessions in full screen; warn the viewer before a session when the other PC is very busy; files without a screen session; a broken copy goes on where it stopped; several monitors side by side; plain fields for a TURN relay instead of JSON.
9. **Inject input with the user's own rights** in service mode, so that Windows itself keeps a viewer without administrator access out (`shortcut:` in `host/admin_windows.go`).

## Security follow-ups (from the trusted-devices review, 2026-12-06)
* ~~Trusted devices in service mode~~: done 2026-12-07 (SYSTEM prompt on a private desktop, admin CLI; verified at the lock screen).
* **Dedicated web origin** for the hosted client (its own GitHub account or domain). Until then, no other Pages site may be published on `muhammadali-og.github.io` (any script there can use the device keys).
* **Longer device fingerprint** next to the 10-digit device ID in the Accept dialog and the Trusted list (the ID is about 33 bits and can be ground).

## Security follow-ups (from the full review, 2026-12-21)
Fixed the same day: remote Files refused network and device paths (an NTLM hash leak); keys and mouse buttons a viewer left held are released when the session ends or loses Input; the password hash is DPAPI-encrypted at rest like the device key; the Android signing secrets reach only the APK build step. Still open, most important first:
* **Password spraying across every online host.** Online IDs are public (retained presence on the brokers), and the per-host and per-IP limits still allow thousands of guesses a day from many IPs. **Mostly done in v3.2.0:** weak passwords are refused and TOTP exists. Still open: notify the PC user after repeated failures.
* **Anyone watching the brokers can abort a connection attempt** with a junk record (the client gives up after 6 bad HELLO_H; the host's first record must be the offer), and 30 hellos a minute plus 8 idle pre-auth slots block new connections. **Junk records no longer abort a connection (v3.2.0).** Still open: a stranger can use up the global 30 hellos a minute and the 8 pre-auth slots (3 minutes each).
* **HELLO_H's name, salt and auth flags aren't signed** (a broker can change the shown name, hide device sign-in, or swap the salt to lock the user out). Sign them with the transcript in a protocol v2 (Go, JS, Kotlin).
* **Names in clear on the brokers:** the viewer's device name is in HELLO_C. Send it only inside the sealed `auth`.
* **`mydesk-console.exe` serves the LAN web app over plain HTTP by default** (`-lan=true -tls=false`). Default to `-lan=false` or TLS.
* Pin the release workflow's actions by SHA.

## Considered and rejected
* **A MyDesk account, cloud address book or relay service:** each one breaks "free and serverless".
* **Silent Android hosting after a reboot:** Android requires a consent tap for screen capture (MediaProjection) each time capture starts. No app can bypass it, AnyDesk included. Document it instead.
* **iOS host:** Apple doesn't allow control. iOS could only ever be a viewer, and the web app already works there.

## Testing backlog (from the 2026-12-06 inventory; standing rule: test every feature like a real user)
These exist but have never had a real-user test:
1. ~~Service mode on a real PC: sign-in screen after a reboot, UAC, Ctrl+Alt+Del~~: all passed from the phone on 2026-12-07.
2. Android notification actions (Accept / View only / Reject).
3. Phone-host permission toggles mid-session.
4. Unattended password with Android capture mode "always".
5. Lockout after wrong passwords, in the UI.
6. A real Wi-Fi → mobile-data switch mid-session (resume was tested with a forced drop).
7. Phone-viewer typing (IME), special keys and a hardware keyboard → PC.
8. Clipboard with the phone, both ways (text since v3.3.0; automated tests only).
9. ~~Recording, in the browser and in the Android WebView~~: saved on both, 2026-12-22 (playback not checked).
10. Presence dots after a host goes offline or restarts. (Windows host now corrects a stale "offline" for itself, 2026-12-07; the Android host does not yet. Still needs a real-user test.)
11. Tray menu items (Open, Copy ID, Start with Windows, Quit with sessions open).
12. Battery-exemption prompt and the Accessibility help text on Android.
13. Multi-monitor switching (needs 2 screens).
14. A clean second PC (Windows Sandbox) install, and PC→PC upload through the file dialog.

Sources: competitor research of 2026-12-06 (see the session notes). AnyDesk unattended access: https://support.anydesk.com/docs/unattended-access.md · TeamViewer trusted devices: https://www.teamviewer.com/en-in/global/support/knowledge-base/teamviewer-classic/security/trusted-devices/trust-management-for-trusted-devices · RustDesk 1.4.0 release notes: https://github.com/rustdesk/rustdesk/releases/tag/1.4.0 · Chrome Remote Desktop curtain mode: https://support.google.com/chrome/a/answer/2799701 · AnyDesk 2024 incident: https://anydesk.com/en/public-statement-2-2-2024
