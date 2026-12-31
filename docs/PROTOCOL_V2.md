# MyDesk v2 wire protocols

Encoding rules: base64 means **standard base64 with padding** (`btoa` / Go `base64.StdEncoding`). IDs are 9-digit decimal strings with no leading zero. All JSON is UTF-8.

---------------------------------------------------------------------------
## A. Server (mydesk-server)

### A1. `GET /api/info`
→ `{"name":"mydesk-server","version":"2.0.0","needKey":true|false}`

### A2. Host control channel: WebSocket `GET /host`
Text JSON messages only.
```
H→S {"t":"register","pub":"<b64 SPKI DER, ECDSA P-256>","name":"PC-NAME","key":"<server key or ''>","ver":"2.0.0"}
S→H {"t":"challenge","nonce":"<b64 32 bytes>"}
H→S {"t":"prove","sig":"<b64 64-byte r||s>"}      ECDSA-P256-SHA256 over bytes("mydesk-register-v1") || nonce
S→H {"t":"registered","id":"123456789"}
S→H {"t":"error","msg":"..."}                       then the server closes
```
* The same public key always gets the same ID. A new key gets a new random unused ID (100000000–999999999). The server persists `{id,pub,name,created,lastSeen}`.
* If the server was started with `-key`, `register.key` must match (constant-time compare). Otherwise it errors with `"invalid server key"`.
* If the same ID registers again while online, the old socket is closed and the new one wins.
* Keepalive: the server sends `{"t":"ping"}` every 25 s and the host answers `{"t":"pong"}`. The server drops a host that sends nothing for 70 s, and the host reconnects with backoff (1 s → 30 s).
* Connection request: `S→H {"t":"incoming","sid":"<22-char base64url, no padding, 16 random bytes>","from":{"ip":"1.2.3.4","name":"Ali's phone"}}`. The host then opens `/relay?sid=…&role=host`. A host that is busy or refusing may simply ignore it.
* Name: up to 64 chars, control characters stripped.

### A3. `POST /api/connect`
Request `{"id":"123456789","name":"Ali's phone"}`.
* `200 {"sid":"…","pub":"<host SPKI b64>","name":"PC-NAME"}`. The server has already sent `incoming` to the host.
* `404 {"error":"Device is offline or unknown"}`, `400 {"error":…}`, `429 {"error":…,"retry_after":sec}`. Limit is 30 requests/min per client IP.
* The pending sid expires after 30 s if the two sides don't pair.

### A4. `POST /api/presence`
Request `{"ids":["123456789",…]}` (max 200) → `{"online":{"123456789":true,"987654321":false}}`. Limit 60/min per IP.

CORS: `/api/*` sends `Access-Control-Allow-Origin: *`, `Access-Control-Allow-Methods: POST, GET, OPTIONS`, `Access-Control-Allow-Headers: Content-Type`, and answers `OPTIONS` with 204. No cookies are used anywhere on the server.

### A5. Relay: WebSocket `GET /relay?sid=<sid>&role=host|client`
* Each role can attach once per sid. The server waits up to 30 s for the other side, then pairs them.
* **Binary messages are relayed verbatim**, one message in becomes one message out, in order, both directions. Max message 8 MiB.
* **Text messages on the relay are server control only** and are never forwarded:
  * `S→both {"t":"paired"}` when both sides are connected.
  * `S→x {"t":"error","msg":"…"}` then close, for an unknown or expired sid, a duplicate role, or a peer timeout.
* When either side closes, the server closes the other.

Client IP: the server uses `CF-Connecting-IP` / `X-Forwarded-For` only when the TCP peer is loopback (local reverse proxy or tunnel). Otherwise it uses the TCP peer address.

---------------------------------------------------------------------------
## B. MDP v1 — end-to-end channel inside the relay

Every relay **binary** message is one MDP record. Byte 0 is the record kind.

| kind | name | body |
|---|---|---|
| 0x01 | HELLO_C | UTF-8 JSON (client → host) |
| 0x02 | HELLO_H | UTF-8 JSON (host → client) |
| 0x10 | SEALED | bytes 1..8 = u64 counter **big-endian**; bytes 9.. = AES-256-GCM ciphertext+tag |

### B1. Handshake
1. The client waits for `{"t":"paired"}`, then sends
   `HELLO_C {"v":1,"eph":"<b64 65-byte uncompressed P-256 point>","nonce":"<b64 32 bytes>","name":"Ali's phone"}`
2. The host replies
   `HELLO_H {"v":1,"eph":"<b64 65B>","nonce":"<b64 32B>","pub":"<b64 SPKI DER>","name":"PC","id":"123456789","sig":"<b64 64B r||s>","auth":{"password":true,"interactive":true,"salt":"<b64>","iter":210000}}`
   * `auth.password`: the host has an unattended password (salt/iter are its PBKDF2 params).
   * `auth.interactive`: someone at the PC can accept a request.
3. Transcript hash:
   `TH = SHA-256( ascii("MDP1") || eph_c(65) || eph_h(65) || nonce_c(32) || nonce_h(32) || SHA-256(pub_spki_der) )`
4. Host signature: `sig = ECDSA-P256-SHA256(host_key, TH)`. This is the standard ECDSA-with-SHA-256 over the 32 bytes of TH (WebCrypto `verify({name:"ECDSA",hash:"SHA-256"}, key, sig, TH)`). Encoded as raw `r||s`, 32 bytes each.
5. The client **must** verify:
   * (a) `pub` equals the `pub` returned by `/api/connect`;
   * (b) if the address book has a pinned key for this ID, it must match, otherwise abort with a key-changed warning;
   * (c) the signature is valid.
6. Keys:
   * `shared = ECDH(eph_priv, peer_eph_pub)`, the 32-byte X coordinate.
   * `okm = HKDF-SHA256(ikm=shared, salt=TH, info=ascii("MDP1 keys"), L=64)`.
   * `k_c2h = okm[0:32]`, `k_h2c = okm[32:64]`.

### B2. Sealed records
* Each direction has its own key and a counter starting at **0**, incremented by 1 per record.
* `nonce = 00 00 00 00 || counter(8 bytes BE)` and `AAD = record bytes 0..8` (kind byte plus counter).
* The receiver rejects any counter ≠ expected and closes the channel.
* The plaintext's first byte is the inner type:

| inner | payload |
|---|---|
| 0x01 | UTF-8 JSON message |
| 0x02 | screen frame (binary format of PROTOCOL.md, starting with its own type byte 1) |
| 0x03 | file chunk: u32 rid (LE) + data (≤ 256 KiB) |

### B3. Authentication (first sealed messages)
```
C→H {"t":"auth","mode":"password","proof":"<b64 32B>"}
       proof = HMAC-SHA256( key = PBKDF2-SHA256(password, salt, iter, 32 bytes), data = ascii("MDP1 auth") || TH )
C→H {"t":"auth","mode":"interactive"}           -> the host shows an Accept dialog (30 s timeout)
H→C {"t":"auth_ok","perm":{"input":true,"clipboard":true,"files":true},"id":"123456789","host":"PC"}
H→C {"t":"auth_fail","reason":"wrong_password"|"rejected"|"locked"|"unavailable","retry_after":0}   then close
```
* Lockout: 5 failures per client IP (from the server's `incoming.from.ip`) → 5 min, doubling to 1 h, plus 1 s per failure.
* "View only" acceptance gives `input:false,clipboard:false,files:false`.
* `perm.admin` (3.7): administrator access, see B4b. Missing = no.

### B3a. Session resume (auto-reconnect after a network drop)
Lets a viewer whose connection dropped (Wi-Fi ↔ mobile data, sleep, a short outage) get its session back without a new password or another Accept.
```
hello.auth  {"password":…,"interactive":…,"resume":true}   host supports resume (omitted/false = no)
H→C auth_ok {…,"resume":"<b64 32 random bytes>"}             a fresh ticket on every auth_ok
C→H         {"t":"auth","mode":"resume","ticket":"<b64>"}    over a NEW connection and handshake
H→C         auth_ok (with a new ticket)  or  auth_fail {"reason":"resume_failed"} then close
```
**Host rules:**
* **Storing tickets.** The ticket is 32 bytes from a CSPRNG. The host keeps only `SHA-256(ticket)` in memory, never on disk, mapped to the session the ticket was issued for. The map is capped at 32 entries; when it is full, the oldest entry is dropped.
* **When a ticket is valid:**
  * while its session is still running, because the host may not have noticed the drop yet;
  * for **120 s** after the session ends **abnormally** (transport error or timeout).
* **When a ticket is revoked at once:**
  * the client sends `bye`;
  * the host user disconnects the session;
  * hosting is switched off or the host shuts down;
  * the password is set or cleared, or interactive mode is switched on or off. In any of these cases all tickets are cleared.
* **Single use.** A successful resume deletes the ticket. If the old session is still running, the host stops it, with no `bye`. The resumed session gets the old session's **current** permissions (after any reduction by the host user), never more.
* **Grant (lineage).** A successful password or interactive auth creates a *grant*. Every ticket and session resumed from it carries the same grant. The grant fixes:
  * the **name** the host user approved. A resumed session shows that name, never the one in the new hello.
  * at most **3 resumes per minute**. A further attempt gets `resume_failed`.
* **Host-user Disconnect revokes the whole grant,** under the store lock and *before* the `bye` is sent (with a short send timeout). A revoked grant can't be redeemed. A resume that is already in flight re-checks the grant under the lock just before its session starts, and aborts if it was revoked.
* **Redeeming supersedes the old session,** in this order:
  1. Freeze its permissions; any later permission change on it fails.
  2. Take those frozen permissions.
  3. Stop it before `auth_ok` is sent.
* **A ticket is bound to its session before it leaves the host.** A redeemed or unknown link can never start or keep a second session.
* **Tickets issued after a change don't survive it.** Clearing the tickets bumps a store *epoch*. An auth whose handshake began under an older epoch gets no ticket: `auth_ok` without `resume`.
* **Expiry uses a monotonic clock.**
* **Logging.** Failed resumes are logged at most once per minute per address.
* **Failure.** An unknown, expired or malformed ticket gets `auth_fail {"reason":"resume_failed"}`. It does not count towards the password lockout, because 256-bit tickets can't be guessed, but it is logged.
* **History.** The resumed session is recorded in history like any other.
* **Not offered** where the session is forwarded to another process (Windows service mode).
* **Android hosts in connect-capture mode** keep the screen projection alive while a resumable ticket from an abnormally ended session is still valid, so the user doesn't have to tap "Start now" again.
  * Only a **resume** may use that kept-alive projection. If the first session after the gap is a new (non-resume) auth, capture stops and consent is asked again.
  * Once the last such ticket expires, capture stops.
  * A single timer handles expiry (no thread per drop).

**Client rules:**
* **Keeping the ticket.** Keep it in memory only, never in storage. Replace it on every `auth_ok`.
* **When to reconnect.** Only when the channel closes unexpectedly in the session phase, the hello advertised `resume`, and there is a ticket. A `bye`, or the user ending the session, never reconnects.
* **How to reconnect.** Retry with backoff of 1, 2, 4, 8 and then 8 s, for 90 s in total. On each attempt the host key must match the pinned one. A changed key stops the retries and shows the key warning. Retry at once on the browser's `online` event.
* **What the user sees.** The last frame stays on screen under a "Reconnecting…" banner with a Cancel button. On `resume_failed` or a timeout, go home with "Connection lost" and the Reconnect button (the normal sign-in flow).

### B3b. Trusted devices (connect without approval)
Lets a viewer that the host user trusted connect later with **no Accept and no password**. Example: your phone connects to your PC at home that someone else just switched on. Trust is bound to a key that never leaves the viewer device, is granted only by the host user, expires, and can be revoked at any time.

**Device key (viewer side).**
* One ECDSA P-256 key pair **per host ID**, so hosts can't track a viewer across hosts.
* Generated with WebCrypto as **non-extractable** and stored in IndexedDB (`mydesk-device` database, `keys` store, key = host ID). The Windows app and the Android app run the same web UI in a WebView, so this works the same everywhere.
* `dpub` = base64 SPKI DER of the public key.
* `device_id` = `deriveID(dpub)`, the same function as host IDs. It is shown to the host user to recognise the device.
* Losing browser data loses the key. The device then simply has to be trusted again.
* **Origin.** Non-extractable stops export, not use: any script running on the same web origin can sign with the key. The hosted web client is on `https://muhammadali-og.github.io`, an origin shared by every GitHub Pages site of that account. **No other Pages site may be published on that account** (checked 2026-12-06: `mydesk` is the only one). A dedicated origin (its own account or domain) would remove this constraint. The Windows and Android apps use their own origins.
* **`device_id` is about 33 bits.** It helps the host user recognise a device; it is not proof. An attacker could grind a key with the same ID at real cost. A longer fingerprint in the UI is a possible later improvement.

**Proof.** `dsig = ECDSA-P256-SHA256(device_key, ascii("MDP1 device") || TH)`, raw `r||s`, 64 bytes, base64.
* It is bound to this handshake's TH, so it can't be replayed on another connection, and a relay or broker can't use it.
* The domain prefix keeps it apart from every other MDP signature and HMAC.

**Hello.**
* `hello.auth.device: true`: the host accepts device proofs. It is advertised whenever the host implements this section, even with "Allow trusted devices" switched off.
* `hello.auth.remember: true`: password sign-ins may ask to be remembered (see below).

**Messages.**
```
C→H {"t":"auth","mode":"device","dpub":"<b64>","dsig":"<b64>"}               trusted device: no prompt
C→H {"t":"auth","mode":"password","proof":"…","dpub":"…","dsig":"…","remember":true}
C→H {"t":"auth","mode":"interactive","dpub":"…","dsig":"…"}
H→C auth_ok {…,"trusted":{"until":<unix s>|0}}   present only if this device is trusted now (0 = no expiry)
H→C auth_fail {"reason":"not_trusted"}            then close (unknown, expired or revoked key, trust switched off)
H→C auth_fail {"reason":"bad_device"}             then close (dpub/dsig present but malformed or invalid)
H→C {"t":"trusted","until":<unix s>|0|-1}         in a session: trust granted (≥0) or removed (-1) by the host user
```
* `dpub`/`dsig` are optional on password and interactive auth. A client sends them whenever `hello.auth.device` is true. A host that gets them verifies them first: invalid means `bad_device`. Valid means the host knows a **verified** `device_id` for this session and the request.
* `remember` is honoured only on a successful password auth with a valid device proof, when the host's "remember" setting is on.

**Host trust store** (persisted with the config; the machine config in service mode):
```
{"pub":"<b64 SPKI>","id":"<device_id>","name":"<what the device calls itself>","perm":{"input":…,"clipboard":…,"files":…},
 "added":<unix s>,"until":<unix s>|0,"last_used":<unix s>,"via":"interactive"|"password"|"session","no_admin":true}
```
`name`: the one of the last sign-in. The device proves its key, so a new name in its hello replaces the stored one; a **resumed** session keeps the name that was approved (a ticket proves no key).
`no_admin`: trusted without administrator access (B4b). Missing, as in every entry before 3.7, means the device has it, as it had then. It is not part of the stored `perm`.
**Host rules:**
* **Granting trust** needs a verified device proof in the request or session, and can only happen in one of three ways:
  1. **Accept dialog.** The host user picks a duration: *Don't trust* (the default), 1 day, 7 days, 30 days or Always. *Always* asks for a second confirmation. Stored permissions = what was granted (Accept = full, View only = none).
  2. **Session card.** "Trust this device" on a running session. Stored permissions = the session's current permissions. **`via` follows the session's lineage** (kept in the resume grant): a session that began with a password sign-in, or with a device sign-in whose entry is `via:"password"`, or a resume of either, is stored as `via:"password"`; anything else is `via:"session"`. Re-trusting a `via:"password"` entry keeps `"password"`. Otherwise someone with a leaked password could trust their own session from the host's window and survive the password change. A password-lineage session can't grant trust at all once the password has changed since it signed in ("The password changed since this viewer signed in").
  3. **Password + `remember`.** Allowed only if the host setting "Devices that sign in with the password may remember themselves" is on (default **off**: a leaked password alone should not mint lasting access). Duration = the host setting `remember_days` (default 30; one of 7, 30, 90, or 0 = no expiry). Stored permissions = full. `via:"password"`.
* **Durations.** Allowed values are 1, 7, 30 and 90 days, or no expiry. Anything else is rejected.
* **Re-trusting the same key** replaces the entry (new duration, new permissions).
* **Device auth.** The device is accepted if its `dpub` is in the store, the trust has not expired, the signature verifies and "Allow trusted devices" is on. Then:
  * `auth_ok` with the stored permissions, intersected with host-wide limits (view-only, no-files);
  * the stored **name** (never the new hello's name);
  * `last_used` is updated;
  * a history entry with mode `"trusted"`.
  * Otherwise `not_trusted`. That is not a password-lockout strike, because keys can't be guessed, but failures are logged at most once per minute per address.
* **Expiry** uses the wall clock (it must survive restarts). Expired entries are dropped on load and on lookup.
* **Revoking.**
  * Remove one device, or "Remove all", from Settings → Trusted devices. "Remove trust" is also on the card of a running trusted session.
  * Revoking sends `{"t":"trusted","until":-1}` to that device's live sessions. It does **not** disconnect them; the host user can do that. It **does** revoke the resume grants of sessions that began with a device sign-in by that key, so a dropped session can't come back through a resume ticket. "Remove all" and switching the feature off revoke every device-sign-in grant. A resume of a device-sign-in grant is also refused when trust is off or its entry is gone or expired.
  * **The host user's Disconnect also removes trust** for that session's device (any `via`), in the same action, and the UI says so in its confirmation. Someone at the computer who ends a session must not leave that device able to come back unasked. A viewer's own disconnect (`bye`) does not untrust.
  * Setting, changing or clearing the unattended password removes every entry with `via:"password"`. A remember grant that races a password change is refused (the host checks that the password did not change between the check and the grant).
  * Switching "Allow trusted devices" off keeps the list, but nothing counts as trusted: device auth gets `not_trusted`, sessions lose `trusted_until`, live trusted sessions are told `until:-1`, and grants fail with "Trusted devices are switched off in Settings". Remove and Remove all still work. Switching on again tells live sessions their stored expiry.
* **Lookup** compares the full SPKI, never only the 16-hex `key`.
* **Cost limits.** `device_id` derivation (100k PBKDF2) runs lazily: device auth uses the stored ID of the matched entry; interactive derives it only after the ask rate limit; password only after the password succeeded.
* **Service mode** (Windows; see "Trusted devices in service mode" below).

**Trusted devices in service mode (Windows).** Why it matters: with a Windows password, only the service can be reached after a reboot (sign-in screen, lock screen). The rule there is that **only the person physically at the PC, or an administrator, can grant access**. The control window runs as the signed-in user, and any program of that user could call its API, so it can reduce access but never grant it.
* **Store:** `trusted` and the trust settings live in the **machine config** (SYSTEM + Administrators only). `importUserConfig` still drops user-mode trust: trust granted to a user-mode app must not silently become access to the sign-in screen.
* **Hello and sign-in:** the service advertises `auth.device` (and `auth.remember` when an admin allowed it) and runs device auth itself, exactly as in user mode (lookup, expiry, `last_used`, history `"trusted"`). Resume stays off in service mode.
* **Granting, way 1: the SYSTEM prompt.** For an interactive request with a verified device while trust is on, the helper's prompt becomes a task dialog, shown on a **private prompt desktop** (see below):
  * Instruction: "<name> wants to connect to this PC". Content: the address, if any, and "Device ID 1 300 016 715".
  * Radio buttons: *Don't trust* (default), *Trust for 1 day*, *7 days*, *30 days*, *Always*.
  * Buttons: *Allow full control*, *View only*, *Reject*. It closes as *Reject* after the approval timeout, with a countdown.
  * Footer: "A trusted device connects later without anyone accepting, even at the sign-in screen. Only trust your own devices."
  * *Always* asks a second Yes/No confirmation (default No).
  * A box to tick, off at first: *Also give administrator access (Windows' own prompts, programs run as administrator)*. It counts only together with *Allow full control*.
  * Without a verified device, or with trust off, the same prompt comes without the trust choice. If its private desktop can't be shown (sign-in or lock screen), it is shown without one, and offers neither trust nor administrator access.
  * No button works in the first second, and the buttons have no letter shortcuts: someone who is typing when a prompt appears must not answer it. The last button (Reject, Deny) is the default one. The same dialog (and private desktop) is used in user mode whenever the native prompt is shown (the web UI is hidden).
  * **Private prompt desktop**, like UAC's secure desktop. A window on the user's desktop is not safe: the helper injects the remote viewer's input as SYSTEM on the input desktop, so the viewer could click its own trust prompt, and UIPI is no boundary against the user's programs covering it with a click-through window. So the dialog (and the *Always* confirmation) runs on a new desktop `MyDeskPrompt-<random>` whose DACL admits only the creating account (SYSTEM for the helper). The screen switches to it and always switches back to the previous input desktop (also on errors, and from a watchdog after the timeout); then it is destroyed. It is only done while the input desktop is the user's `Default`; on the sign-in or lock screen trust is not offered (plain box as before).
  * While a prompt desktop is shown, remote input and Ctrl+Alt+Del are dropped, the input follower never attaches to a `MyDeskPrompt-` desktop, and capture pauses with the status "The PC user is answering a MyDesk prompt".
  * Names shown in prompts lose control and format characters (bidi overrides, zero-width) and line/paragraph separators; the address is shown only if it parses as an IP address. A box is not shown with less than 1 s left.
  * Pipe: `ask {rid,name,ip,device_id,trust}` (`trust` = offer a duration) → `answer {rid,action,trust_days,admin}` (`admin` counts only with `accept`). The **service** validates `trust_days` and does the grant (`via:"interactive"`, same epoch guard).
  * The service derives `device_id` only after its own ask rate limits passed.
* **Granting, way 2: password + `remember`,** only if an administrator ran `mydesk -machine -trust-remember on` (`-trust-remember-days 7|30|90|0`). Default off.
* **No session-card trust** in service mode (the control window answers 403).
* **Revoking** (always allowed, because it only reduces access):
  * Control window: Remove, Remove all, and Disconnect (which also removes that device's trust, as in user mode).
  * Admin CLI: `mydesk -machine -trusted` (list), `-untrust <key or device ID>`, `-untrust-all`, `-trust on|off`. Combined with `-password`/`-set-password` these flags are refused (not silently ignored).
  * **The service is the only writer of the trust store** (and of the whole machine config). The helper's config is read-only. It sends `untrust {rid,key}`, `untrust_all {rid}` or `history_clear {rid}` over the pipe; the reply is `{rid, ok, found, error}`. If the service can't be reached, the control window gets an error and nothing is written. The helper never writes the config itself, so a revoke can't be lost to a concurrent `last_used` write. The helper learns the result through its config watch and tells live sessions `{"t":"trusted","until":-1}`.
* **Config lock:** every load → modify → save of a config file (the service, `mydesk -machine ...`, the user-mode app) holds an exclusive lock on `config.lock` in the same folder (`LockFileEx`; the file is opened without following links). Saves go through a unique temp file. A failed read is retried, and nothing is saved over a file that could not be read. The service re-reads the config before deciding a device sign-in, so a CLI revoke counts at once.
* **Residual risk:** a local attacker with administrator rights, SYSTEM, or UIAccess can still reach the prompt desktop or edit the machine config; that is out of scope (such an attacker owns the PC).
* **Session info to the helper:** the pipe's session-open message carries the verified `device_id`, the device key (base64 SPKI, so the helper can match trust entries), and what the viewer was told in `auth_ok`. The helper then shows the "Trusted device" badge and expiry, and pushes trust changes to the viewer.
* **Cap:** 20 entries. Granting a 21st fails with "Remove a trusted device first".
* **Visibility (anti-scam).**
  * A trusted session shows a "Trusted device" badge, plus its expiry, on the host.
  * The list in Settings shows name, device ID, permissions, expiry and last use.
  * Trust is never granted by default and never requested by the viewer, except through `remember` after a correct password.
* **A remote controller can grant trust.** A viewer with input control can click "Trust this device" in the host's own window. This adds no power, because such a viewer can already set an unattended password in Settings. Mitigations: visibility, a confirmation for *Always*, and one-click revoke. The real protection against scams is the first Accept.
* **Resume.** A session resumed from a trusted session keeps its device identity (in the grant), so the trust shown and "Trust this device" keep working after a resume.

**Viewer rules:**
* **Address-book flag.** Store `trustedUntil` (unix s, 0 = no expiry) on the book entry when `auth_ok.trusted` or a `trusted` message arrives; delete it on `until:-1` or `not_trusted`.
* **Connecting.** When the entry is trusted and not expired, and the hello has `auth.device`, send `mode:"device"` right after the handshake without showing the sign-in form. The screen says "Connecting as a trusted device…".
* **Fallback.** On `not_trusted`, clear the flag, say "<PC> no longer trusts this device. Sign in again.", and reconnect once into the normal sign-in form.
* **Password form.** Show a "Remember this device" checkbox when `hello.auth.device && hello.auth.remember`.
* **Address book.** Trusted hosts show a "Trusted" badge. "Forget" also deletes the device key for that host.

### B3c. Two-step codes
When the host has two-step codes on, HELLO_H carries `auth.totp: true` and a password sign-in must bring a code in the same message:
```
C→H {"t":"auth","mode":"password","proof":"…","code":"123456"}
```
* `code` is the current RFC 6238 code (SHA-1, 6 digits, 30 s, one step of clock drift either way) or one of 8 backup codes (`XXXXX-XXXXX`, alphabet `ABCDEFGHJKMNPQRSTUVWXYZ23456789`; spaces, dashes and case are ignored). Each code works once.
* The host checks proof and code together. A wrong code gets the same `wrong_password` as a wrong password, and counts as a failure for the lockout. No code at all gets `code_required` and doesn't count.
* Only password sign-ins need a code. Accepting a request, trusted devices and session resume are unchanged. Switching two-step codes on or off ends every resume ticket.
* The secret stays on the host, encrypted (Windows DPAPI). If it can't be decrypted, password sign-in is off. The LAN web page refuses the password while two-step codes are on, because it has no field for the code.

### B3d. Support codes
The person at the host can create a code that lets one helper connect once. While it can be used, HELLO_H carries `auth.support: {"salt":"<b64>","iter":210000}`:
```
C→H {"t":"auth","mode":"support","proof":"<b64 32B>"}     proof as in B3, with the support code as the password
```
* 8 characters of the alphabet above, shown as `K7QM-3XPD` and hashed without the dash, in capitals. Passwords have at least 10 characters, so a viewer can take both in one field.
* Valid for 10 minutes, for one successful sign-in, and gone after 50 wrong tries (`wrong_code`; guesses are rate limited too), when any session starts, or on cancel. None can be made while someone is connected: they could read it off the screen. Kept in memory only.
* Gives full control. It never makes the device trusted. No two-step code is needed.
* Service mode: the SYSTEM helper asks the PC user in its own prompt before the service creates a code.

**Host UI bridge contract** (Windows `/ui/api`, Android `MyDeskAndroid.call`), additions:
* state: `totp:{enabled, backup_left}`, `support:{code, expires_in}` (`code` is `""` when there is none), `idle_minutes`, `lock_on_end`, `admin` (administrator access means something on this host), `unattended_admin` (only when `admin`; B4b).
* `totp(action, code)`: `begin` answers `{secret, uri}`, `enable` (with a code) answers `{backup:[…]}`, `disable`. Windows: `POST /totp`. `support({on})` creates or cancels a code. Windows: `POST /support`.
* `saveSettings` accepts `idle_minutes` (0, 5, 15, 30, 60, 240) and `lock_on_end`, and `unattended_admin`. In service mode the last one can't be switched on while someone is connected.
* `setPerm(sid, perm)` with `admin:true` for a session without it opens MyDesk's own prompt on the PC (B4b) and changes nothing yet; 409 with the reason when nobody can be asked.
* state: `trust:{enabled:bool, remember:bool, remember_days:int}`, and `trusted:[{key, id, name, perm, added, until, last_used, via}]`. `key` = first 16 hex characters of SHA-256(SPKI), used for removal.
* Every pending request and every session gains `device_id` (`""` if none was verified). Every session gains `trusted_until`: absent or null = not trusted, 0 = no expiry.
* `respond(rid, action, trust_days)`: `trust_days` is 0 (don't), 1, 7, 30, 90, or -1 (no expiry). It is ignored for reject and when there is no verified device.
  * Windows: `POST /pending/{rid}` `{action, trust_days}`. Android: `call('respond',{rid,action,trust_days})`.
* `trustSession(sid, days)`: Windows `POST /sessions/{sid}/trust {days}`; Android `call('trustSession',{sid,days})`. Days use the same values; 0 is not allowed.
* `untrust(key)`: Windows `POST /trusted/{key}/remove`; Android `call('untrust',{key})`. This is also how a session card's "Remove trust" works.
* `clearTrusted()`: Windows `POST /trusted/clear`; Android `call('clearTrusted',{})`.
* `disconnect(sid)` answers `{"ok":true,"untrusted":true}` when it also removed the device's trust.
* `saveSettings` accepts `trust_enabled`, `trust_remember` and `trust_remember_days` (7, 30, 90 or 0).

### B4. Session messages (after `auth_ok`)
Everything from PROTOCOL.md (`hello`, frames, `ack`, `mm`, `md`, `mu`, `click`, `wh`, `text`, `key`, `kd`, `ku`, `combo`, `mon`, `cfg`, `refresh`, `clipget`, `clipset`, `clip`, `action`, `status`, `error`). JSON travels as inner 0x01 and frames as inner 0x02. The host silently ignores messages the permissions don't allow, and replies `{"t":"error","msg":"…not permitted"}` for clipboard and file requests.

New messages:
```
chat      both ways {"t":"chat","text":"..."}           (max 4000 chars)
perm      H→C       {"t":"perm","perm":{...}}           permissions changed by the PC user (admin: B4b)
bye       both ways {"t":"bye","reason":"..."}          polite close

fs_list   C→H {"t":"fs_list","rid":1,"path":""}         "" = drive list
          H→C {"t":"fs_list_r","rid":1,"path":"C:\\x","parent":"C:\\"|""|null,"entries":[{"name","dir","size","mtime"}]}
              or {"t":"fs_err","rid":1,"error":"..."}

download  C→H {"t":"fs_get","rid":2,"path":"C:\\x\\a.pdf"}
          H→C {"t":"fs_get_r","rid":2,"name":"a.pdf","size":12345}
          H→C inner 0x03 chunks [rid][data] ...  (host keeps at most 8 unacked chunks in flight)
          C→H {"t":"fs_ack","rid":2,"n":<total chunks received so far>}  (after each chunk)
          H→C {"t":"fs_end","rid":2}            (after the last chunk)

upload    C→H {"t":"fs_put","rid":3,"dir":"C:\\x","name":"a.jpg","size":12345}
          H→C {"t":"fs_put_r","rid":3,"path":"C:\\x\\a (1).jpg"}   (unique name, file opened) or fs_err
          C→H inner 0x03 chunks [rid][data] ... (at most 8 unacked)
          H→C {"t":"fs_ack","rid":3,"n":<chunks written>}
          C→H {"t":"fs_end","rid":3}
          H→C {"t":"fs_done","rid":3,"path":"..."}

cancel    either {"t":"fs_cancel","rid":n}   (the host deletes a partial upload)
```

`fs_list_r` may carry `"sep":"/"`, the separator the client uses to join and split paths (absent = `\`). On Android the top level (`""`) lists the folders the owner shared, paths look like `Pictures/2026/a.jpg`, and `files` in `perm` is only true while at least one folder is shared.

#### B4a. More session messages
Each is offered by a field in `hello`; a client must not send a message the host did not offer. Unless noted they need the `input` permission.

```
upload     hello "downloads":true  C→H fs_put with "dir":"@downloads": into the user's Downloads folder; needs `files`

switch     hello "switch":true     C→H {"t":"switch","id":"<viewer's own ID>","code":"<support code>"}
                                   the host's window offers to open a session the other way round with it

sound      hello "audio":true      C→H {"t":"audio","on":true|false}            (PROTOCOL_P2P "Audio track"; no permission needed)

pointer    hello "draw":true       C→H {"t":"draw","p":[[x,y],...],"c":0..3,"new":true}
                                   up to 64 points, 0..1 in the streamed monitor; "new" starts a stroke, later messages extend it;
                                   the stroke disappears 4 s after its last point. c: 0 red, 1 yellow, 2 green, 3 blue.
                                   {"t":"draw","clear":true} removes all of this viewer's strokes at once.

system     hello "sysinfo":true    C→H {"t":"sysinfo"}   H→C {"t":"sysinfo","items":[["Windows","11 Pro 24H2"],...]}   (no permission needed)

power      hello "power":["restart","signout","shutdown"]   C→H {"t":"action","a":"signout"}   (only the listed ones)

wake       hello "macs":["aa:bb:cc:dd:ee:ff"]     this device's wired and Wi-Fi addresses, kept by the viewer in its address book
           hello "wake":true       C→H {"t":"wake","mac":"aa:bb:cc:dd:ee:ff"}   the host broadcasts a Wake-on-LAN packet in its own network
                                   H→C {"t":"woke","ok":true} or {"t":"woke","ok":false,"error":"..."}

clipboard  hello "clipfiles":true  images and files on the clipboard; needs `clipboard` and `files`
           C→H fs_put with "dir":"@clipboard": when the upload is complete the host puts it on its clipboard, an image (PNG)
               as a picture, anything else as a file. "more":true on every file but the last of a group.
           H→C {"t":"clip","text":"","files":[{"name":"a.png","size":123}]} as the answer to clipget when the clipboard holds
               a picture or files; the client fetches them with fs_get "path":"@clipboard/0", "@clipboard/1", ...
           hello "clipfolders":true   folders: each file has "sub":"Photos/2026" (its folder, "/" between names), in fs_put and
               in "files", which also has "mod" (Unix ms). "tooMany":true instead of "files": over 2000 files
               fs_cancel of a file with "more":true drops its whole group, also when that file was already complete
           clip may carry "why":"<one sentence for the user>": something that was copied can't be sent, alone or beside "files"
               for the rest. A clipget is always answered with clip. When files and text are on the clipboard, the files are sent.
           hello "clipnews":true      H→C {"t":"clipnew"} when something was copied on the host; the client may then send clipget.
               Not sent for what MyDesk itself put on the clipboard, so two devices that view each other don't pass it back and forth
           hidden content (a password manager's "ExcludeClipboardContentFromMonitorProcessing"): clipnew and clip carry
               "hidden":true and no text; the client then keeps its own clipboard from replacing it
```
`rid` is chosen by the client and is unique per session (u32).

---------------------------------------------------------------------------
#### B4b. Administrator access (Windows, 3.7)
In service mode the process that injects the viewer's input is SYSTEM, so Windows doesn't keep that input out of anything. `perm.admin` says whether this session may answer Windows' administrator prompts and use programs that run as administrator.

```
hello "admin":true     the host knows this permission: service mode, or MyDesk run as administrator
hello "elevate":true   it doesn't, but can switch to service mode when asked
C→H {"t":"askadmin"}                          ask the person at the PC; needs `input`
H→C {"t":"perm","perm":{...,"admin":true}}    they allowed it, until the session ends
H→C {"t":"error","admin":true,"msg":"..."}    something needs it (at most every 3 s), it was refused, or nobody can be asked
H→C {"t":"elevating"}                         MyDesk there restarts as a service now: expect the drop, connect again
```
An older viewer shows the `error` as text; an older host has none of these fields. A client that finds neither `hello` field offers nothing.

* **Who has it.** Accept: only with the box ticked. Support code: no. Password and trusted devices: yes, unless the setting `no_unattended_admin` is on (`mydesk -machine -unattended-admin off`) or the entry has `no_admin`; nobody may be there to allow it.
* **While connected** it is given only by the answer to MyDesk's own prompt on the private prompt desktop, which `askadmin` and the session card open. The card itself can only take it away. One prompt at a time per PC; after the n-th No that viewer waits n minutes, also when it connects again. The prompt waits up to 2 minutes for a lock screen or Windows prompt to go.
* **What it does.** Without it the host looks before every press (each click of a double-click, each character of a text) and drops the input when
  * the secure desktop is open, unless nobody is signed in or the PC is locked, and Windows' administrator prompt is not in front there;
  * for keys: the window in front, or the one with the focus, belongs to a program above the user's integrity level, with UIAccess, or one that can't be read; or a program is coming to the front that has no window there yet;
  * for mouse buttons: the window under the pointer does; for the wheel: either of them.

  Pointer moves, releases of what was pressed before, Win+D, Ctrl+Shift+Esc and Lock work whatever window is in front. Ctrl+Alt+Del works only at the sign-in or lock screen.
* **How strong it is.** As strong as UAC on that PC, not stronger: for an administrator account Windows has known ways around its prompt, and with UAC off the permission means nothing. A program that the viewer starts there can also swap windows between the look and the press.
* **Without service mode** (`elevate`) Windows drops input for such windows by itself and tells nobody; the host says so with the same `error`. `askadmin` then asks the person whether MyDesk may become a service, and Windows asks for approval. It is offered only to an administrator account with UAC on, and the installer changes nothing unless the service keeps the PC's ID (`-service install -keep-id <id>`). Password, trusted devices and resume tickets don't carry over, so the viewer sends an interactive request after it reconnects, and the person there answers it in the service's own prompt.

## C. Reference test vector
`host/mdp_test.go` and `clientweb/mdp.test.mjs` check that the Go and JS implementations interoperate: Go acts as host and JS as client, over an in-memory pipe.
