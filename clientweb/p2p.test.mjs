// Unit tests: DC framing, envelopes, MQTT packet helpers. Run: node p2p.test.mjs
import assert from 'node:assert/strict';
import { frameRecord, Reassembler, buildClientEnvelope, parseHostEnvelope, DC_MAX_PAYLOAD, DC_MAX_RECORD } from './p2p.js';
import {
  encodeVarint, encodeConnect, encodeSubscribe, encodePublish, encodePingreq, MqttParser, decodePublish, MAX_PACKET,
  T_CONNECT, T_SUBSCRIBE, T_PUBLISH, T_PINGREQ,
} from './mqtt.js';

const rnd = (n) => { const b = new Uint8Array(n); for (let i = 0; i < n; i += 65536) crypto.getRandomValues(b.subarray(i, Math.min(n, i + 65536))); return b; };
const eq = (a, b) => assert.ok(Buffer.from(a).equals(Buffer.from(b)));

function roundTrip(n) {
  const rec = rnd(n);
  const frames = frameRecord(rec);
  for (const f of frames) assert.ok(f.length - 1 <= DC_MAX_PAYLOAD);
  const re = new Reassembler();
  let out = null, got = 0;
  frames.forEach((f, i) => {
    const r = re.push(f);
    if (r) { out = r; got++; assert.equal(i, frames.length - 1); }
  });
  assert.equal(got, 1);
  eq(out, rec);
  return frames;
}

// framing
assert.deepEqual(roundTrip(0).map((f) => f[0]), [0x00]);
assert.deepEqual(roundTrip(1).map((f) => f[0]), [0x00]);
assert.deepEqual(roundTrip(DC_MAX_PAYLOAD).map((f) => f[0]), [0x00]);            // exactly 16 KiB: single message
assert.deepEqual(roundTrip(DC_MAX_PAYLOAD + 1).map((f) => f[0]), [0x01, 0x02]);
assert.deepEqual(roundTrip(DC_MAX_PAYLOAD * 3).map((f) => f[0]), [0x01, 0x01, 0x02]);
roundTrip(100000);
const big = roundTrip(DC_MAX_RECORD);                                             // exactly 8 MiB is allowed
assert.equal(big.length, DC_MAX_RECORD / DC_MAX_PAYLOAD);
assert.throws(() => frameRecord(new Uint8Array(DC_MAX_RECORD + 1)), RangeError);

// reassembler limits and protocol errors
{
  const re = new Reassembler();
  const chunk = new Uint8Array(1 + DC_MAX_PAYLOAD); chunk[0] = 0x01;
  let err = null;
  try { for (let i = 0; i <= DC_MAX_RECORD / DC_MAX_PAYLOAD; i++) re.push(chunk); } catch (e) { err = e; }
  assert.ok(err && /8 MiB/.test(err.message));
}
assert.throws(() => new Reassembler().push(new Uint8Array(0)));
assert.throws(() => new Reassembler().push(Uint8Array.of(0x07, 1)));
assert.throws(() => new Reassembler().push(new Uint8Array(2 + DC_MAX_PAYLOAD)));
{
  const re = new Reassembler();
  re.push(Uint8Array.of(0x01, 1, 2));
  assert.throws(() => re.push(Uint8Array.of(0x00, 9)));                            // whole record inside a fragmented one
}

// envelopes
{
  const sid = rnd(16), rec = Uint8Array.of(1, 2, 3);
  const env = buildClientEnvelope(sid, 'mydesk/v1/c/abcd', rec);
  eq(env.subarray(0, 16), sid);
  assert.equal(env[16], 16);
  eq(env.subarray(17, 33), Buffer.from('mydesk/v1/c/abcd'));
  eq(env.subarray(33), rec);
  const h = parseHostEnvelope(Buffer.concat([sid, rec]));
  eq(h.sid, sid); eq(h.record, rec);
  assert.equal(parseHostEnvelope(new Uint8Array(16)), null);
}

// MQTT encoding
assert.deepEqual([...encodeVarint(0)], [0]);
assert.deepEqual([...encodeVarint(127)], [127]);
assert.deepEqual([...encodeVarint(128)], [0x80, 0x01]);
assert.deepEqual([...encodeVarint(16383)], [0xff, 0x7f]);
assert.deepEqual([...encodeVarint(16384)], [0x80, 0x80, 0x01]);
assert.deepEqual([...encodeVarint(268435455)], [0xff, 0xff, 0xff, 0x7f]);
assert.throws(() => encodeVarint(268435456));
{
  const c = encodeConnect('cid', 30);
  assert.equal(c[0], T_CONNECT << 4);
  eq(c.subarray(2, 12), Uint8Array.of(0, 4, 0x4d, 0x51, 0x54, 0x54, 4, 0x02, 0, 30));   // "MQTT", level 4, clean session, keepalive
  eq(c.subarray(12), Uint8Array.of(0, 3, 0x63, 0x69, 0x64));
  const s = encodeSubscribe(7, ['a/b']);
  eq(s, Uint8Array.of((T_SUBSCRIBE << 4) | 2, 8, 0, 7, 0, 3, 0x61, 0x2f, 0x62, 0));
  eq(encodePingreq(), Uint8Array.of(T_PINGREQ << 4, 0));
}

// publish round trip through the parser with arbitrary chunking
{
  const payloads = [new Uint8Array(0), rnd(5), rnd(300), rnd(70000)];
  const stream = Buffer.concat(payloads.map((p, i) => encodePublish('t/' + i, p, i === 1)));
  for (const step of [1, 3, 7, 1000, stream.length]) {
    const parser = new MqttParser();
    const got = [];
    for (let o = 0; o < stream.length; o += step) got.push(...parser.push(new Uint8Array(stream.subarray(o, o + step))));
    assert.equal(got.length, payloads.length);
    got.forEach((p, i) => {
      assert.equal(p.type, T_PUBLISH);
      const m = decodePublish(p.flags, p.body);
      assert.equal(m.topic, 't/' + i);
      assert.equal(m.retain, i === 1);
      assert.equal(m.qos, 0);
      eq(m.payload, payloads[i]);
    });
  }
}
// several packets in one chunk + trailing partial
{
  const a = encodePublish('x', Uint8Array.of(1)), b = encodePublish('y', Uint8Array.of(2));
  const parser = new MqttParser();
  const all = Buffer.concat([a, b, a.subarray(0, 3)]);
  assert.equal(parser.push(new Uint8Array(all)).length, 2);
  assert.equal(parser.push(new Uint8Array(a.subarray(3))).length, 1);
}
// limits
assert.throws(() => new MqttParser().push(Uint8Array.of(0x30, 0xff, 0xff, 0xff, 0xff, 0x01)));          // varint too long
assert.throws(() => new MqttParser().push(Uint8Array.of(0x30, 0x81, 0x80, 0x40)), /too large/);   // 1 MiB + 1

// signalling over public brokers: injected records are ignored, on a direct channel they still end it
{
  const { MdpChannel, INNER_JSON } = await import('./mdp.js');
  const key = async (use) => crypto.subtle.importKey('raw', new Uint8Array(32).fill(7), 'AES-GCM', false, [use]);
  for (const open of [true, false]) {
    const ws = Object.assign(new EventTarget(), { public: open, sent: [], send(r) { this.sent.push(r); }, close() {} });
    const inject = (rec) => ws.dispatchEvent(Object.assign(new Event('message'), { data: rec.slice().buffer }));
    const ch = new MdpChannel(ws, await key('encrypt'), await key('decrypt'));
    let got = 0, closed = false;
    ch.onmessage = () => { got++; };
    ch.onclose = () => { closed = true; };
    await ch.send(INNER_JSON, Uint8Array.of(1, 2, 3));
    const good = ws.sent[0], bad = good.slice(), late = good.slice();
    bad[12] ^= 1; late[8] = 9;
    for (const r of [bad, late, rnd(5), good]) inject(r);
    await new Promise((r) => { setTimeout(r, 50); });
    assert.deepEqual([got, closed], open ? [1, false] : [0, true]);
  }
}
console.log('injected records: passed');
