# AnyDesk 9.8.4 — deep reverse-engineering findings

Target: `AnyDesk.exe`, SHA-256 `3f5a98b1…87da22`. Each finding is labelled with its evidence type:

* **[static]** REA static inspection of the shipped file (see [ANALYSIS.md](ANALYSIS.md)).
* **[runtime]** observed while the real program ran for 30 s under our own probe (`probe.py`). The probe launched it, recorded its sockets, read strings from its *unpacked* memory, then killed it. It also read AnyDesk's own trace log `%AppData%\AnyDesk\ad.trace` and the *key names* in its config files (values not read).
* **[public]** AnyDesk documentation and third-party analyses, with sources in the research notes.

## 1. Packaging & process model
* **[static]** The exe is a ~10 KB loader (`win_loader`). It decrypts an 8.4 MB payload into an empty 30 MB section at start-up, which is why there is no import table.
* **[runtime]** One launch creates **3 processes** that talk over local IPC (an "IPC namespace" supervised by the service):

| Process | Log tag | Role |
|---|---|---|
| `AnyDesk.exe` | `front` / `hub` | UI frontend (license, jump list, roster/address book) |
| `AnyDesk.exe --local-service` | `lsvc` | **Networking**: `anynet` stack, relay connection, device ID, listen sockets, IPC supervisor |
| `AnyDesk.exe --local-control` | `lctrl` | Screen capture / input / clipboard for the logged-in session |

* **[public]** When *installed*, `--local-service` becomes a Windows service running as SYSTEM. That's how it reaches the UAC and login desktop. Portable mode has the user-level processes only.
* **[runtime]** Concurrency uses a user-mode **fiber scheduler** (`fiber.scheduler`, named fibers such as `device_id`, `quiver_anynet_service`, `online_monitor`).

## 2. Identity (the "AnyDesk ID")
* **[runtime]** At start-up the service logs *"Importing certificate and key"* and *"3 CA certificate(s) loaded"*. `service.conf` holds `ad.anynet.pkey` and `ad.anynet.cert`, and `system.conf` holds `ad.anynet.id`, `ad.anynet.fpr` (fingerprint) and `ad.anynet.alias`.
  → **Each device owns a private key and certificate. The numeric ID is bound to that key. The fingerprint lets the other side verify it's talking to the right machine.**
* **[runtime]** The config also stores `ad.anynet.pwd_hash` and `ad.anynet.pwd_salt` (unattended password saved only as a salted hash), `token_salt` and `auth_tokens` ("remember me" logins), and `two_factor_auth_key` (TOTP).
* **[runtime]** There are permission profiles in config: `ad.security.permission_profiles._default.*` and `._unattended_access.*`.

## 3. Network ("anynet")
* **[runtime]** Connection sequence observed:
  1. Connection manager loads cert, key and CA list. CRLs are checked (`crl.anydesk.com`).
  2. The *main relay connection* starts. A **relay connector** tries, in order: `connect_proxy_443`, `connect_proxy_80`, `socks_proxy_443`, `direct_6568`, `direct_443`, `direct_80` (proxy auto-detected via WPAD).
  3. It connects to a **sticky relay** `relay-<8 hex>.net.anydesk.com`, remembered in `ad.anynet.last_relay`, over **TLS 1.3 `TLS_AES_256_GCM_SHA384`**. Then *"handshake – Using protocol version 3"*.
  4. The relay reports back the device's **external address** (`External address: <public-ip>:<port>`). This is STUN-like and used for NAT traversal.
  5. *"Detected 3 new networks"*: local interfaces are enumerated as direct-connection candidates.
* **[runtime]** AnyDesk uses its **own DNS resolver** (`anynet.dns_resolver`). Nothing appeared in the Windows DNS cache.
* **[runtime]** Protocol message types found in memory include:
  * Peer-to-peer: `punch_req_msg_t` / `punch_rsp_msg_t` (**hole punching**), `addrs_msg_t` (address exchange), `upnp_forwarded_msg_t` (**UPnP port mapping**), `reroute_msg_t`, `relay_type_changed_msg_t`
  * Multiplexing: `vconn_accept_msg_t` / `vconn_close_msg_t` (virtual connections over one link)
  * Other: `wol_wake_msg_t` (**Wake-on-LAN**), `handshake_msg_t`, `accept_msg_t`, `inject_msg_t` (input)
* **[public]** Firewall needs TCP 80/443/6568 to `*.net.anydesk.com`. LAN discovery uses UDP 50001–50003 with multicast `239.255.102.18`. Direct inbound connections use TCP 7070.

## 4. Screen engine ("DeskRT")
* **[runtime]** Modules found: `desk_rt.area_tracker`, `desk_rt.surface`, `desk_rt.d3d_view` (Direct3D renderer on the viewing side), `capture.hash_map` (**hash-based change detection of screen areas**), `capture.force_mdriver` (optional mirror driver), `capture.x11_xdamage` (Linux damage events). Screen recording and playback (`seek_msg_t`, `set_speed_msg_t`) are built in.
* **[public]** Claims 60 fps, under 16 ms latency on LAN, about 100 kB/s.

## 5. Feature modules (UI string namespaces in memory)
* **[runtime]** In memory: `ad.connect`, `ad.accept`, `ad.abook` (address book), `ad.session_queue`, `ad.file_manager` / `ad.file_browser` / `ad.dragdrop`, `ad.chat`, `ad.screen_recording`, `ad.tcp_tunnel`, `ad.vpn`, `ad.remote_shell`, `ad.sys_info`, `ad.alias`, `ad.security`, `ad.wol`.
* **[runtime]** Services in the trace: `app.discovery_manager`, `permission_profile_manager`, `app.local_file_transfer`, `app.invitation_manager`, `app.online_monitor` (presence of address-book contacts), `clipbrd.capture`, `app.printer_worker` (remote print).

## 6. What MyDesk copies, and how ([ARCHITECTURE.md](ARCHITECTURE.md))
| AnyDesk (observed) | MyDesk (own code) |
|---|---|
| per-device key + cert, ID bound to key, fingerprint | per-device ECDSA P-256 key; the server assigns a 9-digit ID bound to the key, verified with a challenge signature; fingerprint shown and pinned |
| boot/relay servers, sticky relay, TLS 1.3 | `mydesk-server` (rendezvous + relay in one binary), WSS (TLS 1.3 via the server or Cloudflare) |
| end-to-end session handshake (protocol v3) | MDP v1: ECDH P-256 + ECDSA-signed transcript → HKDF → AES-256-GCM, so the relay can't read anything |
| `pwd_hash` / `pwd_salt`, accept dialog, permission profiles | PBKDF2 hash; password proof bound to the session (never sent); Accept/Reject dialog with full / view-only choice; permissions enforced on the host |
| hole punching / UPnP / direct | relay always works. Direct LAN connection is a later phase |
| file manager, chat, recording, address book, online monitor | all implemented inside the encrypted channel / client |
| SYSTEM service for UAC and login screen | `mydesk.exe -service install`: SYSTEM service + per-session desktop helper over a SYSTEM-only pipe (docs/ARCHITECTURE.md, Service mode) |
