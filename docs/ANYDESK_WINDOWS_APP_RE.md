# AnyDesk 9.8.4 Windows app shell: reverse-engineering notes

Method: a 28 s portable run of a copy of `AnyDesk.exe` (SHA-256 `3f5a98b1...87da22`) under a probe that dumped strings from the unpacked memory of all three processes, listed their command lines and top-level windows, then killed the tree (no AnyDesk process remained; no installer, `--install`, `--service` or `--remove` was run). The original `probe.py` was not found, so `probe2.py` was written with the same approach. Also used: `ad.trace` (log lines only), REA `inspect-pe-resources`. No ID, alias, password or config value was read or recorded.
Tags: **[observed]** seen in strings/trace/resources/windows; **[inferred]** deduced from observations or general knowledge, not seen directly. Installed-mode behaviour (service, Run key, firewall) was NOT observed.

## 1. Process model and single instance
* **[observed]** Three processes: UI frontend (`front`), `--local-service` (`lsvc`), `--local-control` (`lctrl`). The frontend starts the others (`app.named_process_starter`: "Spawning local service", "Starting control process in session 1"; it fell back to "spawning directly in current session" because the user token query failed with error 1314).
* **[observed]** IPC is an "IPC namespace" (`fiber.ipc_namespace`, `Global: no` in portable mode). The service "supervises" it. Frontend and control each do a "process login" to the service (`Process start: ... (frontend)`, `(control:1)`). The service also logs "Using existing control", so one control process exists per OS session.
* **[observed]** Per-session control process owns the **tray icon** (`ad_app.tray - Created the icon` is logged by `lctrl`), the clipboard capture and the printer worker. Window classes `ad_win#2` (main window, titled "AnyDesk") and `ad_msg_wnd_cls` (hidden message windows, one per process). Qt5 classes (`Qt5QWindowIcon`, `QTrayIconMessageWindow`) are also present.
* **[inferred]** The IPC namespace name is the single-instance mechanism: a second launch finds the namespace and sends it a command (`--connect`, `--accept`, `--show-settings`), as trace lines "Dismissing connect request via cmd line because there is already a session" suggest.
* **[observed]** `regcfg_watcher` fiber and "Adding GPO defaults layer / GPO overrides layer": settings can be forced by registry policy.

## 2. Main window
* **[observed]** One window, 1440x774 (DPI-aware: manifest `dpiAware true/PM`, `asInvoker`). Config flags: `ad.ui.main_win.max`, `ad.ui.show_tile.*`, `ad.ui.show_invite`, `ad.ui.show_choose_alias`, `ad.ui.abook_on_startup`, `ad.ui.alias_or_id`.
* **[observed]** Layout (strings and routes): left sidebar with **"Your Address"** (`ad.connect.share`; click to copy, tooltip shows alias and ID, "Invite..." link, "Set an alias", "Set a password" prompt, indicator that turns red when the relay link is up), a **"Remote Desk"** box (placeholder "Enter Remote Address", **Connect** button, **File transfer** button), and a main view with tiles: **Recent Sessions** (speed dial, online dot per entry), **Discovery** ("Find other AnyDesk clients in your local network", Enable now), session invitations, what's new, onboarding tiles (unattended access, ACL, connection types), update/"Install AnyDesk on this device" tile, telemetry consent tile. Routes: `/home/sidebar/address_applet`, `/home/mainview/roster_applet`, `/home/news/whats_new`, `/settings/...`, `/about`, `/calendar`.
* **[observed]** Address book: multiple books ("My Address Book"), tags, filter, sort (name, alias, ID, address, last session), item menu (Connect, Invite, Remote Shell, TCP tunnel, Add to Desktop, Wake-On-LAN group, Copy).
* **[observed]** Top menu: Address Book, Settings, History (Recent Sessions), About, Help, Install Latest Version, New Session / New Tab / New Window.
* **[observed]** Jump list (taskbar right-click): New Session, Recent Sessions, Record Screen, Settings (the update failed here: "Access is denied").

## 3. Incoming request (Accept) window
* **[observed]** Title "AnyDesk (%s)", text "would like to view your desk" (or "transfer files" / "establish a VPN connection"), identity line "verified / not verified by the server", **Accept**, **Dismiss**, **Disconnect**, **More**, Chat (with Open Log), switch sides, Report abuse. A scam warning precedes first accept ("Legitimate supporters will never cold call you", "I trust this call", "Do not show this warning again").
* **[observed]** "Allow to:" toggles (all per-session): control (input), screen, sound, clipboard, clipboard files, file manager, block keyboard and mouse, lock device on session end, record the session, privacy mode, remote shell, TCP tunnel, VPN, whiteboard, forbidden windows, change resolution, restart, sign out user, see system info. Tab "Connection Permissions".
* **[observed]** One window lists all active sessions; closing it asks "Closing this window will close all active sessions" (`confirm_close`). Settings: auto-close Accept window, raise it on chat message. Invitation notices open in a separate notification window (optional).
* **[observed]** Viewer toolbar ("nubsi" pie/top bar): session tabs, monitor selector (Screen N, detach with Ctrl-click), Display (quality Best/Balanced/Fast, scale: original/stretch, show remote cursor, full-screen), Keyboard, Input, Permissions, Privacy mode, Record, Whiteboard, File manager, Clipboard (insert as typing), Ctrl+Alt+Del, Restart remote, Sign out, Switch sides, Close.

## 4. Tray icon
* **[observed]** Tooltip states: "AnyDesk - ready", "AnyDesk - no service", "%d sessions"; flag `ad.ui.cfg_show_tray_icon`. Menu entries in `ad.ctrl.*`: **New Session, New Window, Settings, Stop AnyDesk**. "Stop AnyDesk" asks: "All current sessions will be closed. Your desk won't be available to AnyDesk users anymore."
* **[inferred]** Closing the main window keeps the control process (tray) alive, so the desk stays reachable; only "Stop AnyDesk" quits. Windows toasts use `<toast>` XML (chat, invitations). Taskbar option: "Hide local taskbar if AnyDesk window is maximized".

## 5. Install, service, autostart, update
* **[observed]** Switches (names only, from strings): `--install <dir>` with `--silent`, `--start-with-win`, `--create-shortcuts`, `--create-desktop-icon`, `--create-taskbar-icon`, `--update-main|stable|beta|disabled`, `--remove`, `--remove-first`, `--new-install`, `--finish-update`, `--clean`, `--service`, `--start-service`, `--stop-service`, `--restart-service`, `--install-driver`, `--tray`, `--agent-tray`, `--frontend`, `--show-settings`, `--connect`, `--accept`, `--with-password`, `--set-password`, `--get-id`, `--get-status`, `--alias`, `--register-license`, `--user-path`, `--global-cfg-path`, `--dont-update`, `--disclaimer`.
* **[observed]** Install dialog: "Accept & Install", install path, "Start AnyDesk with Windows", "Create shortcuts in the start menu", "Create a desktop icon", "Create taskbar icon", optional printer and VPN driver, "allow usage data". Existing install: Update / downgrade / config-update variants, "Start installed version". Needs admin ("You need administrative privileges to install"). Uninstaller: `AnyDeskUninst%04x.exe`, checkbox "Remove configuration files" (warns alias is lost), removes start menu, desktop, autostart link, file association `*.anydesk`, optional VPN driver. Registry key `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\AnyDesk` is the install marker ("not installed (<4)" when absent).
* **[observed]** Portable run reused `%AppData%\AnyDesk\{user,system,service}.conf` plus `ad.trace`; installed config is `C:\ProgramData\AnyDesk` (string seen). Setting "Start AnyDesk with Windows" lives in `ad.cfg.sec.access.launch` (Unattended Access page).
* **[inferred]** Installed mode: `--service` registered as a Windows service (display name "AnyDesk Service", seen as a string) running as SYSTEM, auto-start; it spawns `--local-control` into each user session and the login/UAC desktop; a shortcut or Run entry launches the frontend/tray at logon. Firewall rule: no `netsh`/rule strings of AnyDesk found, so probably none (outbound-only design).
* **[observed]** Update channels: stable (recommended), beta, disabled; "Install Latest Version" in menu; downloader fiber in the service.

## 6. Settings categories
Subtitle groups **Application / Security / Session / Account**. Pages (`ad.cfg.*`, each toggleable via `ad.ui.cfg_enable_*`): Interface (language, theme light/dark/system, ID vs alias, tray, taskbar, accept-window behaviour, comment on session end), **Security** (interactive access mode, **Unattended Access** with password + autostart + 2FA + warnings, **Access Control List**, auto-disconnect on inactivity, login tokens, discovery hide, settings protected by OS credentials, update channel, **permission profiles**: Full Access, Support Session, File Transfer, Screen Recording, Unattended Access, Session Invitation, Custom, each with optional password and default), **Privacy** (user name/image, online status visibility, screen frame, chat), **Connection** (direct connections, local port, proxy, own server), Display (rendering mode D3D/GL/GDI, full-screen, quality, cursor), Audio (transmit output/mic), Input (keyboard mode), Capture, File transfer, Recording (auto-record incoming/outgoing), Screen recording, Wake-On-LAN, VPN, Printer, Remote shell.

## 7. Design implications for MyDesk (Wails)
1. **Window:** single main window, two-column: left "This desk" card (9-digit ID with copy, status dot, one-time/permanent password with regenerate, alias later) and Remote ID box + Connect; right tiles: Recent sessions with online dot, address book, LAN discovery later. Menu: Address book, History, Settings, About.
2. **Accept window:** separate always-on-top window, countdown, Accept / Reject, checkboxes for view-only, control, clipboard, files, audio, chat; list all active sessions, "Disconnect" per session, remember choice per peer. Show identity-verified fingerprint line and an anti-scam warning on first accept.
3. **Tray:** tray owned by the long-lived process. Menu: New session, Open MyDesk, Settings, Quit. Tooltip: ready / no connection / N sessions. Close button hides to tray; Quit asks to confirm when sessions exist or unattended access is on.
4. **Single instance:** named pipe/mutex per user; second launch forwards its args (`mydesk://connect/<id>`, `--show`) and exits.
5. **Installer:** NSIS/WiX with options: install dir, start with Windows, Start-menu and desktop shortcuts, install as service (unattended), keep or remove config on uninstall. Writes an Uninstall key. CLI: `--install --silent --start-with-win --create-shortcuts`, `--service install|remove`, `--tray`, `--set-password`, `--get-id`.
6. **Service mode:** match our `-service install` (SYSTEM + per-session helper). Tray/UI always runs as the user; the service owns the identity and relay link; UI connects over a local pipe with a login handshake. Show "no service" state in tray.
7. **First run:** welcome prompt to set a permanent password, optional alias, explain unattended access with warning text; unattended access off by default; recommend 2FA and an allow-list; opt-in telemetry only.
8. **Settings:** Interface, Security (permission profiles, allow-list, auto-disconnect, unattended), Privacy, Connection (server URL, proxy), Display, Audio, File transfer, Recording, Updates.

## Evidence table
| Claim | Evidence |
|---|---|
| 3 processes, `--local-service`, `--local-control` | probe process list, **[observed]** |
| Tray created by control process | trace `ad_app.tray - Created the icon` (lctrl), **[observed]** |
| Tray menu and tooltips | strings `ad.ctrl.new_connection/new_window/settings/quit_*`, `ad.ctrl.tray.*` |
| Qt5 UI, hidden message windows | window classes `Qt5QWindowIcon`, `ad_msg_wnd_cls`, `QTrayIconMessageWindow` |
| Main window | window `ad_win#2` "AnyDesk"; `ad.connect.*`, `/home/*` routes |
| Accept permissions | `ad.accept.auth.*`, `ad.accept.btn.*`, `ad.accept.confirm_close.*` |
| Install options and switches | `ad.inst.*`, `ad.uninst.*`, command-line strings in memory |
| Install marker | trace `Uninstall\AnyDesk is not valid`, `Install status: not installed` |
| Settings pages and profiles | `ad.cfg.*`, `ad.ui.cfg_enable_*`, `ad.cfg.sec.perm.profile.names.*` |
| GPO policy layers | trace `Adding GPO defaults/overrides layer` |
| Manifest | PE resources: 7 icons in 2 icon groups, version, manifest `asInvoker`, per-monitor DPI |
| Service/Run-key/firewall details | not observed, **[inferred]** only |
