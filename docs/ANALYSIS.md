# AnyDesk — Reverse-Engineering Notes & MyDesk Plan

## 1. What REA observed in the shipped binary

Target: `E:\Download\Programs\AnyDesk.exe` (8,554,424 bytes,
SHA-256 `3f5a98b1a162ae3b3adf07df38cd554943e79919ff4ae90b44f392959887da22`).
Everything below is **static** — the binary was never executed.

| Fact | Evidence |
|---|---|
| Version 9.8.4.0, x86 (32-bit) PE, built 2026-11-13 | manifest `assemblyIdentity`, PE header timestamp |
| Signed by *AnyDesk Software GmbH*, Stuttgart (DigiCert G4 code-signing, SHA-1 digest + RFC3161 timestamp) | REA `inspect_pe_certificates` ev_f66be691… |
| **No import table at all** | REA `inspect_pe_imports` ev_853dd002… |
| ASLR + NX on, no CFG, no load-config | REA `inspect_binary_hardening` ev_3c344bc2… |
| `.text` = 10 KB, `.itext` = 30 MB virtual / **0 raw bytes**, `.data` = 8.4 MB at **entropy 8.00** | section parse |
| PDB path `…\anydesk\release\app-32\win_loader\Static\AnyDesk.pdb` | debug directory string |

**Conclusion (inferred):** the shipped `AnyDesk.exe` is a tiny *loader*
(`win_loader`). At start-up it decompresses/decrypts the 8.4 MB payload
in `.data` into the empty 30 MB `.itext` section and resolves its own
imports. That's why there are no imports and the real code isn't visible
statically. To decompile the real engine you'd have to run it and dump
the unpacked image. We didn't do that, because rebuilding the *features* doesn't need it.

## 2. How AnyDesk works (public architecture; not observed in this binary)

* **Identity:** each install gets a numeric *AnyDesk ID* registered with
  AnyDesk's "boot"/relay servers. Clients find each other through those
  servers, then try a direct (NAT-traversed) connection and fall back to
  the relay. Ports are 7070, 80 and 443.
* **Transport security:** TLS 1.2 with RSA-2048 key exchange, so every
  session is authenticated and encrypted.
* **DeskRT codec:** a proprietary codec built for screen content. It
  sends only the regions that changed and adapts quality and frame rate
  to the bandwidth.
* **Host side:** a Windows service captures the screen, including the
  secure desktop (UAC and lock screen), injects mouse and keyboard
  input, syncs the clipboard, and transfers files.
* **Access control:** an interactive "Accept" prompt, or an *unattended
  access* password, plus a permission profile (view-only, input,
  clipboard, files and so on).
* **Clients:** native apps for Windows, macOS, Linux, Android and iOS.

## 3. MyDesk — what we rebuild, and how each AnyDesk piece maps

| AnyDesk piece | MyDesk equivalent (own code) |
|---|---|
| Native host + service | `mydesk.exe` — one Go binary with no CGO. It calls Win32 directly (GDI capture, SendInput, clipboard). |
| Native mobile app | **Web app (installable PWA)** served by the host. No app store needed, and it works on Android and iOS. |
| DeskRT codec | **Tile-diff JPEG streaming.** The screen is cut into 64-px tiles and only changed tiles are sent, merged into row runs. A full keyframe is sent when more than 45 % changed. Quality, FPS and scale are adjustable, and ack-based flow control stops lag building up on mobile data. |
| AnyDesk ID + relay servers | Reach the PC from anywhere through **Tailscale** (private VPN, recommended) or a **Cloudflare quick tunnel** (`-tunnel`, public HTTPS URL, no account needed). LAN access works directly. |
| TLS 1.2 | Tailscale WireGuard or Cloudflare HTTPS. `-tls` gives built-in TLS with a self-signed cert. |
| Unattended password | Password (PBKDF2-SHA256, 210k iterations), HttpOnly SameSite=Strict session cookie, per-IP lockout after 5 failures, Origin check on the WebSocket. |
| Remote input | Touch → mouse: direct tap or trackpad mode, right-click, drag, scroll, pinch-zoom. Also a soft keyboard, special keys and combos (Ctrl+Alt+Del is replaced by Ctrl+Shift+Esc, because Windows blocks synthesizing SAS). |
| Clipboard sync | Text clipboard, both directions. |
| File transfer | Browse drives, download files, upload from the phone. |
| Multi-monitor | Switch between monitors. |
| Session actions | Lock PC, view-only mode, refresh. |

### Known limits vs AnyDesk
* It runs as a user process, not a service. The UAC secure desktop,
  the lock screen and the logon screen can't be captured or controlled
  (Windows isolates them). The stream pauses and shows a notice.
* There's no audio or video-codec streaming. JPEG tiles work well for
  desktop work but not for full-screen video.
* It's built for Windows hosts only. Capture and input are isolated in
  `*_windows.go`, so other ports are possible.

## 4. Implementation plan

1. `host/` Go module: config + auth, capture (GDI BitBlt / StretchBlt, cursor overlay, DPI-aware, multi-monitor), input (SetCursorPos/SendInput, unicode typing), clipboard, tile-diff encoder, WebSocket session with flow control, file API, embedded web app, `-tunnel`, `-tls`, terminal QR code.
2. `host/web/`: mobile-first PWA built to [PROTOCOL.md](PROTOCOL.md).
3. Tests: Go unit tests (encoder, auth, rate-limit, paths, key map, frame header), plus an end-to-end test (login → WS → hello → frame → input → clipboard), plus a browser check at phone viewport.
4. Scripts: build, autostart (Scheduled Task), and setup docs.
