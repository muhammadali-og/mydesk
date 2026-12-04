# Phase 3 plan: native apps (Windows + Android), still free and serverless

Protocol is unchanged: PROTOCOL_P2P.md (public MQTT brokers + WebRTC), MDP E2E (PROTOCOL_V2.md §B), 10-digit derived IDs, the same security rules. Every app speaks it, so any device can control any other.

## Key decisions (and why)

| Decision | Choice | Reason |
|---|---|---|
| One UI everywhere | `clientweb/` becomes **the** app UI (viewer + "this device" host panels), with a pluggable **HostBridge** | One codebase for browser, Windows and Android. The browser (GitHub Pages) simply has no bridge, so it's client-only |
| Windows shell | **Wails v2** (Go + WebView2, no CGO) wrapping the existing Go host | Same language/stack. WebView2 supports WebRTC and WebCrypto. Wails' asset server can use our own `http.Handler` in-process |
| Windows tray | own Win32 `Shell_NotifyIconW` code (no library) | Wails v2 has no tray; avoids message-loop conflicts and dependencies |
| Installer | **Inno Setup 6** (`installer/mydesk.iss`) | Free, small. Supports options for autostart, service mode and firewall rule |
| Android host engine | **native Kotlin** (OkHttp WebSocket MQTT, `stream-webrtc-android`, JCA crypto) | Must run in a foreground service while other apps are on screen; a WebView would be throttled in the background. gomobile+pion has known `net.Interfaces` breakage on Android 11+ |
| Android viewer + UI | WebView with the bundled `clientweb` via `WebViewAssetLoader` (`https://appassets.androidplatform.net`, a secure context) plus a JS bridge | Reuses the web app 1:1; Capacitor not needed |
| Android unattended | One **MediaProjection** consent when the user taps "Start sharing"; the projection stays alive while the foreground service runs. Input via **AccessibilityService** | Android 10+/14+ require user consent per projection token, so this is the only legal unattended approach (AnyDesk does the same) |
| Android files | not in v1 (`perm.files=false`) | Scoped storage; chat, clipboard and input matter more |

## Work packages

| # | Package | Owner (CLAUDE.md routing) |
|---|---|---|
| RE-1 | AnyDesk Android APK via REA (jadx/apktool): `docs/ANYDESK_ANDROID_RE.md` | Sonnet agent |
| RE-2 | AnyDesk Windows UI/tray/installer/autostart/service via runtime probe + strings: `docs/ANYDESK_WINDOWS_APP_RE.md` | Sonnet agent |
| UI | Unified UI in `clientweb/` + HostBridge (desktop HTTP and Android JS-interface implementations), designed with the **hallmark** skill | Sonnet agent |
| WIN | Wails window, tray, autostart, single instance, installer, build | Sonnet agent; Opus integrates and reviews |
| AND-core | Kotlin protocol core (MQTT, MDP, P2P host, framing, session, auth/lockout) + JVM tests against Go vectors | Sonnet agent |
| AND-app | Android app: Gradle project, foreground service, MediaProjection capture + encoder, AccessibilityService input, WebView + bridge, notifications/accept, permissions | Sonnet agent |
| SEC | Security review of all new code, then fixes | Opus design / Sonnet reviewer |
| E2E | phone→PC, PC→phone, PC→PC, mobile data; README; commit + push | Opus |

## HostBridge (JS) — the contract between the UI and a local host
```
window.MyDeskHost = {
  kind: 'desktop' | 'android',
  getState(): Promise<State>,            // schema = host/localui.go handleState JSON, plus `platform` extras below
  getChat(since): Promise<{messages}>,
  sendChat(sid, text), setPassword(pw), saveSettings(obj), respond(rid, action),   // action: accept|view|reject
  setPerm(sid, perm), disconnect(sid),
  // optional (android): requestCapture(), openAccessibilitySettings(), setHosting(on), requestBatteryExemption()
  // optional (desktop): setAutostart(on)
}
```
* **Desktop** (`hostbridge-desktop.js`): `fetch('/ui/api/...')` on the same origin. Inside Wails the Go side injects the per-run UI token, so pages can't reach it.
* **Android** (`hostbridge-android.js`): wraps `window.MyDeskAndroid` (`@JavascriptInterface`, JSON strings in and out). Events come back through `window.__mydeskHostEvent(json)`.
* Android `State` extras: `platform: {capture: bool, accessibility: bool, hosting: bool, batteryExempt: bool}`. Desktop extras: `platform: {autostart: bool, service: bool}`.

## Android core ↔ platform interfaces (Kotlin, package `com.mydesk.core`)
`AND-core` defines these and stays pure JVM (unit-testable). `AND-app` implements them.
```kotlin
interface RtcFactory {                                   // AND-app: org.webrtc
  fun answer(offerSdp: String, ice: List<IceServer>, events: RtcEvents): RtcSession
}
interface RtcSession { val answerSdp: String /* after gathering, ≤4 s */; fun close() }
interface RtcEvents { fun onChannelOpen(ch: DataChannelLike); fun onClosed() }
interface DataChannelLike {                              // raw DC messages; framing lives in core
  fun send(msg: ByteArray): Boolean; val bufferedAmount: Long; val remoteIp: String?
  var onMessage: ((ByteArray) -> Unit)?; var onClose: (() -> Unit)?; fun close()
}
interface ScreenSource { val width: Int; val height: Int; fun frame(): ScreenFrame? }   // RGBA or ARGB, latest frame
class ScreenFrame(val w: Int, val h: Int, val rowStride: Int, val pixelStride: Int, val buf: java.nio.ByteBuffer)
interface JpegEncoder { fun encode(frame: ScreenFrame, x: Int, y: Int, w: Int, h: Int, quality: Int): ByteArray }
interface InputSink {                                    // AND-app: AccessibilityService
  fun pointer(x: Float, y: Float, action: String /* move|down|up|click|dblclick|rightclick */)
  fun scroll(dx: Float, dy: Float); fun text(s: String); fun key(name: String) /* Back, Home, Recents, Enter, Backspace, ... */
  fun available(): Boolean
}
interface HostUi { fun askUser(name: String, ip: String, answer: (String) -> Unit); fun changed(); fun log(s: String) }
interface Store { fun get(k: String): String?; fun put(k: String, v: String?) }     // SharedPreferences
```
`MyDeskHost(core)` exposes `start()/stop()`, `state(): JSONObject` (same schema as desktop), `respond(rid, action)`, `setPassword`, `sessions`, `chat`.

## Test plan
1. Kotlin core JVM tests reproduce the Go test vectors (`docs/test-vectors.json`): deriveID, transcript hash, signature verification, HKDF keys, AES-GCM records, password proof, DC framing.
2. The Go P2P client (`p2p_client.go`) connects to the phone through the real public brokers (PC→phone). It checks auth, frames and input.
3. The Android viewer (WebView) connects to the Windows app (phone→PC).
4. The Windows app connects to the Windows app (PC→PC), and to the phone through the web app.
5. Repeat test 3 with the phone on mobile data (Wi-Fi off).
6. Security review of the new code, fixes, rerun the tests. Then README, commit and push.
