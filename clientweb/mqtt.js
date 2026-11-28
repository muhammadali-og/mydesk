// Minimal MQTT 3.1.1 client over WebSocket (QoS 0 only). Used for P2P signaling and presence.
// Pure packet helpers are exported for tests. Spec: docs/PROTOCOL_P2P.md section 2.

const enc = new TextEncoder();
const dec = new TextDecoder();

export const MAX_PACKET = 1024 * 1024;   // cap on a single inbound packet body (1 MiB)
export const KEEPALIVE_S = 30;
export const PING_MS = 15000;
const DEAD_MS = 45000;                   // 1.5 x keep-alive without any inbound data

export const T_CONNECT = 1, T_CONNACK = 2, T_PUBLISH = 3, T_PUBACK = 4, T_SUBSCRIBE = 8, T_SUBACK = 9,
  T_UNSUBSCRIBE = 10, T_UNSUBACK = 11, T_PINGREQ = 12, T_PINGRESP = 13, T_DISCONNECT = 14;

// ---------------------------------------------------------------- packet helpers
export function encodeVarint(n) {
  if (!Number.isInteger(n) || n < 0 || n > 268435455) throw new RangeError('remaining length out of range');
  const out = [];
  do {
    let b = n % 128;
    n = Math.floor(n / 128);
    if (n > 0) b |= 0x80;
    out.push(b);
  } while (n > 0);
  return Uint8Array.from(out);
}

function str(s) {
  const b = enc.encode(s);
  if (b.length > 65535) throw new RangeError('string too long');
  const out = new Uint8Array(2 + b.length);
  out[0] = b.length >> 8; out[1] = b.length & 0xff;
  out.set(b, 2);
  return out;
}

function cat(...parts) {
  let n = 0;
  for (const p of parts) n += p.length;
  const out = new Uint8Array(n);
  let o = 0;
  for (const p of parts) { out.set(p, o); o += p.length; }
  return out;
}

function packet(firstByte, body) {
  return cat(Uint8Array.of(firstByte), encodeVarint(body.length), body);
}

export function encodeConnect(clientId, keepAlive = KEEPALIVE_S) {
  const vh = cat(str('MQTT'), Uint8Array.of(4, 0x02, keepAlive >> 8, keepAlive & 0xff));   // level 4, clean session
  return packet(T_CONNECT << 4, cat(vh, str(clientId)));
}
export function encodeSubscribe(packetId, topics) {
  const parts = [Uint8Array.of(packetId >> 8, packetId & 0xff)];
  for (const t of topics) parts.push(str(t), Uint8Array.of(0));
  return packet((T_SUBSCRIBE << 4) | 0x02, cat(...parts));
}
export function encodeUnsubscribe(packetId, topics) {
  return packet((T_UNSUBSCRIBE << 4) | 0x02, cat(Uint8Array.of(packetId >> 8, packetId & 0xff), ...topics.map(str)));
}
/** QoS 0 publish. */
export function encodePublish(topic, payload, retain = false) {
  return packet((T_PUBLISH << 4) | (retain ? 1 : 0), cat(str(topic), payload));
}
export function encodePingreq() { return Uint8Array.of(T_PINGREQ << 4, 0); }
export function encodeDisconnect() { return Uint8Array.of(T_DISCONNECT << 4, 0); }

/** Decode a PUBLISH packet. Returns {topic, payload, qos, retain, packetId}. Throws on malformed input. */
export function decodePublish(flags, body) {
  if (body.length < 2) throw new Error('short PUBLISH');
  const tl = (body[0] << 8) | body[1];
  if (2 + tl > body.length) throw new Error('bad PUBLISH topic length');
  const topic = dec.decode(body.subarray(2, 2 + tl));
  let o = 2 + tl;
  const qos = (flags >> 1) & 3;
  let packetId = 0;
  if (qos > 0) {
    if (o + 2 > body.length) throw new Error('short PUBLISH');
    packetId = (body[o] << 8) | body[o + 1];
    o += 2;
  }
  return { topic, payload: body.subarray(o), qos, retain: (flags & 1) === 1, packetId };
}

/** Stream reassembler: feed arbitrary byte chunks, get complete packets {type, flags, body}. */
export class MqttParser {
  constructor(maxPacket = MAX_PACKET) {
    this.max = maxPacket;
    this.buf = new Uint8Array(0);
  }
  push(chunk) {
    this.buf = this.buf.length ? cat(this.buf, chunk) : chunk;
    const out = [];
    for (;;) {
      const b = this.buf;
      if (b.length < 2) break;
      let rem = 0, mul = 1, i = 1, done = false;
      for (; i < 5 && i < b.length; i++) {
        rem += (b[i] & 0x7f) * mul;
        mul *= 128;
        if (!(b[i] & 0x80)) { done = true; i++; break; }
      }
      if (!done) {
        if (i >= 5) throw new Error('bad remaining length');
        break;                                  // varint continues in the next chunk
      }
      if (rem > this.max) throw new Error('MQTT packet too large');
      if (b.length < i + rem) break;
      out.push({ type: b[0] >> 4, flags: b[0] & 0x0f, body: b.slice(i, i + rem) });
      this.buf = b.subarray(i + rem);
    }
    if (this.buf.length > this.max + 5) throw new Error('MQTT buffer overflow');
    return out;
  }
}

export function randomHex(nBytes) {
  const b = globalThis.crypto.getRandomValues(new Uint8Array(nBytes));
  return Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('');
}

// ---------------------------------------------------------------- client
export class MqttClient {
  /** Use mqttConnect(). */
  constructor(ws, onMessage, onClose) {
    this.ws = ws;
    this.onMessage = onMessage || (() => {});
    this.onClose = onClose || (() => {});
    this.parser = new MqttParser();
    this.closed = false;
    this.nextId = 1;
    this.pending = new Map();      // packetId -> {resolve, reject, timer}
    this.lastRx = Date.now();
    this.pingTimer = setInterval(() => this._tick(), PING_MS);
  }

  _tick() {
    if (this.closed) return;
    if (Date.now() - this.lastRx > DEAD_MS) { this._shutdown(new Error('Broker connection timed out')); return; }
    this._write(encodePingreq());
  }

  _write(bytes) {
    if (this.closed || this.ws.readyState !== 1) throw new Error('Broker connection closed');
    this.ws.send(bytes);
  }

  _handle(pkt) {
    switch (pkt.type) {
      case T_PUBLISH: {
        const m = decodePublish(pkt.flags, pkt.body);
        if (m.qos === 1) this._write(Uint8Array.of(T_PUBACK << 4, 2, m.packetId >> 8, m.packetId & 0xff));
        if (m.qos === 2) break;                       // never requested; ignore
        this.onMessage(m.topic, m.payload, m.retain);
        break;
      }
      case T_SUBACK: case T_UNSUBACK: {
        if (pkt.body.length < 2) throw new Error('short ACK');
        const id = (pkt.body[0] << 8) | pkt.body[1];
        const p = this.pending.get(id);
        if (!p) break;
        this.pending.delete(id);
        clearTimeout(p.timer);
        if (pkt.type === T_SUBACK && Array.prototype.some.call(pkt.body.subarray(2), (rc) => rc === 0x80)) p.reject(new Error('Broker refused the subscription'));
        else p.resolve();
        break;
      }
      default: break;                                 // PINGRESP etc.
    }
  }

  _shutdown(err) {
    if (this.closed) return;
    this.closed = true;
    clearInterval(this.pingTimer);
    for (const p of this.pending.values()) { clearTimeout(p.timer); p.reject(err || new Error('Broker connection closed')); }
    this.pending.clear();
    try { this.ws.close(); } catch { /* ignore */ }
    this.onClose(err);
  }

  _request(build, timeoutMs) {
    return new Promise((resolve, reject) => {
      if (this.closed) { reject(new Error('Broker connection closed')); return; }
      const id = this.nextId; this.nextId = (this.nextId % 65535) + 1;
      const timer = setTimeout(() => { this.pending.delete(id); reject(new Error('Broker did not acknowledge')); }, timeoutMs);
      this.pending.set(id, { resolve, reject, timer });
      try { this._write(build(id)); } catch (e) { this.pending.delete(id); clearTimeout(timer); reject(e); }
    });
  }

  /** @param {string|string[]} topics */
  subscribe(topics, timeoutMs = 10000) {
    const list = Array.isArray(topics) ? topics : [topics];
    return this._request((id) => encodeSubscribe(id, list), timeoutMs);
  }
  unsubscribe(topics, timeoutMs = 10000) {
    const list = Array.isArray(topics) ? topics : [topics];
    return this._request((id) => encodeUnsubscribe(id, list), timeoutMs);
  }
  publish(topic, payload, retain = false) { this._write(encodePublish(topic, payload, retain)); }
  close() {
    if (this.closed) return;
    try { this._write(encodeDisconnect()); } catch { /* ignore */ }
    this._shutdown(null);
  }
}

/**
 * Open a broker connection. Resolves when CONNACK(0) arrives.
 * onMessage(topic, payload:Uint8Array, retain:boolean); onClose(err|null) fires once after a successful connect.
 */
export function mqttConnect(url, { timeoutMs = 10000, onMessage, onClose, clientId } = {}) {
  return new Promise((resolve, reject) => {
    let ws;
    try { ws = new WebSocket(url, ['mqtt']); } catch { reject(new Error('Invalid broker URL')); return; }
    ws.binaryType = 'arraybuffer';
    const parser = new MqttParser();
    let client = null, settled = false;
    const timer = setTimeout(() => fail(new Error('Broker connect timed out')), timeoutMs);

    function fail(err) {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      try { ws.close(); } catch { /* ignore */ }
      reject(err);
    }

    ws.onopen = () => {
      try { ws.send(encodeConnect(clientId || 'mydesk-' + randomHex(8))); } catch (e) { fail(e); }
    };
    ws.onerror = () => { if (!settled) fail(new Error('Broker connection failed')); };
    ws.onclose = () => {
      if (!settled) fail(new Error('Broker connection closed'));
      else if (client) client._shutdown(new Error('Broker connection closed'));
    };
    ws.onmessage = (ev) => {
      if (typeof ev.data === 'string') return;
      const chunk = new Uint8Array(ev.data);
      try {
        if (!settled) {
          // handshake phase: the first packet must be CONNACK; extra packets are replayed to the client
          const pkts = parser.push(chunk);
          for (const p of pkts) {
            if (!settled) {
              if (p.type !== T_CONNACK || p.body.length < 2) throw new Error('Bad CONNACK');
              if (p.body[1] !== 0) throw new Error('Broker refused the connection (' + p.body[1] + ')');
              settled = true;
              clearTimeout(timer);
              client = new MqttClient(ws, onMessage, onClose);
              client.parser = parser;
              resolve(client);
            } else {
              client.lastRx = Date.now();
              client._handle(p);
            }
          }
          return;
        }
        if (!client) return;
        client.lastRx = Date.now();
        for (const p of client.parser.push(chunk)) client._handle(p);
      } catch (e) {
        if (!settled) fail(e); else if (client) client._shutdown(e);
      }
    };
  });
}
