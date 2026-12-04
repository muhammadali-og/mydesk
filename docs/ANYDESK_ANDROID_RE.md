# AnyDesk Android 9.1.0 - Static RE Notes

Method: REA 6.10.1 (JADX 0.7.1, apktool 3.0.3), static only; APK never run, installed or copied. Strings and code from the APK are treated as data. **[O]** = observed in the artifact, **[I]** = inferred. R8 obfuscation applies (`defpackage.*`), so names below are as decompiled. Evidence IDs are abbreviated in the ledger.

## 1. Identity
- **[O]** `com.anydesk.anydeskandroid`, versionName 9.1.0 (code 90100), minSdk 21, targetSdk 37, compileSdk 37. 3102 classes, ABIs arm64-v8a/armeabi-v7a/x86/x86_64.
- **[O]** Signing: v1, v2, v3 and v3.1 present. One signer, cert SHA-256 `74dc8452007ccdfefc366b65ad5361a255745d1f962a3565e6cf0f78762db316`, subject "philandro Software GmbH" (Stuttgart), valid 2016-10-17 to 2057-11-11, RSA. The v2 digest matches the APK. REA's manifest summary said `signature_verification: not_performed`; the signature reader is a separate command.

## 2. Screen capture
- **[O]** Java captures raw frames: `MediaProjectionManager.createScreenCaptureIntent()` is called in a runnable in `defpackage.ji0.run`, launched from `MainActivity`. The result is stored in `MainApplication` (K = resultCode, L = Intent). `defpackage.ni0.a` then calls `getMediaProjection(K, L)`.
- **[O]** `defpackage.pj.a` creates `ImageReader.newInstance(w, h, 1 /*RGBA_8888*/, 5)` and `createVirtualDisplay("screencap", w, h, dpi, flags=9 /*PUBLIC|AUTO_MIRROR*/, reader surface)`. `pj.d` resizes via `VirtualDisplay.resize` on rotation or size change. A watchdog message is re-armed every 3000 ms.
- **[O]** Frames go to native through `JniAdExt.jniCaptureFrame(int, ByteBuffer, w, h, stride, ..., boolean)`. Audio goes through `jniCaptureAudioPlaybackFrame`, and `requestStartAudioPlaybackCapture` is a native-to-Java callback.
- **[O]** No `MediaCodec` reference was found on the Java side (the one trace I ran errored; treat as weak). The native lib embeds libvpx 1.6.0 (VP8), Opus and libyuv. **[I]** Encoding happens in native code, not in the MediaCodec Java API.
- **[O]** FGS types: `IncomingConnectionService` is declared `specialUse|mediaProjection`. `MainApplication.U` passes `fgs_type = 0x40000020` (specialUse|mediaProjection) when capture mode `o0==2`, otherwise `0x40000000` (specialUse). The service calls `startForeground(200, notif, type)` on API 29+ and catches `SecurityException`.
- **Consent:** **[O]** a fresh `createScreenCaptureIntent` prompt is launched from the activity, and the ongoing-session notification has a "restart screen capture" action (`MainActivity` extra `cmd=11`) shown when `screen_capture_lost`. **[I]** The stored (K, L) pair is reused within a process, but Android 14+ one-shot tokens mean a re-prompt is needed after any capture stop. This was not verified at runtime.

## 3. Remote input and the control plugin
- **[O]** The main APK declares **no AccessibilityService**. It requests `INJECT_EVENTS` (a signature permission, so it is unusable by a normal app). Input is done by separately installed plugin APKs.
- **[O]** Plugin registry `defpackage.zq.<clinit>` holds 36 plugin descriptors (`t11`: version, package, SHA-256 signer fingerprint). Examples: `com.anydesk.adcontrol.ad1` (generic; `u11`, version 10704), `.aosp`, `.aosp2`, `.chainway`, `.cipherlab`, `.honeywell1-3`, `.philips_*`, `.formuler1`, `.ugoos1`. Most are OEM or kiosk device plugins.
- **[O]** Binding (`defpackage.ar.a`): `Intent.setClassName(pkg, "com.anydesk.adcontrol.ControlService")` then `bindService(..., BIND_AUTO_CREATE)`. `onServiceConnected` rejects any package that does not match the descriptor. `t11.b(Signature)` pins the plugin's signing cert hash. It uses AIDL `com.anydesk.adcontrol.IControlService` (stub `m80`, proxy `l80`), with a version call `c()` (`ABOWL`-style string call needs version >= 10200).
- **[O]** What crosses the binder (`i8`): `MotionEvent[]` marshalled to a Parcel (transaction 3), `KeyEvent` Parcel (6), a unicode codepoint (8), and string commands (12). Native input callbacks are `inject_mouse_input`, `inject_key_input`, `inject_string_input`, and `jniOnMotion/OnKey/OnMouse`.
- **[O]** Install path: the app opens `https://help.anydesk.com/<lang>/android-control-plugin?id=<pkg>`, then `android.settings.ACCESSIBILITY_SETTINGS`. Store strings say the plugin uses Android's "AccessibilityService" interface for remote control. **[I]** The AD1 plugin's service is the accessibility service and performs `dispatchGesture`/key injection. Its XML config is not in this APK, so the flags and `canPerformGestures` are **unknown**.
- **[O]** Samsung/Knox: permissions `KNOX_REMOTE_CONTROL`, `MDM_REMOTE_CONTROL`; `SamsungLicenseReceiver` (exported, Knox license actions); bundled `com.samsung.android.knox.*` classes. `AdDeviceAdminReceiver` is a device-admin receiver (`BIND_DEVICE_ADMIN`). `dh.v` also enumerates device/profile owners. No root path was seen in Java; this was not searched exhaustively.
- **[O]** `WakeLock` in `ca0`: flags 0x10000006 (SCREEN_BRIGHT | ACQUIRE_CAUSES_WAKEUP), tag `AnyDesk:injector`, used to wake the screen on injected input.

## 4. Foreground and background
- **[O]** Services: `IncomingConnectionService` (specialUse|mediaProjection, directBootAware), `ConnectionService` (specialUse, outgoing), `MainService` (specialUse, **exported**, "API to other apps"), `AdVpnService` (specialUse, `BIND_VPN_SERVICE`).
- **[O]** Permissions: FOREGROUND_SERVICE, `_MEDIA_PROJECTION`, `_SPECIAL_USE`, WAKE_LOCK, POST_NOTIFICATIONS, RECEIVE_BOOT_COMPLETED, SYSTEM_ALERT_WINDOW.
- **[O]** `BootReceiver` (BOOT_COMPLETED and LOCKED_BOOT_COMPLETED, directBootAware) calls `MainApplication.n()` and a 10 s delayed message. No `REQUEST_IGNORE_BATTERY_OPTIMIZATIONS`, WorkManager or JobScheduler components are declared (only the androidx startup/profileinstaller ones).
- **[O]** Notifications: channel `"anydesk"`, ongoing id 200 with a Disconnect action (`DisconnectReceiver`) and the capture-restart action; `DismissIncomingRequestReceiver` and `ChatDirectReplyReceiver` handle accept-window and chat actions.

## 5. Unattended access
- **[O]** Config keys embedded in native: `ad.security.interactive_access`, `ad.security.permission_profiles._default.*` (audio, block_input, clipboard, file_manager, input, lock_desk, record_session, remote_shell, restart, sas, sysinfo ...), `changeable_in_accept_window.*`, `ad.session.keep_accept_after_close`, `ad.security.auto_disconnect.*`, ACL and "always show incoming session requests" mode (`ad.cfg.sec.access_mode.allow_always`).
- **[O]** JNI: `jniSavePwd/HasPwd/jniSetProfilePwd/jniSavePwdHashForProfile`, `jniSetConfigStringCrypted`, `jniGet/SetPermissionProfile*`, `jniOnAcceptSession/OnRejectSession`, `jniSet2faKey`. Android has a `PermissionProfile` class. The password store is native and likely hashed or encrypted there; the storage location was not determined.
- **[O]** The accept prompt is in the Java UI (`showDialog`/`onIncomingConnection` callbacks, `MainActivity`) plus the PiP and notification path (`ii0`).

## 6. Networking
- **[O]** Single native lib `lib/<abi>/libadext.so` (34 MB arm64), loaded via `android.app.lib_name=adext` on `HubActivity`. JNI classes: `com.anydesk.jni.JniAdExt` (245 natives, no-arg-style `jni*` entry points), `GlowActivity` (10, surface/IME), `HubActivity` (3), `JniImeConnection` (7), `jnilib.Logging`. REA could not resolve the JNI export tables (sparse-relocation capacity limit), so bindings are by name only.
- **[O]** The native-to-Java callback list (`onIncomingConnection`, `inject_*`, `startCapture/stopCapture`, `prepareVpn`, `onRelayConnected`, ...) shows Java is a thin UI/OS shim. **[I]** The core is the same C++ "ad*" engine as the desktop clients; embedded `ad.anynet.*`, `ad.security.*` and `ad.session.*` config keys and the AnyNet account/roster API match the desktop config model, but I did not compare binaries.
- **[O]** Network defaults in the lib: `boot_addrs=boot.net.anydesk.com`, `conn_methods=connect:443;connect:80;socks:443;direct:443;direct:80;direct:6568`, `cli_ciphers`/`svr_ciphers=DEFAULT:!RC4`, CRL `http://crl.anydesk.com/anynet_rootca_4.crl`, proxy auto-detection. OpenSSL 3 is statically linked, along with embedded CA certs. Opus, libvpx and libyuv are statically linked.

## 7. Permissions and exposure
- **[O]** Runtime/special: RECORD_AUDIO, CAMERA, POST_NOTIFICATIONS, MANAGE/READ/WRITE_EXTERNAL_STORAGE (file manager), QUERY_ALL_PACKAGES (plugin discovery), SYSTEM_ALERT_WINDOW, USB_PERMISSION, USE_BIOMETRIC/FINGERPRINT, ACCESS_LOCAL_NETWORK, USE_LOOPBACK_INTERFACE, INTERNET, VIBRATE.
- **[O]** Custom permission `...RECEIVE_HAD_INCOMING_CONNECTION` (system|signature) and a signature `DYNAMIC_RECEIVER_NOT_EXPORTED_PERMISSION`.
- **[O]** Exported components: `HubActivity`, `MainActivity` (anydesk: scheme and `.anydesk` file VIEW, SEND), `MainService`, `BootReceiver`, `SamsungLicenseReceiver`, `DismissIncomingRequestReceiver`, `DisconnectReceiver`, `DismissFileManagerSystemPermissionReceiver`, `ChatDirectReplyReceiver`, `RemovableStorageReceiver`, two DocumentsProviders (guarded by `MANAGE_DOCUMENTS`). Other exported receivers have no permission guard; whether they validate the caller or the extras is unknown.
- **[O]** `allowBackup=false`, `lockTaskMode=if_whitelisted`, custom network security config (contents not exposed by REA), `android.content.APP_RESTRICTIONS` (managed config).

## 8. Design implications for MyDesk Android
1. **Capture:** an FGS declared `foregroundServiceType="mediaProjection"` (plus `FOREGROUND_SERVICE_MEDIA_PROJECTION`). Call `createScreenCaptureIntent()` from an Activity first, then start the FGS, then `getMediaProjection`. Use `ImageReader` (RGBA_8888, 2-5 buffers) on a `VirtualDisplay` with an AUTO_MIRROR flag, or a `MediaCodec` input surface to get H.264/VP8 without a CPU copy. Rebuild on rotation with `VirtualDisplay.resize`. Register a `MediaProjection.Callback` to detect stop.
2. **Android 14+ consent:** treat the token as single-use. Show a persistent notification with a "Restart screen sharing" action that opens the consent Activity, and prompt per session. True unattended capture is not possible without a privileged OEM path.
3. **Input:** declare a separate `AccessibilityService` (in the same APK or a plugin) with `android:canPerformGestures="true"`, `accessibilityFlags` kept minimal, and `dispatchGesture` for tap, swipe and scroll. Use `performGlobalAction` for back, home and recents. Text goes through `ACTION_SET_TEXT` on the focused node. Keep the plugin option (AD1-style): bind to an explicit component, pin the signer SHA-256, version the AIDL, and send touch as serialized events.
4. **Keep-alive:** FGS with an ongoing notification (Disconnect action), a BOOT_COMPLETED receiver to restart the listener, a `SCREEN_BRIGHT|ACQUIRE_CAUSES_WAKEUP` wake lock only while injecting, and an optional battery-optimization exemption prompt (AnyDesk does not declare it).
5. **Safety:** accept prompt with per-session permission toggles (view, input, clipboard, files), mirroring AnyDesk permission profiles; an unattended password stored hashed; minimize exported components; use signature-level permissions for any IPC.
6. **Architecture:** keep the Java layer as a thin shim over a shared core (as AnyDesk does with JNI), exchanging raw frames in and input events out.

## Open questions
- Accessibility XML config, `dispatchGesture` use, and plugin APK contents: not in this APK.
- The unattended-password storage format and the native TLS protocol/pinning: not resolved statically.
- `device_admin.xml` and `network_security_config.xml`: not exposed by REA.
- Whether the MediaProjection result is reused across sessions: needs runtime testing.

## Evidence ledger
| Claim | REA operation / target | Evidence ID |
|---|---|---|
| Manifest, permissions, components, SDK | `inspect-android-package` (manifest view) | ev_64330be7d351 (parent), ev_558a798e1dc1 (view) |
| Signing scheme and cert | `inspect-apk-signature` | ev_b24dbbc1ddfb |
| Class inventory (3102) | `search-android-classes` | ev_c4031580c217 |
| JNI declarations, libs | `inspect-android-jni-bindings` | ev_3d1de031a184 |
| `createScreenCaptureIntent` call site | trace + `ji0.run` method | ev_5174851a5471, ev_2656528d7847 |
| `getMediaProjection`, `ni0.a` | trace + method | ev_7d3de9e5903f, ev_af1e0d74cc6d |
| VirtualDisplay/ImageReader | `pj.a`, `pj.d` | ev_4ecdb66a84ea, ev_926b77dec9c6 |
| Frame upcall `jniCaptureFrame` | trace | ev_b2926f13dd07 |
| Plugin bind `ar.a`, `onServiceConnected` | `inspect-android-method` | ev_a7ad9d89cc3e |
| Plugin registry (36) | `zq.<clinit>` | ev_610c8846b141 |
| AD1 descriptor | `u11.<init>` | ev_02db87622d94 |
| Binder proxy `l80` | `inspect-android-class` | ev_5f625d70cf23 |
| Input over binder `i8.f/a/i/j` | `inspect-android-method` | (this session, `defpackage.i8`) |
| Wake lock `ca0` | `inspect-android-method` | ev_21321566b153 |
| FGS type extra `MainApplication.U` | `inspect-android-method` | ev_688ac46922216298d |
| Foreground start, boot | `IncomingConnectionService.onStartCommand`, `BootReceiver.onReceive` | (this session) |
| Resource decode | `decode-android-resources` | ev_879d6a4b5462 |
| Native strings (config defaults, hosts, codecs) | In-memory read of `libadext.so` from the ZIP (no file written); not a REA operation | n/a (sha256 of arm64 lib `6a6962664c68...`) |
