// Serverless P2P connect: signaling over public MQTT brokers, then a direct WebRTC data channel.
// Spec: docs/PROTOCOL_P2P.md. The MDP handshake/crypto lives in mdp.js and is unchanged; this
// module only provides "pipes" (WebSocket-shaped transports) for it.
import { mdpClientHandshake, mdpVerifyHostHello, INNER_JSON, mdpDecodeJSON } from './mdp.js';

const MAX_HELLO_CHECKS = 40;  // bound the verification work an attacker can trigger, without letting a few fakes end the attempt
import { mqttConnect, randomHex } from './mqtt.js';

export const DEFAULT_BROKERS = [
  'wss://broker.emqx.io:8084/mqtt',
  'wss://broker.hivemq.com:8884/mqtt',
  'wss://test.mosquitto.org:8081/mqtt',
];
export const DEFAULT_STUN = [
  'stun:stun.l.google.com:19302',
  'stun:stun.cloudflare.com:3478',
  'stun:stun1.l.google.com:19302',
];
export const DC_MAX_PAYLOAD = 16 * 1024;
export const DC_MAX_RECORD = 8 * 1024 * 1024;
const REC_HELLO_C = 1, REC_HELLO_H = 2, REC_SEALED = 0x10;
const MAX_SDP = 64 * 1024;
const OPEN_TIMEOUT_MS = 25000;
const ICE_GATHER_MS = 4000;
const ICE_DISCONNECT_MS = 8000;
export const ERR_DIRECT = 'Direct connection not possible between these two networks. Adding a TURN server in Settings can help.';

const dec = new TextDecoder();
const enc = new TextEncoder();

function concat(...parts) {
  let n = 0;
  for (const p of parts) n += p.length;
  const out = new Uint8Array(n);
  let o = 0;
  for (const p of parts) { out.set(p, o); o += p.length; }
  return out;
}

// ---------------------------------------------------------------- data-channel framing (spec section 4)
/** Split one MDP record into DC messages: flag(1) || payload(<=16 KiB). 0x00 whole, 0x01 more follow, 0x02 last. */
export function frameRecord(rec, maxPayload = DC_MAX_PAYLOAD) {
  if (rec.length > DC_MAX_RECORD) throw new RangeError('Record too large');
  if (rec.length <= maxPayload) return [concat(Uint8Array.of(0x00), rec)];
  const out = [];
  for (let o = 0; o < rec.length; o += maxPayload) {
    const end = Math.min(rec.length, o + maxPayload);
    out.push(concat(Uint8Array.of(end === rec.length ? 0x02 : 0x01), rec.subarray(o, end)));
  }
  return out;
}

/** Reassembles DC messages into records. push() returns the record, or null while a fragmented record is incomplete. Throws on protocol errors. */
export class Reassembler {
  constructor(maxRecord = DC_MAX_RECORD, maxPayload = DC_MAX_PAYLOAD) {
    this.maxRecord = maxRecord;
    this.maxPayload = maxPayload;
    this.parts = [];
    this.size = 0;
  }
  push(msg) {
    if (!(msg instanceof Uint8Array) || msg.length < 1) throw new Error('Empty data-channel message');
    if (msg.length - 1 > this.maxPayload) throw new Error('Data-channel payload too large');
    const flag = msg[0];
    if (flag === 0x00) {
      if (this.parts.length) throw new Error('Unexpected whole record inside a fragmented one');
      return msg.slice(1);
    }
    if (flag !== 0x01 && flag !== 0x02) throw new Error('Bad data-channel flag');
    this.size += msg.length - 1;
    if (this.size > this.maxRecord) throw new Error('Record exceeds 8 MiB');
    this.parts.push(msg.subarray(1));
    if (flag === 0x01) return null;
    const out = new Uint8Array(this.size);
    let o = 0;
    for (const p of this.parts) { out.set(p, o); o += p.length; }
    this.parts = [];
    this.size = 0;
    return out;
  }
}

// ---------------------------------------------------------------- envelopes (spec section 2)
/** client -> host inbox: sid(16) || replyLen(1) || replyTopic || record */
export function buildClientEnvelope(sid, replyTopic, record) {
  const t = enc.encode(replyTopic);
  if (sid.length !== 16 || t.length > 255) throw new RangeError('bad envelope');
  return concat(sid, Uint8Array.of(t.length), t, record);
}
/** host -> client inbox: sid(16) || record. Returns null when malformed. */
export function parseHostEnvelope(payload) {
  if (payload.length < 17) return null;
  return { sid: payload.subarray(0, 16), record: payload.slice(16) };
}
function sameBytes(a, b) {
  if (a.length !== b.length) return false;
  let d = 0;
  for (let i = 0; i < a.length; i++) d |= a[i] ^ b[i];
  return d === 0;
}

// ---------------------------------------------------------------- pipe plumbing
/** Tiny WebSocket-shaped event hub: 'message' ({data:ArrayBuffer}) and 'close'. */
class PipeBase {
  constructor() { this.l = { message: new Set(), close: new Set() }; this.queue = []; this.closedEmitted = false; this.quiet = false; }
  addEventListener(type, fn) {
    if (!this.l[type]) return;
    this.l[type].add(fn);
    if (type === 'message' && this.queue.length) {          // deliver what arrived before anyone listened
      const q = this.queue; this.queue = [];
      for (const rec of q) this._emitMessage(rec);
    }
  }
  removeEventListener(type, fn) { if (this.l[type]) this.l[type].delete(fn); }
  _emitMessage(rec) {
    if (!this.l.message.size) { if (this.queue.length < 64) this.queue.push(rec); return; }
    for (const fn of [...this.l.message]) { try { fn({ data: rec.buffer }); } catch { /* listener errors are theirs */ } }
  }
  _emitClose() {
    if (this.closedEmitted || this.quiet) return;
    this.closedEmitted = true;
    for (const fn of [...this.l.close]) { try { fn({}); } catch { /* ignore */ } }
  }
  get bufferedAmount() { return 0; }
}

/**
 * Fan-out signaling pipe over several MQTT brokers (spec section 2, "Racing brokers").
 * The handshake sees one WebSocket-like pipe: send(HELLO_C) goes to every broker, the first
 * HELLO_H wins and locks the pipe to that broker; afterwards only the locked broker is used.
 */
class SignalPipe extends PipeBase {
  constructor(id, brokers, hooks) {
    super();
    this.sid = globalThis.crypto.getRandomValues(new Uint8Array(16));
    this.replyTopic = 'mydesk/v1/c/' + randomHex(16);
    this.hostTopic = 'mydesk/v1/h/' + id;
    this.id = id;
    this.helloCRec = null;           // our raw HELLO_C, to verify answers against
    this.checks = 0;                 // candidate answers so far (bounded)
    this.verifying = Promise.resolve();
    this.public = true;              // MdpChannel ignores records it can't open here
    this.hooks = hooks;                 // {onHelloH(), fail(err)}
    this.slots = brokers.map((url) => ({ url, client: null, ready: false }));
    this.locked = -1;
    this.pub = null;
    this.helloC = null;
    this.stopped = false;
    this.pendingConnects = this.slots.length;
    this.anyReady = false;
    this.slots.forEach((s, i) => this._open(s, i));
  }

  _open(slot, i) {
    mqttConnect(slot.url, {
      timeoutMs: 10000,
      onMessage: (topic, payload) => this._onBroker(i, topic, payload),
      onClose: () => { slot.ready = false; if (this.locked === i && !this.stopped) this._emitClose(); },
    }).then(async (client) => {
      if (this.stopped) { client.close(); return; }
      slot.client = client;
      await client.subscribe(this.replyTopic);
      if (this.stopped) return;
      slot.ready = true;
      this.anyReady = true;
      if (this.helloC && this.locked < 0) this._pub(slot, this.hostTopic, this.helloC);
    }).catch(() => { /* this broker is unusable; others may work */ }).finally(() => {
      this.pendingConnects--;
      if (!this.anyReady && this.pendingConnects === 0 && !this.stopped) this.hooks.fail(new Error('Cannot reach any broker. Check your internet connection or the broker list in Settings.'));
    });
  }

  _pub(slot, topic, bytes) {
    try { slot.client.publish(topic, bytes); } catch { /* broker went away */ }
  }

  _onBroker(i, topic, payload) {
    if (this.stopped || topic !== this.replyTopic) return;
    const env = parseHostEnvelope(payload);
    if (!env || !sameBytes(env.sid, this.sid)) return;       // not ours
    const rec = env.record;
    if (rec[0] === REC_HELLO_H) {
      // Anyone on a public broker can answer first, so only a hello that
      // proves ownership of this ID (derived key + valid signature) counts.
      if (!this.helloCRec || this.checks >= MAX_HELLO_CHECKS) return;
      this.checks++;
      this.verifying = this.verifying.then(() => (this.stopped ? null : mdpVerifyHostHello(this.helloCRec, rec, this.id, this.hooks.pinnedPub))).then((pub) => {
        if (!pub || this.stopped) return;                   // forged/garbage: ignore
        if (this.pub === null) {
          this.pub = pub;
          this.locked = i;
          this.hooks.onHelloH();
          this._emitMessage(rec);
        } else if (pub !== this.pub) {
          this.hooks.fail(new Error('Two devices proved ownership of this ID — possible impersonation. Connection aborted.'));
        }
      });
    } else if (rec[0] === REC_SEALED && i === this.locked) {
      this._emitMessage(rec);
    }
  }

  send(rec) {
    if (this.stopped) throw new Error('Connection closed');
    if (this.locked < 0) {
      if (rec[0] !== REC_HELLO_C) throw new Error('Not connected');
      this.helloCRec = rec.slice();
      this.helloC = buildClientEnvelope(this.sid, this.replyTopic, rec);
      for (const s of this.slots) if (s.ready) this._pub(s, this.hostTopic, this.helloC);
      return;
    }
    const s = this.slots[this.locked];
    if (!s.ready) throw new Error('Broker connection closed');
    s.client.publish(this.hostTopic, buildClientEnvelope(this.sid, this.replyTopic, rec));
  }

  /** Stop everything (MQTT is no longer needed). Does not notify listeners. */
  shutdown() {
    this.stopped = true;
    this.quiet = true;
    for (const s of this.slots) { if (s.client) s.client.close(); s.ready = false; }
  }
  close() { this.shutdown(); }
}

/** WebSocket-shaped wrapper around an RTCDataChannel with the framing of spec section 4. */
class DcPipe extends PipeBase {
  constructor(pc, dc) {
    super();
    this.pc = pc;
    this.dc = dc;
    this.re = new Reassembler();
    this.discTimer = null;
    this.opened = new Promise((resolve, reject) => { this._opened = resolve; this._openFail = reject; });
    this.opened.catch(() => {});
    dc.binaryType = 'arraybuffer';
    dc.onopen = () => this._opened();
    dc.onclose = () => { this._openFail(new Error(ERR_DIRECT)); this._die(); };
    dc.onerror = () => { /* followed by close */ };
    dc.onmessage = (ev) => {
      if (!(ev.data instanceof ArrayBuffer)) { this._die(); return; }
      let rec;
      try { rec = this.re.push(new Uint8Array(ev.data)); } catch { this._die(); return; }
      if (rec) this._emitMessage(rec);
    };
    const onState = () => {
      const s = pc.iceConnectionState, c = pc.connectionState;
      if (s === 'failed' || s === 'closed' || c === 'failed' || c === 'closed') {
        this._openFail(new Error(ERR_DIRECT));
        this._die();
      } else if (s === 'disconnected' || c === 'disconnected') {
        if (!this.discTimer) this.discTimer = setTimeout(() => this._die(), ICE_DISCONNECT_MS);
      } else if (this.discTimer) { clearTimeout(this.discTimer); this.discTimer = null; }
    };
    pc.oniceconnectionstatechange = onState;
    pc.onconnectionstatechange = onState;
  }

  _die() {
    if (this.discTimer) { clearTimeout(this.discTimer); this.discTimer = null; }
    try { this.dc.close(); } catch { /* ignore */ }
    try { this.pc.close(); } catch { /* ignore */ }
    this._emitClose();
  }

  send(rec) {
    if (this.dc.readyState !== 'open') throw new Error('Channel closed');
    for (const f of frameRecord(rec)) this.dc.send(f);
  }
  get bufferedAmount() { return this.dc.bufferedAmount || 0; }
  close() { this._die(); }
}

function withTimeout(p, ms, message) {
  let t;
  const timeout = new Promise((_, rej) => { t = setTimeout(() => rej(new Error(message)), ms); });
  return Promise.race([p, timeout]).finally(() => clearTimeout(t));
}

function waitIceComplete(pc) {
  return new Promise((resolve) => {
    if (pc.iceGatheringState === 'complete') { resolve(); return; }
    const t = setTimeout(done, ICE_GATHER_MS);
    function done() { clearTimeout(t); pc.removeEventListener('icegatheringstatechange', onChange); resolve(); }
    function onChange() { if (pc.iceGatheringState === 'complete') done(); }
    pc.addEventListener('icegatheringstatechange', onChange);
  });
}

/**
 * Connect to device `id`. Resolves once the WebRTC data channel is open and the MdpChannel is
 * rebound to it; the caller then performs auth (PROTOCOL_V2 B3) exactly as before.
 * @returns {Promise<{channel:any, hello:any, th:Uint8Array, fingerprint:string, video:MediaStreamTrack|null, videoRx:RTCRtpReceiver|null, audio:MediaStreamTrack|null, close:()=>void}>}
 */
export async function connectP2P(id, { name = 'MyDesk web client', pinnedPub = null, brokers = DEFAULT_BROKERS, iceServers, onStatus = () => {}, signal } = {}) {
  if (!/^[1-9]\d{9}$/.test(String(id))) throw new Error('Invalid device ID');
  if (typeof RTCPeerConnection === 'undefined') throw new Error('This browser does not support WebRTC.');
  if (!brokers || !brokers.length) throw new Error('No brokers configured. Add one in Settings.');
  const ice = iceServers && iceServers.length ? iceServers : [{ urls: DEFAULT_STUN }];

  let failFn;
  const guard = new Promise((_, rej) => { failFn = rej; });
  guard.catch(() => {});
  const race = (p) => Promise.race([p, guard]);

  let pc = null, dcPipe = null, channel = null, finished = false;
  const sig = new SignalPipe(String(id), brokers, {
    pinnedPub,
    onHelloH: () => onStatus('Securing…'),
    fail: (e) => failFn(e),
  });
  const cleanup = () => {
    sig.shutdown();
    if (!finished) {
      if (dcPipe) dcPipe.close(); else if (pc) { try { pc.close(); } catch { /* ignore */ } }
      if (channel) channel.close();
    }
  };
  const onAbort = () => failFn(new Error('Cancelled'));
  if (signal) { if (signal.aborted) onAbort(); else signal.addEventListener('abort', onAbort, { once: true }); }

  try {
    onStatus('Finding device…');
    const hs = await race(mdpClientHandshake(sig, { expectedId: String(id), pinnedPub: pinnedPub || null, name, timeoutMs: 25000 }));
    channel = hs.channel;
    // While signaling, a lost MQTT link is fatal for this attempt.
    const dead = new Promise((_, rej) => { channel.onclose = (e) => rej(e || new Error('Connection closed')); });
    dead.catch(() => {});
    const race2 = (p) => Promise.race([p, guard, dead]);

    onStatus('Connecting directly…');
    pc = new RTCPeerConnection({ iceServers: ice });
    const dc = pc.createDataChannel('mydesk', { ordered: true });
    dcPipe = new DcPipe(pc, dc);
    // Ask for the screen as a video track; a host without it answers inactive and sends JPEG frames.
    let video = null, videoRx = null, audio = null;
    if (pc.addTransceiver) {
      try { pc.addTransceiver('video', { direction: 'recvonly' }); pc.addTransceiver('audio', { direction: 'recvonly' }); } catch { /* data channel only */ }
    }
    pc.ontrack = (e) => {
      if (e.track.kind === 'audio') { audio = e.track; return; }
      video = e.track; videoRx = e.receiver;
      // Show frames as they come. The second name is what browsers and WebViews before Chrome 124 know.
      for (const k of ['jitterBufferTarget', 'playoutDelayHint']) { try { e.receiver[k] = 0; } catch { /* default buffering */ } }
    };

    const answer = new Promise((resolve) => {
      channel.onmessage = (inner, payload) => {
        if (inner !== INNER_JSON) return;
        let m;
        try { m = mdpDecodeJSON(payload); } catch { return; }
        if (m && m.t === 'rtc_answer' && typeof m.sdp === 'string' && m.sdp.length <= MAX_SDP) resolve(m.sdp);
      };
    });

    const offer = await pc.createOffer();
    // browsers play received Opus in mono unless our own description asks for stereo
    await race2(pc.setLocalDescription({ type: 'offer', sdp: offer.sdp.replace(/useinbandfec=1/g, 'useinbandfec=1;stereo=1') }));
    await race2(waitIceComplete(pc));
    const sdp = pc.localDescription && pc.localDescription.sdp;
    if (!sdp) throw new Error('Could not create a WebRTC offer.');
    await race2(channel.sendJSON({ t: 'rtc_offer', sdp }));

    const deadline = Date.now() + OPEN_TIMEOUT_MS;
    const answerSdp = await race2(withTimeout(answer, OPEN_TIMEOUT_MS, 'The device did not answer the direct-connection request.'));
    sig.quiet = true;                                   // from here a dropped broker link no longer matters
    channel.onmessage = () => {};
    channel.onclose = () => {};
    await race(pc.setRemoteDescription({ type: 'answer', sdp: answerSdp }));
    await race(withTimeout(dcPipe.opened, Math.max(1000, deadline - Date.now()), ERR_DIRECT));

    channel.rebind(dcPipe);
    finished = true;
    sig.shutdown();
    return { channel, hello: hs.hello, th: hs.th, fingerprint: hs.fingerprint, video, videoRx, audio, stats: () => pc.getStats(), close: () => channel.close() };
  } catch (e) {
    cleanup();
    throw e;
  } finally {
    if (signal) signal.removeEventListener('abort', onAbort);
  }
}
