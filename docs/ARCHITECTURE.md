# MyDesk v2 — architecture

> **Update:** the primary design is now **serverless P2P**: devices find each other through free public MQTT brokers and connect directly with WebRTC. No MyDesk server is needed, see [PROTOCOL_P2P.md](PROTOCOL_P2P.md). The server design below is kept as an optional relay for networks where direct connections are impossible.


MyDesk v2 has three programs, all our own code:

```
  phone / laptop browser            mydesk-server (VPS / Cloudflare)          Windows PC
  ┌──────────────────────┐   HTTPS   ┌──────────────────────────────┐  WSS   ┌──────────────────────┐
  │ web client (PWA)     │──────────▶│ /api/connect  /api/presence  │◀───────│ mydesk.exe (host)    │
  │  address book, ID    │           │ /host  (device registration, │ /host  │  identity key + ID   │
  │  connect, viewer,    │  WSS      │         presence, "incoming")│        │  capture/input/files │
  │  chat, files, record │──────────▶│ /relay (pairs 2 sockets,     │◀───────│  accept dialog       │
  └──────────────────────┘  /relay   │         copies bytes)        │ /relay │  local UI window     │
            ▲                        │ /      (serves web client)   │        └──────────────────────┘
            └─── end-to-end encrypted MDP channel (server can't read it) ───────────────▲
```

* **mydesk-server** (`server/`) is the rendezvous + relay, like AnyDesk's boot and relay servers. It keeps a registry `ID ↔ device public key`, keeps track of which devices are online, forwards connection requests, and relays encrypted bytes. One Go binary. Run it on a small VPS or any always-on machine, or behind a Cloudflare named tunnel. It also serves the web client.
* **mydesk.exe** (`host/`) runs on each Windows PC:
  * A per-device ECDSA P-256 key gives it a permanent 9-digit ID, bound to the key on the server (challenge–signature, so nobody else can claim the ID).
  * It holds a WebSocket to the server and answers incoming requests: unattended password, or an interactive Accept/Reject dialog with full / view-only choice.
  * It runs sessions over the encrypted relay channel.
  * It shows a local control window: your ID, password, sessions, chat, and connecting to other IDs.
  * The v1 LAN mode (direct HTTP on port 7777) still exists.
* **Web client** (`clientweb/`): any browser (Android, iOS, Windows, Mac, Linux) can connect to any ID.
  * Address book with online status and pinned fingerprints.
  * Viewer, input, keyboard, clipboard, file manager, chat, session recording.

## Service mode (`mydesk.exe -service install`)

Mirrors an installed AnyDesk (`--local-service` as SYSTEM + a per-session process, see [ANYDESK_RE.md](ANYDESK_RE.md)):

```
 session 0                                      console session (1, 2, ...)
 ┌──────────────────────────────┐  named pipe   ┌──────────────────────────────────┐
 │ MyDesk service (LocalSystem) │  SYSTEM-only  │ mydesk.exe -service-helper       │
 │  identity key, rendezvous,   │◀─────────────▶│  (SYSTEM token, session id set)  │
 │  MDP handshake + auth,       │ plain session │  follows the input desktop:      │
 │  SendSAS (Ctrl+Alt+Del)      │   messages    │  Default / Winlogon / UAC        │
 └──────────────────────────────┘               │  capture, SendInput, clipboard,  │
                                                │  files (as the signed-in user),  │
                                                │  control window (as the user)    │
                                                └──────────────────────────────────┘
```
* `service_windows.go`: SCM handler, install/uninstall, helper supervision (restart on exit or console session change), Ctrl+Alt+Del.
* `helper_windows.go`: helper main, user impersonation for files, starting the UI/browser with the user's token.
* `svcpipe.go` / `svclink.go`: pipe framing (`kind u8 | stream u32 | len u32 | payload`), stream multiplexing, session forwarding, accept prompts and status. Each session in the helper uses the same `transport` interface as the LAN and relay transports, so `session.go` is shared.
* `front.go` / `servicefront_windows.go`: the **front**, `mydesk.exe` run by the signed-in user: one window, the tray icon and the "someone is connected" bar (`sessionbar_windows.go`). Its window's API calls are passed to the helper. It holds `GET /ui/api/front` open; when that request ends for any reason (Quit, End task, a crash) and Windows isn't signing out, the helper ends all sessions. If someone is signed in and the front can't be started for about 30 s, sessions end too.
* `machinepatch.go`: a settings change from the window. The front checks it, writes it to a file (a password only as its salted hash) and runs `mydesk.exe -machine -apply <file> -apply-sum <SHA-256>` through a UAC prompt.
* `localclip.go`: this PC's own clipboard for the window, served only by the user's process, never by SYSTEM.
* `desktop_windows.go`: `OpenInputDesktop` + `SetThreadDesktop` on locked OS threads for the capture loop and the input worker.

## Security model
* The server is **untrusted for content**. Every session is end-to-end encrypted (MDP v1: ephemeral ECDH P-256, host-signed transcript, HKDF, AES-256-GCM). The relay only ever sees ciphertext.
* **Host authenticity:** the client checks the host's signature with the host public key. That key comes from the server for the requested ID and is **pinned** in the address book after the first connection (TOFU), and its fingerprint is shown to the user. A key change triggers a loud warning.
* **Password** is never sent. The client proves knowledge with `HMAC(PBKDF2(password), transcript)`, bound to this session's keys, so it can't be replayed or relayed.
* The host enforces the lockout (5 failures per client IP, then 5 min, doubling) plus a 1 s penalty per failure. The server rate-limits connection requests per IP.
* An optional **server key** stops strangers from registering devices on your server.
* Permissions are enforced on the host: input, clipboard, files.

## Phases
1. **Now:** server (ID, presence, relay), MDP E2E, host registration and sessions, accept dialog, web client v2 (address book, chat, files over the channel, recording), host local window.
2. **Next:** direct LAN connection without the server, LAN discovery (UDP multicast), Wake-on-LAN. (The Windows service for the UAC and sign-in screen is done: see Service mode.)
3. **Mobile host:** an Android app (MediaProjection + AccessibilityService). Needs Android Studio / SDK. iOS can only share its screen (view-only), like AnyDesk.

The wire formats are in [PROTOCOL_V2.md](PROTOCOL_V2.md). The session message set (input, frames, clipboard) is the same as v1, see [PROTOCOL.md](PROTOCOL.md).
