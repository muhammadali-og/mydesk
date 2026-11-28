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
| `mydesk/v1/p/<id>` | presence, **retained**: `"1"` online. The host sets an MQTT Last Will of retained `"0"` and publishes retained `"1"` after connecting |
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
* Default STUN: `stun:stun.l.google.com:19302`, `stun:stun.cloudflare.com:3478`, `stun:stun1.l.google.com:19302`.
* **After the data channel opens, nothing more for this sid is sent over MQTT.** All later MDP records travel on the data channel, continuing the same counters. The client sends its `auth` message (B3) as the first record on the channel. The host sends nothing on the channel until it receives that.
* Timeouts:
  * the client gives up if the channel isn't open 25 s after sending the offer ("direct connection not possible");
  * the host drops a sid with no open channel after 60 s, and caps pending handshakes at 8.

### Data-channel framing
Every DC message is `flag(1) || payload`, with payload at most 16 KiB:
* `0x00`: a complete MDP record;
* `0x01`: a fragment, more follow;
* `0x02`: the last fragment.

The receiver concatenates fragments. A reassembled record over 8 MiB closes the channel. All DC messages are binary.

## 5. After the channel is up
Same as PROTOCOL_V2 B3/B4: auth (password proof or interactive), `auth_ok` with permissions, then the session (screen frames, input, clipboard, files, chat, perm, bye).
* The host keys its password lockout and request-spam limits on the **remote IP of the selected ICE candidate pair**, or `"p2p"` if it is unknown.

## 6. What third parties can see
* **Brokers:** which IDs are online (presence), that someone knocked on an ID, the HELLO messages (ephemeral keys, host public key and device name), and the sizes and timing of the two sealed signaling messages. Never screen content, input, files or passwords.
* **STUN servers:** the public IP addresses of the two peers.
* **The two peers:** each other's IP addresses (inherent to a direct connection).
