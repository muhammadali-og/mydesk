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

### B4. Session messages (after `auth_ok`)
Everything from PROTOCOL.md (`hello`, frames, `ack`, `mm`, `md`, `mu`, `click`, `wh`, `text`, `key`, `kd`, `ku`, `combo`, `mon`, `cfg`, `refresh`, `clipget`, `clipset`, `clip`, `action`, `status`, `error`). JSON travels as inner 0x01 and frames as inner 0x02. The host silently ignores messages the permissions don't allow, and replies `{"t":"error","msg":"…not permitted"}` for clipboard and file requests.

New messages:
```
chat      both ways {"t":"chat","text":"..."}           (max 4000 chars)
perm      H→C       {"t":"perm","perm":{...}}           permissions changed by the PC user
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
`rid` is chosen by the client and is unique per session (u32).

---------------------------------------------------------------------------
## C. Reference test vector
`host/mdp_test.go` and `clientweb/mdp.test.mjs` check that the Go and JS implementations interoperate: Go acts as host and JS as client, over an in-memory pipe.
