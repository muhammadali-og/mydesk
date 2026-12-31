# MyDesk P2P mode: serverless connections over free public infrastructure

No MyDesk server is needed. Two devices find each other through **free public MQTT brokers**, used only for the first few messages, and then connect **directly** with **WebRTC**, using free public STUN servers to traverse NAT. Everything after the first two handshake messages is end-to-end encrypted with MDP (PROTOCOL_V2.md section B), so brokers only see opaque bytes.

Limitation: when both sides are behind symmetric NAT (some mobile carriers, corporate networks), a direct connection is impossible without a TURN relay. Users may add their own TURN server in settings, otherwise the connection fails cleanly.

## 1. Device ID (derived, no registry)
```
spki = SPKI DER of the device's ECDSA P-256 identity key
k    = PBKDF2-HMAC-SHA256(password = spki bytes, salt = ascii("mydesk-id-v1"), iterations = 100000, dkLen = 8)
id   = (uint64_big_endian(k) mod 9000000000) + 1000000000         -> 10 decimal digits
```
Display format: `1 234 567 890`. Clients **must** recompute the ID from the host's `pub` and refuse a mismatch. The slow KDF makes grinding a key for someone else's ID expensive. Pinning plus the fingerprint check on first contact covers the rest.

## 2. Brokers and topics
Default brokers (MQTT 3.1.1 over WebSocket, subprotocol `mqtt`, QoS 0 only, clean session, keep-alive 30 s):
```
wss://broker.emqx.io:8084/mqtt
wss://broker.hivemq.com:8884/mqtt
wss://test.mosquitto.org:8081/mqtt
```
| topic | use |
|---|---|
| `mydesk/v1/h/<id>` | host inbox (host subscribes on **every** broker) |
| `mydesk/v1/p/<id>` | presence, **retained**: `"1"` online. The host sets an MQTT Last Will of retained `"0"` and publishes retained `"1"` after connecting, again every 3 minutes, and 5 s after the topic says anything else. Viewers listen on **every** broker: online when any says `"1"`, offline when none does |
| `mydesk/v1/c/<32 lowercase hex>` | client inbox (random per connection attempt) |

Envelopes (binary MQTT payloads):
```
client -> host inbox:   sid(16 random bytes) || replyLen(1 byte) || replyTopic(ASCII) || record
host   -> client inbox: sid(16 bytes) || record
```
`record` is an MDP record: `0x01` HELLO_C, `0x02` HELLO_H, or `0x10` SEALED.

**Racing brokers:** the client connects to all brokers in parallel, subscribes its inbox on each, and sends the same HELLO_C (same sid) on each. The host handles the **first** copy of a sid and ignores duplicates, answering on the broker where that copy arrived. The client keeps the broker of the first valid HELLO_H and closes the others. If a *different* `pub` answers for the same ID during the attempt, the client aborts with "Two devices answered for this ID — possible impersonation".

## 3. Handshake
1. C → H: `HELLO_C`, exactly as PROTOCOL_V2 B1.
2. H → C: `HELLO_H` (B1). `id` is the 10-digit derived ID.
3. The client verifies:
   * (a) `deriveID(pub) == requested id`;
   * (b) the pinned key matches, if one exists;
   * (c) the signature over TH.

   Keys come from B1, and sealed records (B2) follow, with counters starting at 0.

## 4. WebRTC upgrade (sealed messages over MQTT)
```
C→H  {"t":"rtc_offer","sdp":"<complete SDP, non-trickle>"}
H→C  {"t":"rtc_answer","sdp":"<complete SDP, non-trickle>"}
```
* The client creates the RTCPeerConnection with ICE servers = default STUN list plus optional user TURN servers. It creates a data channel `label "mydesk"` (ordered, reliable), then `createOffer`, waits for ICE gathering to complete (max 4 s), and sends `localDescription.sdp`.
* The host answers the same way (pion/webrtc).
* **A port from the router (Windows host, since v3.7.0, `host/portmap.go`):** while a viewer is connected the host asks its own router for a UDP port that leads to the connection's socket (NAT-PMP, otherwise UPnP) and adds that address to the answer as one more `srflx` candidate. That makes a direct connection possible for viewers whose network changes the port for every partner (mobile data). Only the default gateway is asked and believed; the lease is one hour, renewed while the session lasts and given back at its end; routers without a public address of their own, or that only give ports for ever, are left alone. `"no_port_map": true` in the settings file switches it off.
* Default STUN: `stun:stun.l.google.com:19302`, `stun:stun.cloudflare.com:3478`, `stun:stun1.l.google.com:19302`.
* **After the data channel opens, nothing more for this sid is sent over MQTT.** All later MDP records travel on the data channel, continuing the same counters. The client sends its `auth` message (B3) as the first record on the channel. The host sends nothing on the channel until it receives that.
* Timeouts:
  * the client gives up if the channel isn't open 25 s after sending the offer ("direct connection not possible");
  * the host drops a sid with no open channel after 60 s, and caps pending handshakes at 8.

### Files beside mouse and keys
Files travel on the same ordered channel as the input. Since v3.7.0 the sender (host, viewer and phone alike) therefore sends smaller chunks (16 to 256 KB) and keeps only as many unanswered (32 KB to 2 MB) as the line carries: when `fs_ack` takes more than 80 ms longer than the fastest one did, less is sent (`host/fspace.go`). `fs_ack` still counts chunks, whatever their size.

### Data-channel framing
Every DC message is `flag(1) || payload`, with payload at most 16 KiB:
* `0x00`: a complete MDP record;
* `0x01`: a fragment, more follow;
* `0x02`: the last fragment.

The receiver concatenates fragments. A reassembled record over 8 MiB closes the channel. All DC messages are binary.

A second data channel, or one with another name, ends the connection: each would buffer data before anyone has signed in.

## 5. After the channel is up
Same as PROTOCOL_V2 B3/B4: auth (password proof or interactive), `auth_ok` with permissions, then the session (screen frames, input, clipboard, files, chat, perm, bye).
* The host keys its password lockout and request-spam limits on the **remote IP of the selected ICE candidate pair**, or `"p2p"` if it is unknown.

### Video track (screen as H.264)
A viewer that can decode video adds a `recvonly` video transceiver to its offer. If that offer lists H.264, a host that can encode it answers with a `sendonly` track (`profile-level-id=64001f`, High profile, if the offer lists a `6400…` one, else `42e01f`; packetization mode 1) and says so in the session's `hello`: `"video": true`. From then on the screen arrives on the track, and no `frame` records or `ack`s are sent. Without the transceiver, or when the host can't encode (Windows N without Media Foundation), `hello` has no `video` and everything works as before with JPEG frames. A viewer that gets `"video": true` but no track, or no decoded picture within 20 s (it asks for a key frame after 5 s), sends `{"t":"novideo"}`; the host then switches that session to JPEG frames and sends a new `hello` without `video`. The Windows host does the same after 5 encoder errors in a row.
* **Encoder (Windows):** through Media Foundation: the graphics chip's H.264 encoder if there is one, else the software encoder that ships with Windows (at most 30 fps). A chip that fails is replaced by software and tried again after 10 minutes. While the viewer draws the pointer itself (`cursor`), the picture stays on the graphics chip from capture to encoder (`host/gpu_windows.go`); where that fails the pictures are copied through the CPU. After a new picture size, or a second key-frame request within 2 s, the host sends at most 10 frames a second for 600 ms: a browser queues only 8 while its decoder starts. High profile or constrained baseline, low-latency mode, no B-frames, no periodic key frames, BT.709 limited range (what viewers assume; the stream doesn't say).
* **Constant quality (Windows, `host/videoqp.go`):** each frame gets its own quantizer (QP), chosen from the quality setting, how much of the screen changed and what the link carries. While things move, the QP rises only as far as the link needs. 120 ms after the last change the host sends finer frames of the same picture until it is sharp, then nothing; a frame is still sent at least once a second. An encoder that ignores the QP (tested at the start) runs at a constant bitrate instead.
* **Encoder (Android):** libwebrtc's own: the phone's hardware H.264 encoder where it has one (codecs are offered H.264 first), else software VP8. The captured picture goes to the encoder as a graphics texture, up to 60 a second. The long edge is at most 1920 where the chip encodes 1080p at 60, else 1280, so the `hello`'s `w`/`h` can differ from the monitor's in `monitors`. Frames go in at the size the `hello` names and never scaled down (degradation preference "maintain resolution"), since the viewer draws only that size. The `hello` with `video` waits for the first captured frame, because the user may still be answering Android's screen-capture prompt and the viewer gives up after 5 s without a picture. An unchanged screen is not encoded; a frame is still sent at least once a second.
* **Key frames:** the host sends one at the start, after a size change, on `{"t":"refresh"}`, and when the viewer's RTCP asks (PLI or FIR), also while the screen is still.
* **No waiting at the viewer (since v3.7.0):** every packet carries the `playout-delay` header extension with 0/0, if the viewer offers it: a picture is shown as soon as it is decoded, not smoothed over some 50 ms as in a film.
* **Timestamps:** RTP timestamps follow the host's wall clock (90 kHz), because screen frames come at irregular times.
* **Bitrate:** steered by our own estimator on transport-cc feedback (`host/netrate.go`), capped by the quality setting; 4 Mbit/s at the start, at most 40. It grows while the link is used and flowing, or when a short burst arrives faster than the current estimate without queueing, drops to 85 % of what gets through when packets queue up, and backs off when more than 10 % are lost. It replaced pion's GCC, which took a still screen for a slow link.
* **Pace:** up to 60 fps by default. A paced sender spreads each frame, and `host/backlog.go` leaves out frames while the last ones still wait, so a slow link lowers the frame rate and not the freshness.
* **Security:** the track is DTLS-SRTP encrypted. Its DTLS fingerprints are in the offer and answer, which travel inside the MDP-encrypted, host-signed channel, so the track is end-to-end authenticated like the data channel.
* **Service mode:** the desktop helper encodes and sends each access unit to the service over the pipe (inner type `0x7e`: one Annex B access unit). The service writes it to the track and, every 100 ms when something changed, reports the track's feedback (`0x7f`: key-frame flag, 4-byte LE bitrate). Both types exist only on the pipe; the service drops them if a client sends them.

### Remote pointer
A host that can send its pointer apart from the picture says `"cursor": true` in `hello`. A viewer that wants it answers `{"t":"cursor"}`; from then on that viewer's picture has no pointer in it. Old viewers never ask and keep the pointer in the picture.
* `{"t":"cur","id":n,"png":"<base64>","hx":x,"hy":y}`: the pointer now has shape `n`, with its hot spot in picture pixels. `png` is only there the first time an `id` is used in the session. `id` 0: hidden.
* `"drawn": true` in `cur` (v3.6.0): a window is being dragged on that PC and Windows itself has put the pointer into the picture, so the viewer shows none of its own. Sent again without it when that ends.
* `{"t":"curpos","x":0..1,"y":0..1}`: the pointer moved without this viewer (someone at the PC, or another viewer), at most every 30 ms.
* The viewer's own mouse wears the shape, so there is only one pointer and it never lags. For touch, trackpad and view-only, and for 2 s after a `curpos`, the viewer draws it on the picture.

### The picture in the window's size
`"fit": true` in `hello` (Windows, v3.5.0): the host changes the picture's size quickly and shrinks it well, so the viewer sends `{"t":"cfg","scale":s}` with exactly the part of the monitor's size that its window shows in device pixels, 0.4 s after a resize. The picture then needs no scaling on the viewer's side. Viewers on dense screens (device pixel ratio 2 and up) don't ask.

### Match my window
`"res": true` in `hello`: the monitor offers more than one usable resolution (at least 1024×720).
* `{"t":"res","w":w,"h":h}` (needs the input permission): the monitor being watched takes the resolution whose shape is closest to that window without making things much larger or smaller; when none is clearly better, it keeps its own (since v3.6.0; before, the largest that fits into the window). `{"t":"res"}` undoes it.
* The host answers `{"t":"res","on":true,"w":…,"h":…}` or `{"t":"res","on":false}`, the latter also when it was undone by losing the input permission. The new size arrives with a new `hello`.
* The change is temporary (`CDS_FULLSCREEN`): undone when the session ends for whatever reason, and by Windows itself if the host process dies. After a resume the viewer asks again. With two viewers the last one to ask decides.

### Statistics
`"stat": true` in `hello`. A viewer that wants them answers `{"t":"stat"}` and gets one message a second: `{"t":"stat","new":n,"sent":n,"want":n,"enc":ms,"held":percent,"est":kbit,"cpu":percent,"hw":bool}`: pictures that were new on the screen and pictures sent (a second), the pictures that screen really had, but no more than would be sent (`want`, v3.7.0; without it the viewer never says that the other PC leaves out pictures), the time to encode one, how much of the second a finished picture waited for the link, the bandwidth estimate, the load of all processors, and whether the graphics chip encodes. Also since v3.7.0 `"via":"…"`, how the picture is made, for people. `clientweb/info.js` turns this and the viewer's own numbers into "slow internet", "that PC is busy", "graphics chip is slow" or "this device is busy".

### A phone as the host
In `hello` of the Android app (v3.6.0): `"touch": true` (the viewer then taps by default instead of moving a pointer), and `"noinput"` when the phone can't be controlled although the viewer has the permission: `"off"` = its user can switch MyDesk's accessibility service on, `"none"` = the app without phone control. The viewer sends no input then and says so once. `hello` is sent again when this changes.

### Extra-sharp text
H.264 from graphics chips stores colours at half resolution (4:2:0), which blurs small coloured text and ClearType edges at any bitrate. `"fine": true` in `hello` offers a cure; the viewer switches it with `{"t":"fine","on":bool}`, which also starts afresh.
* A 64×64 tile that has not changed for 0.7 s, when the video itself is as sharp as it gets, and that loses visibly by 4:2:0, is sent once more as PNG: a `frame` record as in PROTOCOL.md with bit 1 (value 2) of the flags set. The viewer acks it and shows it over the video.
* `{"t":"fine","clear":[[x,y,w,h],…]}`: these parts changed; the viewer takes the tiles away. Frames and this message keep their order.

### Audio track (the device's sound as Opus)
A viewer that can play sound also adds a `recvonly` audio transceiver. A host that can capture its sound answers with a `sendonly` Opus track (48 kHz, stereo) and says so in `hello`: `"audio": true`. The track stays silent until the viewer sends `{"t":"audio","on":true}`; `"on":false` stops the capture again. Every new connection, also a resumed one, starts with sound off.
* **Off for everyone:** "Share this device's sound" in the host's Settings (default on). Then `hello` has no `audio`, and a running track stops at the next captured block.
* **Windows:** WASAPI loopback of the default speakers, followed when they change; Opus at 96 kbit/s in 20 ms packets. Nothing is sent while the PC is silent. The RTP timestamp jumps ahead by the pause and the next packet has the marker bit.
* **Service mode:** the helper captures and encodes, and hands packets to the service as pipe type `0x7d` (4-byte LE timestamp, then the Opus packet), dropped like `0x7e` if a client sends it.
* **Stereo:** browsers decode received Opus as mono unless their own description says `stereo=1`, so the viewer adds it to its offer.
* **Security:** as for the video track.

### Records that don't open while signalling
Anyone can publish to a public broker's topic. While the pipe is still MQTT, a record that fails to decrypt is skipped, on both sides, instead of ending the attempt. On the data channel it still ends the session. The viewer checks the host's signature before the slow ID derivation and skips that derivation for a key it has pinned, so a flood of forged `HELLO_H` costs little; it looks at up to 40 candidates per attempt.

## 6. What third parties can see
* **Brokers:** which IDs are online (presence), that someone knocked on an ID, the HELLO messages (ephemeral keys, host public key and device name), and the sizes and timing of the two sealed signaling messages. Never screen content, input, files or passwords.
* **STUN servers:** the public IP addresses of the two peers.
* **The two peers:** each other's IP addresses (inherent to a direct connection).
