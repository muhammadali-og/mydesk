// MDP v1 client: end-to-end encrypted channel over the MyDesk relay.
// Spec: docs/PROTOCOL_V2.md section B. Works in browsers (secure context:
// HTTPS or localhost) and Node >= 20 (globalThis.crypto + WebSocket).
//
// Usage:
//   const ws = new WebSocket(relayUrl); ws.binaryType = 'arraybuffer';
//   const { channel, hello, th, fingerprint } =
//       await mdpClientHandshake(ws, { serverPub, pinnedPub, name });
//   // authenticate (first sealed message):
//   channel.sendJSON({ t: 'auth', mode: 'password',
//       proof: await mdpPasswordProof(password, hello.auth.salt, hello.auth.iter, th) });
//   channel.onmessage = (inner, payload) => { ... };  // inner: 1 JSON(Uint8Array), 2 frame, 3 chunk
//   channel.onclose = (err) => { ... };

const subtle = globalThis.crypto.subtle;
const enc = new TextEncoder();
const dec = new TextDecoder();

export const INNER_JSON = 1, INNER_FRAME = 2, INNER_CHUNK = 3;
const REC_HELLO_C = 1, REC_HELLO_H = 2, REC_SEALED = 0x10;

export function b64encode(bytes) {
  let s = '';
  const u = new Uint8Array(bytes);
  for (let i = 0; i < u.length; i += 0x8000) s += String.fromCharCode.apply(null, u.subarray(i, i + 0x8000));
  return btoa(s);
}
export function b64decode(str) {
  const s = atob(str);
  const u = new Uint8Array(s.length);
  for (let i = 0; i < s.length; i++) u[i] = s.charCodeAt(i);
  return u;
}
function concat(...parts) {
  const n = parts.reduce((a, p) => a + p.length, 0);
  const out = new Uint8Array(n);
  let o = 0;
  for (const p of parts) { out.set(p, o); o += p.length; }
  return out;
}
function equalBytes(a, b) {
  if (a.length !== b.length) return false;
  let d = 0;
  for (let i = 0; i < a.length; i++) d |= a[i] ^ b[i];
  return d === 0;
}
async function sha256(bytes) { return new Uint8Array(await subtle.digest('SHA-256', bytes)); }

/** Human fingerprint of a host key (b64 SPKI): "AB12 CD34 EF56 7890 1234". */
export async function mdpFingerprint(pubB64) {
  const h = await sha256(b64decode(pubB64));
  const hex = Array.from(h.subarray(0, 10), (x) => x.toString(16).padStart(2, '0')).join('').toUpperCase();
  return hex.match(/.{4}/g).join(' ');
}

/**
 * Device ID derived from a host key (PROTOCOL_P2P.md section 1): 10 digits.
 * id = (u64be(PBKDF2-SHA256(spki, "mydesk-id-v1", 100000, 8 bytes)) mod 9e9) + 1e9
 */
export async function mdpDeriveID(pubB64) {
  const k = await subtle.importKey('raw', b64decode(pubB64), 'PBKDF2', false, ['deriveBits']);
  const bits = await subtle.deriveBits(
    { name: 'PBKDF2', hash: 'SHA-256', salt: enc.encode('mydesk-id-v1'), iterations: 100000 }, k, 64);
  const n = new DataView(bits).getBigUint64(0);
  return String(n % 9000000000n + 1000000000n);
}

/**
 * Fully verify a candidate HELLO_H against the HELLO_C we sent, before
 * accepting it from an untrusted broker: the ID must be derived from its key
 * and the signature over the transcript must be valid. Returns its pub (b64)
 * when genuine, or null. Used to ignore forged answers (PROTOCOL_P2P.md §2).
 * The cheap checks come first; the slow ID derivation is skipped for knownPub, a key saved for this ID.
 */
export async function mdpVerifyHostHello(helloCRec, helloHRec, expectedId, knownPub = null) {
  try {
    if (helloCRec[0] !== REC_HELLO_C || helloHRec[0] !== REC_HELLO_H) return null;
    const hc = JSON.parse(dec.decode(helloCRec.subarray(1)));
    const hh = JSON.parse(dec.decode(helloHRec.subarray(1)));
    const ephC = b64decode(hc.eph), nonceC = b64decode(hc.nonce);
    const ephH = b64decode(hh.eph), nonceH = b64decode(hh.nonce);
    const pub = b64decode(hh.pub), sig = b64decode(hh.sig);
    if (hh.v !== 1 || ephH.length !== 65 || nonceH.length !== 32 || sig.length !== 64 || pub.length > 512) return null;
    const th = await sha256(concat(enc.encode('MDP1'), ephC, ephH, nonceC, nonceH, await sha256(pub)));
    const key = await subtle.importKey('spki', pub, { name: 'ECDSA', namedCurve: 'P-256' }, false, ['verify']);
    if (!await subtle.verify({ name: 'ECDSA', hash: 'SHA-256' }, key, sig, th)) return null;
    return hh.pub === knownPub || await mdpDeriveID(hh.pub) === String(expectedId) ? hh.pub : null;
  } catch { return null; }
}

/** proof = HMAC-SHA256(PBKDF2-SHA256(password, salt, iter, 32), "MDP1 auth" || TH) -> b64 */
export async function mdpPasswordProof(password, saltB64, iter, th) {
  const pw = await subtle.importKey('raw', enc.encode(password), 'PBKDF2', false, ['deriveBits']);
  const key = new Uint8Array(await subtle.deriveBits(
    { name: 'PBKDF2', hash: 'SHA-256', salt: b64decode(saltB64), iterations: iter }, pw, 256));
  const hk = await subtle.importKey('raw', key, { name: 'HMAC', hash: 'SHA-256' }, false, ['sign']);
  const mac = await subtle.sign('HMAC', hk, concat(enc.encode('MDP1 auth'), th));
  return b64encode(new Uint8Array(mac));
}

/** Resolve once the relay says both sides are connected. */
export function mdpWaitPaired(ws, timeoutMs = 35000) {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => done(new Error('The remote device did not answer')), timeoutMs);
    function done(err) {
      clearTimeout(timer);
      ws.removeEventListener('message', onMsg);
      ws.removeEventListener('close', onClose);
      err ? reject(err) : resolve();
    }
    function onMsg(ev) {
      if (typeof ev.data !== 'string') return;
      let m; try { m = JSON.parse(ev.data); } catch { return; }
      if (m.t === 'paired') done();
      else if (m.t === 'error') done(new Error(m.msg || 'relay error'));
    }
    function onClose() { done(new Error('Connection closed')); }
    ws.addEventListener('message', onMsg);
    ws.addEventListener('close', onClose);
  });
}

export class KeyChangedError extends Error {
  constructor(fingerprint) {
    super('The remote device key has CHANGED since your last connection. Possible impersonation.');
    this.name = 'KeyChangedError';
    this.fingerprint = fingerprint;
  }
}

/**
 * Client side of the handshake. `ws` must be open and already paired.
 * serverPub: host key (b64) returned by /api/connect. pinnedPub: key saved in
 * the address book for this ID (b64) or null on first contact.
 */
export async function mdpClientHandshake(ws, { serverPub = null, expectedId = null, pinnedPub = null, name = 'MyDesk client', timeoutMs = 20000 }) {
  const eph = await subtle.generateKey({ name: 'ECDH', namedCurve: 'P-256' }, false, ['deriveBits']);
  const ephC = new Uint8Array(await subtle.exportKey('raw', eph.publicKey));
  const nonceC = globalThis.crypto.getRandomValues(new Uint8Array(32));

  const hostRecord = new Promise((resolve, reject) => {
    const timer = setTimeout(() => finish(new Error('Handshake timed out')), timeoutMs);
    function finish(err, val) {
      clearTimeout(timer);
      ws.removeEventListener('message', onMsg);
      ws.removeEventListener('close', onClose);
      err ? reject(err) : resolve(val);
    }
    function onMsg(ev) {
      if (typeof ev.data === 'string') {
        try { const m = JSON.parse(ev.data); if (m.t === 'error') finish(new Error(m.msg)); } catch { /* ignore */ }
        return;
      }
      finish(null, new Uint8Array(ev.data));
    }
    function onClose() { finish(new Error('Connection closed during handshake')); }
    ws.addEventListener('message', onMsg);
    ws.addEventListener('close', onClose);
  });

  const helloC = { v: 1, eph: b64encode(ephC), nonce: b64encode(nonceC), name };
  ws.send(concat(new Uint8Array([REC_HELLO_C]), enc.encode(JSON.stringify(helloC))));

  const rec = await hostRecord;
  if (rec[0] !== REC_HELLO_H) throw new Error('Unexpected handshake message');
  const hello = JSON.parse(dec.decode(rec.subarray(1)));
  const ephH = b64decode(hello.eph), nonceH = b64decode(hello.nonce);
  const pub = b64decode(hello.pub), sig = b64decode(hello.sig);
  if (hello.v !== 1 || ephH.length !== 65 || nonceH.length !== 32 || sig.length !== 64) {
    throw new Error('Malformed host hello');
  }
  const fingerprint = await mdpFingerprint(hello.pub);
  if (pinnedPub && !equalBytes(pub, b64decode(pinnedPub))) throw new KeyChangedError(fingerprint);
  if (serverPub && !equalBytes(pub, b64decode(serverPub))) throw new KeyChangedError(fingerprint);
  // Serverless mode: the ID is derived from the key, so a device can only
  // answer for its own ID (PROTOCOL_P2P.md section 1).
  if (expectedId && await mdpDeriveID(hello.pub) !== String(expectedId)) {
    throw new Error('The device that answered does not own this ID (possible impersonation).');
  }

  const th = await sha256(concat(enc.encode('MDP1'), ephC, ephH, nonceC, nonceH, await sha256(pub)));
  const hostKey = await subtle.importKey('spki', pub, { name: 'ECDSA', namedCurve: 'P-256' }, false, ['verify']);
  if (!await subtle.verify({ name: 'ECDSA', hash: 'SHA-256' }, hostKey, sig, th)) {
    throw new Error('Host signature is invalid');
  }

  const peer = await subtle.importKey('raw', ephH, { name: 'ECDH', namedCurve: 'P-256' }, false, []);
  const shared = await subtle.deriveBits({ name: 'ECDH', public: peer }, eph.privateKey, 256);
  const hk = await subtle.importKey('raw', shared, 'HKDF', false, ['deriveBits']);
  const okm = new Uint8Array(await subtle.deriveBits(
    { name: 'HKDF', hash: 'SHA-256', salt: th, info: enc.encode('MDP1 keys') }, hk, 512));
  const aes = (k, use) => subtle.importKey('raw', k, 'AES-GCM', false, [use]);
  const sendKey = await aes(okm.subarray(0, 32), 'encrypt');
  const recvKey = await aes(okm.subarray(32, 64), 'decrypt');
  return { channel: new MdpChannel(ws, sendKey, recvKey), hello, th, fingerprint };
}

function nonceFor(ctr) {
  const n = new Uint8Array(12);
  new DataView(n.buffer).setBigUint64(4, ctr);
  return n;
}

export class MdpChannel {
  constructor(ws, sendKey, recvKey) {
    this.ws = ws;
    this.sendKey = sendKey;
    this.recvKey = recvKey;
    this.sendCtr = 0n;
    this.recvCtr = 0n;
    this.sendChain = Promise.resolve();
    this.recvChain = Promise.resolve();
    this.closed = false;
    /** @type {(inner:number, payload:Uint8Array)=>void} */
    this.onmessage = () => {};
    /** @type {(err?:Error)=>void} */
    this.onclose = () => {};
    this._onMsg = (ev) => {
      if (typeof ev.data === 'string') {
        try { const m = JSON.parse(ev.data); if (m.t === 'error') this._fail(new Error(m.msg)); } catch { /* ignore */ }
        return;
      }
      const rec = new Uint8Array(ev.data);
      this.recvChain = this.recvChain.then(() => this._open(rec)).catch((e) => this._fail(e));
    };
    // Let records already received (e.g. auth_fail / bye right before the
    // host closes) be decrypted and delivered before reporting the close.
    this._onClose = () => { this.recvChain.then(() => this._fail(), () => this._fail()); };
    ws.addEventListener('message', this._onMsg);
    ws.addEventListener('close', this._onClose);
  }

  async _open(rec) {
    if (this.closed) return;
    const { public: open } = this.ws;                       // on a public broker anyone can inject records
    try { await this._decrypt(rec); } catch (e) { if (!open) throw e; }
  }

  async _decrypt(rec) {
    if (rec.length < 26 || rec[0] !== REC_SEALED) throw new Error('Bad record');
    const ctr = new DataView(rec.buffer, rec.byteOffset + 1, 8).getBigUint64(0);
    if (ctr !== this.recvCtr) throw new Error('Out-of-order record');
    let pt;
    try {
      pt = new Uint8Array(await subtle.decrypt(
        { name: 'AES-GCM', iv: nonceFor(ctr), additionalData: rec.subarray(0, 9) }, this.recvKey, rec.subarray(9)));
    } catch { throw new Error('Decryption failed'); }
    this.recvCtr++;
    this.onmessage(pt[0], pt.subarray(1));
  }

  _fail(err) {
    if (this.closed) return;
    this.closed = true;
    this.ws.removeEventListener('message', this._onMsg);
    this.ws.removeEventListener('close', this._onClose);
    try { this.ws.close(); } catch { /* ignore */ }
    this.onclose(err);
  }

  /**
   * Move the channel to another transport (e.g. from the MQTT signaling pipe
   * to the WebRTC data channel) keeping keys and counters. Only call when no
   * records are in flight on the old transport (PROTOCOL_P2P.md section 4).
   */
  rebind(ws) {
    this.ws.removeEventListener('message', this._onMsg);
    this.ws.removeEventListener('close', this._onClose);
    this.ws = ws;
    ws.addEventListener('message', this._onMsg);
    ws.addEventListener('close', this._onClose);
  }

  /** Seal and send. Returns a promise resolved once handed to the socket. */
  send(inner, payload) {
    if (this.closed) return Promise.reject(new Error('Channel closed'));
    const ctr = this.sendCtr++;
    const pt = new Uint8Array(1 + payload.length);
    pt[0] = inner;
    pt.set(payload, 1);
    this.sendChain = this.sendChain.then(async () => {
      if (this.closed) return;
      const hdr = new Uint8Array(9);
      hdr[0] = REC_SEALED;
      new DataView(hdr.buffer).setBigUint64(1, ctr);
      const ct = new Uint8Array(await subtle.encrypt(
        { name: 'AES-GCM', iv: nonceFor(ctr), additionalData: hdr }, this.sendKey, pt));
      this.ws.send(concat(hdr, ct));
    }).catch((e) => this._fail(e));
    return this.sendChain;
  }

  sendJSON(obj) { return this.send(INNER_JSON, enc.encode(JSON.stringify(obj))); }

  /** Bytes waiting in the socket buffer (for upload flow control). */
  get bufferedAmount() { return this.ws.bufferedAmount || 0; }

  close() { this._fail(); }
}

export function mdpDecodeJSON(payload) { return JSON.parse(dec.decode(payload)); }
