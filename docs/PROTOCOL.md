# MyDesk protocol (v1)

All endpoints are served by `mydesk.exe` from one origin. The web app lives at `/`.

## HTTP API

Every `POST` must send the header `X-MyDesk: 1` (CSRF guard). Responses are JSON, and errors look like `{"error":"message"}`.

| Method | Path | Body / query | Response |
|---|---|---|---|
| GET | `/api/me` | – | `200 {"ok":true,"host":"PC-NAME","user":"name","os":"windows/amd64","version":"1.0.0"}` or `401` |
| POST | `/api/login` | `{"password":"..."}` | `200 {"ok":true}` + sets `mydesk_session` cookie (HttpOnly). `401` = wrong password, `429 {"error":..,"retry_after":sec}` = locked out |
| POST | `/api/logout` | – | `200 {"ok":true}` |
| GET | `/api/files?path=` | `path` empty → drive list | `{"path":"C:\\Users","parent":"C:\\","entries":[{"name":"x","dir":true,"size":0,"mtime":1700000000}]}` (dirs first, then by name). For the drive list: `path:""`, `parent:null`, entries are drives like `C:\` with `dir:true`. |
| GET | `/api/download?path=` | full file path | file bytes, `Content-Disposition: attachment` |
| POST | `/api/upload?dir=` | `multipart/form-data`, field `file` (repeatable) | `{"ok":true,"saved":["C:\\dir\\a.jpg"]}` (an existing name gets a ` (1)` suffix) |

A `401` on any `/api/*` means the session expired, so show the login screen.

## WebSocket `/ws`

This needs the session cookie. Connect with `new WebSocket((location.protocol==='https:'?'wss://':'ws://')+location.host+'/ws')`, then set `ws.binaryType='arraybuffer'`.

### Server → client, text (JSON)

```json
{"t":"hello","host":"PC","monitors":[{"i":0,"x":0,"y":0,"w":1920,"h":1080,"primary":true}],
 "monitor":0,"w":1920,"h":1080,"quality":60,"fps":15,"scale":1.0}
```
`w`/`h` = **stream** size in pixels (already scaled). The server re-sends `hello` after any `mon` or `cfg` change, so the client must resize its canvas then.

```json
{"t":"clip","text":"..."}          // reply to clipget
{"t":"status","msg":"secure desktop active - screen unavailable"}  // capture paused (empty msg = resumed)
{"t":"error","msg":"..."}
```

### Server → client, binary (frame), little-endian

```
offset size
0      u8   type = 1
1      u8   flags   (bit0 = keyframe: full screen)
2      u32  seq
6      u16  streamW
8      u16  streamH
10     u16  count   (number of rects)
12     rects[count]:
         u16 x, u16 y, u16 w, u16 h, u32 len, then len bytes JPEG
```
The client decodes each JPEG (`createImageBitmap(new Blob([bytes],{type:'image/jpeg'}))`) and draws it at `(x,y)` on a canvas of size `streamW×streamH`. **After it has drawn all rects of a frame, it must send `{"t":"ack","seq":seq}`**, because the server keeps at most 2 unacked frames in flight. The mouse cursor is already drawn into the image.

### Client → server, text (JSON)

Coordinates are **normalized floats 0..1** relative to the current monitor.

| msg | meaning |
|---|---|
| `{"t":"ack","seq":n}` | frame drawn |
| `{"t":"mm","x":0.5,"y":0.5}` | move mouse |
| `{"t":"md","b":0}` / `{"t":"mu","b":0}` | button down/up — b: 0 left, 1 middle, 2 right, 3 back, 4 forward (at current position; 3 and 4 only when `hello` has `"sidebuttons": true`, older hosts press the left button). `md` and `click` may carry `"new": true`: a click of its own, not the second half of a double-click; the host then keeps it apart from the one before, however close together they arrive |
| `{"t":"nop"}` | nothing; hosts ignore it. The viewer sends six of them within 90 ms after each press, release and key: a lost message is sent again as soon as three later ones arrive, otherwise only after 0.4 s or more, and so long the button would stay pressed |
| `{"t":"click","b":0,"x":0.5,"y":0.5,"n":1}` | move + click n times (n=2 for double-click) |
| `{"t":"wh","dy":-120,"dx":0}` | wheel; positive dy = scroll **down** content (server inverts to Windows sign), units of 120 = one notch |
| `{"t":"text","s":"hello"}` | type unicode text |
| `{"t":"key","k":"Enter"}` | press+release one key |
| `{"t":"kd","k":"Shift"}` / `{"t":"ku","k":"Shift"}` | key down / up. `kd` may carry `"ch"`: the character typed, when it isn't `k` (capitals, Caps Lock) |
| `{"t":"combo","k":["Control","c"]}` | press keys in order, release in reverse. A phone knows only Control with `a`, `c`, `x` or `v`, for the text field that has the focus there |
| `{"t":"mon","i":1}` | switch monitor |
| `{"t":"cfg","quality":60,"fps":15,"scale":0.75}` | stream settings (any subset). quality 10..95, fps 1..30 (1..60 on a session with a video track), scale 0.25..1 |
| `{"t":"refresh"}` | force keyframe |
| `{"t":"clipget"}` | ask for PC clipboard → server replies `clip` |
| `{"t":"clipset","text":"..."}` | set PC clipboard |
| `{"t":"privacy","on":true}` | privacy mode (Windows, when `hello` has `"privacy": true`): the PC's own monitors show black and its own keyboard and mouse are blocked, while the session still sees and controls the desktop. The host answers `{"t":"privacy","on":bool}` with the real state. It ends with the session or when input is no longer permitted, and needs Windows 10 2004+. Ctrl+Alt+Del always reaches the PC |
| `{"t":"action","a":"lock"}` | actions: `lock` (lock PC), `taskmgr` (Ctrl+Shift+Esc), `desktop` (Win+D), `cad` (Ctrl+Alt+Del, service mode), `restart` (restart Windows after a 5 s notice; only when `hello` has `"restart": true`, i.e. service mode, which comes back at boot before anyone signs in). Actions need the input permission. Without administrator access (PROTOCOL_V2 "Administrator access") `cad` works only at the sign-in or lock screen |
| `{"t":"askadmin"}` | ask the person at the PC for administrator access (when `hello` has `"admin": true` or `"elevate": true`). Needs the input permission |

Key names follow DOM `KeyboardEvent.key`: `Enter, Backspace, Tab, Escape, Delete, Insert, Home, End, PageUp, PageDown, ArrowUp/Down/Left/Right, F1..F24, Shift, Control, Alt, Meta (Win key), CapsLock, PrintScreen, ContextMenu, " "` (space), and any single character `a`–`z`, `0`–`9`, and punctuation. A phone (`hello` with `"touch": true`) also knows `Back, Home, Recents, Notifications, QuickSettings, PowerDialog` as `key`.
