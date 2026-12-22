# AnyDesk behaviour notes (static only)

Adds to the three `ANYDESK_*_RE.md` files. Nothing was run. Evidence is a key in the English string/config table
embedded in the binaries: `lib/arm64-v8a/libadext.so` (APK, "A"), Linux 8.1.1 `anydesk` ("L"), iOS 7.1.1
`en.lproj/Localizable.strings` ("I"). Keys are the same across A and L for the items below unless noted.
**[O]** = observed in the file, **[I]** = inferred. These are different versions from the Windows 9.8.4 studied before,
and the Android table includes desktop strings, so a string does not prove that a given platform shows it.

Not examined: Windows exe (packed, so no new facts), macOS dmg, FreeBSD beyond a string check, Java classes and
APK `res/` layouts (REA had no JADX or apktool in this session), the iOS UI code.

## 1. Session lifetime on the controlled PC
- **[O]** One accept window holds all sessions. Closing it asks "Closing this window will close all active sessions"
  (`ad.accept.confirm_close.msg`, title "Close Sessions"). It has per-session Disconnect (`ad.accept.btn.disconnect`).
- **[O]** "Automatically close the Accept window" when all incoming connections ended (`ad.cfg.ui.auto_close_accept_window.*`).
  It can be brought forward on a chat message (`ad.cfg.ui.to_top_on_chat`). Config `ad.session.keep_accept_after_close=0`.
- **[O]** Tray/quit: "Stop AnyDesk" asks first: "All current sessions will be closed", and says the desk will no longer
  be reachable (`ad.ctrl.quit_caption`, `ad.ctrl.quit_text`). Menu also has "Exit" (`ad.menu.quit`).
- **[O]** Tray tooltip shows state: "AnyDesk - ready", "- no service", "%d sessions" (`ad.ctrl.tray.*`).
- **[O]** macOS: quitting AnyDesk *on the remote device* warns the session ends for good (`ad.dlg.osx_quit.warning.*`).
- **[O]** Screen frame: an optional coloured border on the controlled screen (`ad.cfg.priv.screen_frame.*`: enabled,
  colour, width, height, opacity). A frame is the visible "someone is connected" marker; its default is unclear (both
  `ad.features.screen_frame=false` and `=true` exist).
- **[O]** Interactive access has three modes: "Always show incoming session requests", "Only ... if AnyDesk window is
  open", "Never" (`ad.cfg.sec.access_mode.*`). The viewer can get "AnyDesk's window must be open on the remote device"
  (`ad.dlg.closed.no_logon_frontend.message`). So the window being open can be a condition for *accepting*.
- **[O]** Inactivity auto-disconnect for incoming sessions, with minutes (`ad.cfg.sec.auto_disconnect.*`; config
  `mode=0` (off, [I]), `timeout=600` ([I] seconds)). Warnings: banner "Session will be closed in %d %s"
  (`ad.banner.disconnect_countdown`); mobile notification "Tap to extend" (`ad.mobile.connection.close.notification.msg`).
- **[O]** The viewer is told why it ended: "closed by the remote user" (`ad.dlg.closed.user_close.message`), plus
  Reconnect / New Session buttons. Status codes include `desk_rt_user_close`, `desk_rt_quit`, `desk_rt_kicked`.
- **[O]** Android controlled side: ongoing notification with Disconnect (see ANYDESK_ANDROID_RE.md §4).
- **Unknown:** what happens when the *main* window is closed, or when a front process is killed while the service runs.
  [I] Sessions live in the service/control processes, so closing the main window does not end them; the design relies on
  the accept window and tray to keep them visible. No "disconnect on window close" setting for the main window was found.

## 2. Video smoothness
- **[O]** Codecs: DeskRT (own, `desk_rt.*` modules) and libvpx 1.6.0 **VP8** encoder and decoder. No H.264, VP9, AV1,
  MediaCodec or VideoToolbox strings were found in the binaries checked (absence in strings, not proof).
- **[O]** `ad.image.target_fps=60` default. No frame-rate choice in the UI strings.
- **[O]** Quality presets, viewer menu: "Best", "Balanced", "Speed" (`ad.menu.display.imgqual.*`); settings page:
  "Best quality", "Balanced", "Best performance" (`ad.cfg.video.qual.*`). Extra: "Preserve details" (lossless) and
  "Detect connection speed" (adaptive, `ad.image.quality_adaptive=true` by default).
- **[O]** "Work mode" menu: **Efficiency / Gaming / Video** (`ad.menu.display.mode.*`). Video mode warns "Not a direct
  connection". Gaming "Activates relative mouse input and video mode" (`ad.menu.gaming_mode.tooltip`).
- **[I]** Default mode is DeskRT changed-area (delta) coding for desktop work, and video mode is the VP8 stream for
  motion. Earlier notes show hash-based change detection and XDamage (`ad.cfg.capture.x11_xdamage`: "disabling might
  result in bad performance").
- **[O]** Hardware acceleration applies to **rendering** on the viewer: Direct3D (recommended), DirectDraw, OpenGL,
  GLX, GLES1-3, EGL, a 16-bit renderer, or Disable (`ad.cfg.video.rendermode.*`). No hardware *encoder* setting.
- **[O]** Cursor: remote cursor display has three states, shown / hidden / "on movement"
  (`ad.menu.display.show_mouse_cursor.*`, default `show_remote_cursor_option=2`), plus "Follow remote cursor".
  [I] The cursor travels apart from the picture and the viewer draws its own pointer, which hides latency.
- **[O]** "Show move/size helper" draws a preview box while dragging windows, "recommended with slow internet"
  (`ad.cfg.video.tooltip.move_size_helper`). Audio has an "Exclusive audio playback" option to cut latency.
- **Unknown:** jitter buffer, frame pacing, acknowledgements or bitrate control. No readable strings.

## 3. Clipboard and files
- **[O]** Two per-session permissions: text and files, separately ("Access my device's clipboard", "... to transfer
  files": `ad.cfg.sec.perm.clipbrd`, `.clipbrd.files`). "Synchronize clipboards" / "Synchronize clipboard files"
  (`perm.frontend_clipboard[_files]`). Both default on: `ad.session.sync_clipbrd=true`, `sync_clipbrd_files=true`.
- **[O]** Files are **announced, not pushed**: "The clipboard contains files. Double-click to begin transfer"
  (`ad.status.tooltip.clipboard_files`; Android variants say use the pie menu or an "Accept Files" button).
- **[O]** File-transfer session: the controlled side copies files and presses "Accept Files" (`ad.accept.file_transfer.*`).
- **[O]** A plain text fallback types the clipboard: "Insert from clipboard" / "Transfer clipboard text as keyboard
  input" (`ad.menu.action.type_clipboard*`). Limit message: "Data too large for clipboard".
- **[O]** Drag and drop: chat drop zone "Drop your files here" (L); Android file manager drag-out with "file list has
  changed" errors and fallback "Download them directly in the AnyDesk File Manager" (`ad.file_browser.drop.msg.*`).
- **[O]** L uses `gtk_clipboard_set_with_owner`, `text/uri-list`, `x-special/gnome-copied-files`. No libfuse string.
  [I] Data is supplied on demand by the clipboard owner; how Linux gets the bytes into a paste target is unknown.
- **Unknown:** Windows delayed rendering (`IDataObject`, `FileGroupDescriptor`) - packed exe; macOS not examined.
  No desktop drag-and-drop from host to viewer window was confirmed.

## 4. Android viewer UX
- **[O]** Input modes (`ad.menu.input.touch_mode.*`, title "Touch Mode"): "Touch to touch mode", "Direct mouse mode",
  "Touchpad mode". Pie-menu names: "Use mouse emulation", "Use touchpad emulation", "Transmit gestures".
  Default `ad.input.auto_touch_to_touch_mode=true` ("use touch to touch ... when available"), `touch_mode=2` (which mode: unknown).
  [I] The current mode is shown by the pie menu's icon; not verified from resources.
- **[O]** A floating round button: "Press and hold to show pie menu. Double-tap and hold to move around"
  (`ad.tutorial.nubsi.desc`). It can hide on inactivity (`ad.cfg.video.auto_hide_nubsi`).
- **[O]** A first-run tutorial highlights Input, Screen, Menu and Close, restartable from the menu (`ad.tutorial.*`).
  The full gesture list is only on the help site (`ad.tutorial.screen_end.desc`), **not in the app**.
- **[O]** iOS gestures (I, `ad.welcome.ios.*`): swipe from the side opens the menu; long press = right click; two-finger
  swipe moves the view, pinch zooms; "tap an element twice and swipe" = drag and drop.
- **[I]** Android likely matches iOS. **Unknown:** two-finger tap and three-finger tap (no string anywhere checked).
- **[O]** Keyboard: separate "Show Keyboard", "special keyboard" and "chat keyboard" entries; setting "Enable automatic
  keyboard". Remote-Android keys Back, Home, Apps, Menu, Power, volume are in the keyboard menu (`ad.menu.keyboard.*`).
- **[O]** Sound is one toggle: "Hear remote sound" / "Mute remote sound" (`ad.menu.sound*`); `ad.audio.playback=true`.
- **[O]** Display menu: Original / Shrink / Stretch, full screen, Night mode, auto-adapt resolution, monitor picker.
- **[O]** Manifest (binary XML parsed directly): no `screenOrientation` lock on `HubActivity` or `MainActivity`.
  `HubActivity` handles orientation and size changes itself (`configChanges=0x1fb0`); `MainActivity` does not (`0x2004`)
  and supports picture-in-picture. [I] `HubActivity` is the native screen that survives rotation.

## 5. Permissions and unattended access
- **[O]** The password prompt has "Log in automatically from now on" (`ad.dlg.passwd.remember`): the client stores a
  token, not the password (`ad.cfg.sec.auto_logon.allow_token_tt`).
- **[O]** Owner controls, both on the controlled device: "Allow other devices to save login tokens for this client"
  and **"Clear all tokens"** ("All users using a password ... will have to enter it again")
  (`ad.cfg.sec.auto_logon.*`). No per-device token list or token expiry setting was found; `token_expired` exists,
  so tokens may expire ([I], lifetime unknown).
- **[O]** Changing or removing the profile password is offered (`perm.profile.change_password`, `remove_password`).
  [I] Whether that invalidates tokens is unknown.
- **[O]** Unattended Access is off until "Enable unattended access"; warnings say never enable it for banks or support,
  and advise 2FA, an access control list, and "Remove Unattended Access permissions when ... no longer needed"
  (`ad.cfg.sec.access.*`). Turning 2FA off disables unattended access (`ad.dlg.two_factor_auth_disable.description`).
  2FA can also cover saved logins (`two_factor_auth.permanent_token`).
- **[O]** Profiles (Default, Full Access, Unattended Access, File Transfer, Screen Sharing, custom...) each have a
  password, an enable switch, and per-permission "changeable in accept window" flags. Allow-list by ID/alias (`ad.cfg.sec.acl.*`).
- **[O]** A scam warning before the first accept (`ad.accept.warn.scam.*`), and a "Dismiss and report" button.

## Second look: picture, pointer, full screen (2026-12-22)
Static study only. The Windows EXE is packed and gave nothing; this is from the FreeBSD 6.1.1 build and the Android library.
- **[O]** Pointer shape, pointer position and picture are separate messages; the remote pointer is shown "on movement" by default.
- **[O]** Quality is chosen per block and refined after about 1.25 s without a change. The level adapts to the measured speed
  (tables for Best, Balanced, Speed) and starts high (7 of 9). "Preserve details" keeps full colour (4:4:4). Target 60 fps, TCP_NODELAY.
- **[O]** Full screen modes automatic, exclusive and windowed; scaling original, shrink and stretch; "Auto-adapt resolution";
  "Hide local taskbar if maximized"; "Start new sessions in full-screen mode" is off by default.
- Unknown: shortcuts, when the toolbar hides, whether borders are painted black.
- **Taken over in 3.4.0:** pointer apart from the picture, sharp once still, quality before frame rate, a high start, real full screen, stretch.

## What MyDesk should take from this
1. Make a live session impossible to miss: a session window with per-viewer **Disconnect**, closing it ends sessions
   after a confirm; tray tooltip with the count; **Quit** confirms and really ends sessions; optional screen border.
   If the UI process dies, the service should reopen the indicator or drop the session (our design choice, not
   something seen in AnyDesk).
2. Owner-side **"Remove all saved logins"**, plus (better than AnyDesk) a per-device list with last use and expiry.
3. Optional idle auto-disconnect with a countdown the user can extend.
4. Smoothness: target 60 fps, adaptive on by default, three plain presets plus a video mode; draw the cursor locally
   and send it apart from the picture; send only changed areas.
5. Clipboard: text syncs by itself; files are offered and fetched only on paste, with a separate permission.
6. Android: always show the current input mode and quality as text with a check mark; put the gesture list inside the
   app (first-run card plus menu entry); long press = right click, two fingers pan/pinch, double-tap-drag = drag.
