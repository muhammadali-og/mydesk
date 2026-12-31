// Online or offline, asked of several brokers. Run: node presence.test.mjs
import assert from 'node:assert/strict';
import { createPresence } from './presence.js';

const A = '1234567890', B = '2345678901', one = new Uint8Array([0x31]), zero = new Uint8Array([0x30]);
const tick = (ms = 5) => new Promise((r) => setTimeout(r, ms));
const brokers = {};
const connect = async (url, o) => {
  if (url === 'down') throw new Error('no way through');
  const c = { subs: [], closed: false, say: (id, v) => o.onMessage('mydesk/v1/p/' + id, v), drop: () => o.onClose(), subscribe: async (t) => { c.subs.push(...t); }, close() { c.closed = true; } };
  return (brokers[url] = c);
};
let now = {};
const p = createPresence({ getBrokers: () => ['down', 'a', 'b'], onUpdate: (o) => { now = o; }, connect });
p.start([A, B, 'junk']);
await tick();
assert.equal(brokers.a.subs.length, 2);
brokers.a.say(A, zero);                          // out of date there
assert.equal(now[A], undefined, 'offline is not said while another broker may know better');
brokers.b.say(A, one);
assert.equal(now[A], true);
brokers.a.say(B, zero); brokers.b.say(B, zero);
assert.equal(now[B], false);
brokers.b.drop();                                // what it said no longer counts, but it may come back
assert.equal(now[A], undefined);
brokers.a.say(A, one);
assert.equal(now[A], true);
brokers.a.say('9999999999', one);                // nobody asked
assert.deepEqual(Object.keys(now), [A]);
await tick(1100);
assert.equal(brokers.b.subs.length, 2, 'the lost one is asked again');
brokers.a.drop();
brokers.b.say(B, zero);
assert.equal(now[B], undefined, 'the others may still answer');
await tick(2800);
assert.equal(now[B], false, 'a silent broker does not hold it up for long');
p.stop();
assert.ok(brokers.b.closed);
console.log('presence tests passed');
process.exit(0);
