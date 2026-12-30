// The view of a device must never change between versions, or it would look like another device. Run: node place.test.mjs
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { traits, words, scene, master } from './place.js';

assert.deepEqual(traits('3F9A 1C07 E2B4 58D6 9A21'), { land: 7, pal: 8, mark: 2, flip: 0 });
assert.equal(words('3F9A 1C07 E2B4 58D6 9A21'), 'an olive river with a house on the right');
assert.equal(words('0500 0300 0000'), 'blue fields with a lighthouse on the right');
assert.equal(words('0200 0100 0401'), 'a teal sea with a tent on the left');
for (const bad of ['', null, undefined, 'x', '3F9A', '3F9A 1C07 zzzz']) { assert.equal(traits(bad), null); assert.equal(words(bad), ''); assert.match(scene(bad, 90, 60), /class="fog"/); }
// Every view can be drawn, day and night, and the drawings themselves stay as they are.
const all = [];
for (let l = 0; l < 8; l++) for (let m = 0; m < 8; m++) { const fp = '0' + l + '000' + ((l + m) % 12).toString(16) + '000' + m + '00'; all.push(scene(fp, 284, 112), scene(fp, 44, 44, { night: true, lamp: true }), master(fp, false)); }
assert.ok(all.every((s) => !/NaN|undefined|fog/.test(s)));
const drawn = createHash('sha256').update(all.join('')).digest('hex').slice(0, 12);
assert.equal(drawn, '74c89f809732', 'the drawings changed: people would no longer recognise their devices');
console.log('place.test.mjs ok');
