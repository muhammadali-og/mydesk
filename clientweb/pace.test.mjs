// node pace.test.mjs: a file on a 5 Mbit/s line leaves room for the mouse
import assert from 'node:assert/strict';
import { Pace } from './pace.js';

const p = new Pace(), mbit = 5, rtt = 60, answers = [], waits = [];
let now = 0, free = 0, n = 0, bytes = 0;
while (now < 20000) {
  if (!p.full) {
    const size = p.chunk;
    p.send(size, now);
    free = Math.max(free, now) + size * 8 / mbit / 1000;
    answers.push([free + rtt, ++n]);
    if (now > 5000) { bytes += size; waits.push(free - now); }
    continue;
  }
  const [at, k] = answers.shift();
  now = at; p.ack(k, now);
}
waits.sort((a, b) => a - b);
assert.ok(waits[Math.floor(waits.length * 0.95)] < 170, 'a mouse move waits too long');
assert.ok(bytes * 8 / 15000 / 1000 > mbit * 0.85, 'the line isn\u2019t used');
assert.equal(p.acked + answers.length, n);
const f = p.flight; p.ack(p.acked); p.ack(0); assert.equal(p.flight, f);   // the same answer again

const q = new Pace();                     // the way becomes longer in the middle of a file: it must not stay slow
for (let i = 0, at = 0, k = 0; i < 400; i++) {
  while (!q.full) { q.send(q.chunk, at); k++; }
  at += i < 100 ? 20 : 200;
  q.ack(k, at);
}
assert.ok(q.window >= 1024 * 1024, 'still slow: ' + q.window);
console.log('pace ok');
