// Clipboard and file transfers of the viewer, on a stand-in page: node clientweb/clip.test.mjs
import assert from 'node:assert/strict';

const node = () => {
  const n = {
    style: {}, dataset: {}, classList: { add() {}, remove() {}, toggle() {} }, children: [], hidden: false, text: '', on: {},
    appendChild(c) { this.children.push(c); c.parent = this; return c; }, setAttribute() {}, addEventListener(t, f) { this.on[t] = f; },
    remove() { if (this.parent) this.parent.children = this.parent.children.filter((c) => c !== this); },
  };
  Object.defineProperty(n, 'textContent', { get: () => n.text, set(v) { n.text = v; n.children.length = 0; } });
  Object.defineProperty(n, 'firstChild', { get: () => ({ remove() { n.children.shift(); } }) });
  return n;
};
const nodes = {}, onWindow = {}, mem = {};
const toasts = [];
nodes.toasts = node();
nodes.toasts.appendChild = (t) => { toasts.push(t.textContent); return t; };
globalThis.document = { getElementById: (i) => (nodes[i] ||= node()), createElement: node, body: node(), hasFocus: () => true };
globalThis.window = { addEventListener(t, f) { onWindow[t] = f; } };
globalThis.localStorage = { getItem: (k) => mem[k] ?? null, setItem(k, v) { mem[k] = v; }, removeItem(k) { delete mem[k]; } };
let local = '';                                          // a browser's clipboard
Object.defineProperty(globalThis, 'navigator', { value: { clipboard: { writeText: async (t) => { local = t; } } }, configurable: true });

const files = await import('./files.js');
const clip = await import('./clipsync.js');
const { setSaver } = await import('./util.js');
const tick = (ms = 5) => new Promise((r) => setTimeout(r, ms));
const file = (n) => new File(['0123456789'], n);
const paste = (text, list = []) => ({ getData: () => text, files: list, items: [] });
const CAPS = { clipfiles: true, downloads: true, clipfolders: true, clipnews: true };
let sent = [], fs = [], perm;
clip.bind({ send: (o) => { sent.push(o); return true; }, perm: () => perm, host: () => 'H' });
const channel = (log) => ({ sendJSON: (o) => log.push(o), sendChunk() {} });
/** A new session. native: the app's own clipboard. */
async function session(native = null) {
  perm = { clipboard: true, files: true, input: true };
  sent = []; fs = []; toasts.length = 0; local = 'local';
  clip.setNative(native);
  files.reset(); clip.reset();
  await tick();
  files.bind(channel(fs));
  clip.setCaps(CAPS);
  await tick();
}
const cards = () => nodes.xfers.children.map((row) => row.children[0].children[1].textContent);
const press = (label) => nodes.xfers.children.flatMap((row) => row.children).findLast((b) => b.textContent === label).on.click();
/** The device there sends the file last asked for: `give` of its `size` bytes. */
async function serve(size, give = size) {
  const { rid } = fs.findLast((m) => m.t === 'fs_get');
  files.onJSON({ t: 'fs_get_r', rid, size });
  const chunk = new Uint8Array(4 + give);
  new DataView(chunk.buffer).setUint32(0, rid, true);
  files.onChunk(chunk);
  files.onJSON({ t: 'fs_end', rid });
  await tick();
}
const texts = () => sent.filter((m) => m.t === 'clipset').map((m) => m.text);

// what was queued on one connection never runs on another
{
  await session();
  const first = files.uploadAll('@downloads', [file('1'), file('2')]), second = files.uploadAll('@downloads', [file('3')]);
  const got = files.fetchBlob('C:\\a', 'a').then(() => 'arrived', () => 'failed');
  await tick();
  const other = [];
  files.reset(); files.bind(channel(other));
  await tick(20);
  assert.deepEqual([await first, await second, await got], [false, false, 'failed']);
  assert.deepEqual(other, []);
  assert.deepEqual(fs.filter((m) => m.t === 'fs_put').map((m) => m.name), ['1']);
  const again = files.uploadAll('@downloads', [file('4')]);   // and the new one works
  await tick();
  files.onJSON({ t: 'fs_done', rid: other[0].rid });
  assert.equal(await again, true);
}

// files that don't arrive: the paste key stays here, and one message says why
{
  await session();
  const p = clip.beforePaste(paste('', [file('big')]));
  await tick();
  files.onJSON({ t: 'fs_err', rid: fs[0].rid, error: 'disk full' });
  assert.equal(await p, false);
  assert.equal(toasts.filter((t) => /Not pasted/.test(t)).length, 1);
  const slow = file('slow'), first = clip.beforePaste(paste('', [slow])), again = clip.beforePaste(paste('', [slow]));   // Ctrl+V twice: sent and pasted once
  await tick();
  assert.equal(fs.filter((m) => m.name === 'slow').length, 1);
  files.onJSON({ t: 'fs_done', rid: fs.at(-1).rid });
  assert.deepEqual([await first, await again], [true, false]);
  const long = files.uploadAll('@downloads', [file('long')]), one = file('one');   // cancelled while it waited behind another copy: Ctrl+V starts anew
  clip.beforePaste(paste('', [one])); await tick(); press('Cancel');
  const anew = clip.beforePaste(paste('', [one])); await tick();
  files.onJSON({ t: 'fs_done', rid: fs.at(-1).rid }); await long; await tick();
  files.onJSON({ t: 'fs_done', rid: fs.at(-1).rid });
  assert.equal(await anew, true);
  assert.equal(fs.filter((m) => m.name === 'one').length, 1);
  const before = fs.length;
  assert.equal(await clip.beforePaste(paste('', Array(2001).fill(one))), false);
  assert.equal(fs.length, before); assert.match(toasts.at(-1), /more than 2000/);
  clip.reset(); clip.setCaps(CAPS);
  perm.files = false; toasts.length = 0;
  assert.equal(await clip.beforePaste(paste('', [file('big')])), false);
  assert.equal(toasts.length, 1);
  assert.notEqual(await clip.beforePaste(paste('text', [file('image.png')])), false);   // its text can still go
  assert.deepEqual(texts(), ['text']);
}

// two copies there within one round trip: the last one wins
{
  await session();
  clip.changedThere(); clip.changedThere();
  await clip.onClip({ text: 'old' }); await clip.onClip({ text: 'new' });
  assert.equal(local, 'new');
  clip.ask(true); await clip.onClip({ text: 'only shown' });
  assert.equal(local, 'new');
}

// Ctrl+C twice with nothing selected there: what was copied here still goes there
{
  await session();
  clip.copiedThere(); await tick(100); clip.copiedThere();
  await clip.beforePaste(paste('mine')); assert.deepEqual(texts(), []);
  await tick(1600);
  await clip.beforePaste(paste('mine')); assert.deepEqual(texts(), ['mine']);
}

// a password copied there: not fetched, not overwritten, and mentioned only when asked for
{
  await session();
  clip.changedThere(true);
  await clip.beforePaste(paste('older')); assert.deepEqual(sent, []);
  assert.deepEqual(toasts, []);
  clip.ask(true); await clip.onClip({ text: '', hidden: true });
  assert.deepEqual(toasts, ['The clipboard there is hidden (a password)']);
  assert.equal(local, 'local');
  clip.resumed();                                        // the same session on a new connection still knows it
  await clip.beforePaste(paste('older')); assert.deepEqual(texts(), []);
}

// a device that lists one size and sends another, or lists nonsense
{
  let wrote = 0;
  const pc = { seq: async () => 1, begin: async () => ({ id: 1 }), newFile: async () => {}, data: async (_, b) => { wrote += b.length; }, commit: async () => ({ seq: 2 }), cancel: async () => {} };
  for (const size of [11, -1, NaN, '5', undefined]) {
    await session(pc);
    clip.changedThere(); clip.onClip({ text: '', files: [{ name: 'a', size: 10 }] });
    await tick();
    const { rid } = fs.find((m) => m.t === 'fs_get');
    files.onJSON({ t: 'fs_get_r', rid, size });
    const chunk = new Uint8Array(4 + 11); new DataView(chunk.buffer).setUint32(0, rid, true);
    files.onChunk(chunk);
    await tick();
    assert.equal(wrote, 0, 'size ' + size);
    assert.ok(fs.some((m) => m.t === 'fs_cancel' && m.rid === rid));
  }
  for (const size of [-1e9, NaN, '5', undefined]) {
    await session(pc);
    clip.changedThere(); clip.onClip({ text: '', files: [{ name: 'a', size }, { name: 'b', size: 10 }] });
    await tick();
    assert.ok(!fs.some((m) => m.t === 'fs_get'), 'listed ' + size);
  }
}

// the Android app's clipboard: text, with a number that changes with every copy
{
  let seq = 1, text = 'before', secret = false;
  const phone = {
    seq: async () => seq, read: async (all) => ({ seq, text: secret && !all ? '' : text }),
    setText: async (t) => { text = t; return { seq: ++seq }; },
  };
  const back = async () => { onWindow.focus(); await tick(); };
  await session(phone);
  await back(); assert.deepEqual(texts(), []);            // connecting leaves the other clipboard alone
  text = 'copied'; seq++;
  await back(); await back(); assert.deepEqual(texts(), ['copied']);
  text = 'password'; seq++; secret = true;
  await back(); assert.deepEqual(texts(), ['copied']);
  await clip.beforePaste(); assert.deepEqual(texts(), ['copied', 'password']);   // the Ctrl+V button: the user wants it there
  secret = false;
  clip.changedThere(); await clip.onClip({ text: 'from there' });
  assert.equal(text, 'from there');
  await back(); await clip.beforePaste(); assert.equal(texts().length, 2);       // and it doesn't travel back
  clip.changedThere(); await clip.beforePaste(paste('mine')); assert.equal(texts().length, 2);   // newer there
  seq++; await clip.beforePaste(paste('mine')); assert.equal(texts().at(-1), 'mine');             // copied here since, without leaving the window
  await session(phone);
  await clip.beforePaste(); assert.deepEqual(texts(), ['from there']);           // copied before connecting, pasted by hand
  await session({ ...phone, seq: async () => { throw new Error('no focus'); } });
  assert.equal(await clip.beforePaste(), false);
}

// what a card says
{
  const p = { name: 'b.mp4', i: 2, n: 3, done: 41 * 2 ** 20, total: 380 * 2 ** 20, rate: 6.2 * 2 ** 20 };
  assert.equal(files.progressText(p), '2 of 3: b.mp4\n41 MB of 380 MB \u00b7 6.2 MB/s \u00b7 about 55 s left');
  assert.equal(files.progressText({ ...p, n: 1, rate: 2 ** 20 }), '41 MB of 380 MB \u00b7 1.0 MB/s \u00b7 about 6 min left');
  assert.equal(files.progressText({ ...p, n: 1, rate: 0 }), '41 MB of 380 MB \u00b7 waiting\u2026');
  assert.equal(files.progressText({ ...p, n: 1, rate: null, done: 0, total: 0 }), '0 B of 0 B');
  const marks = [{ at: 0, done: 0 }, { at: 2000, done: 4000 }];
  assert.equal(files.rateOf(marks, 2000), 2000);
  assert.equal(files.rateOf(marks, 500), null);
  assert.equal(files.rateOf(marks, 12000), 0);
}

// files copied there, on a Windows PC here
{
  let log = [], kept = false, seq = 1, force, since;
  const pc = {
    seq: async () => seq, read: async () => ({ seq, text: '' }), begin: async (s) => { log.push('begin'); since = s; return { id: 7, seq: s || seq }; }, newFile: async () => {}, data: async () => {},
    setText: async () => { log.push('text'); return { seq }; }, commit: async (_, f) => { force = f; log.push('commit'); return kept ? { kept: true } : { seq: 2 }; }, cancel: async (id) => { log.push('cancel ' + id); },
  };
  const MB = 2 ** 20, F = (size, name = 'a.txt') => ({ text: '', files: [{ name, size, mod: 5 }] });
  const gets = () => fs.filter((m) => m.t === 'fs_get').length;
  const start = async (m) => { kept = false; await session(pc); log = []; clip.changedThere(); clip.onClip(m); await tick(); };

  await start(F(10)); await serve(10);
  assert.deepEqual([log, cards()], [['begin', 'commit'], ['a.txt is ready. Press Ctrl+V on this PC.']]);

  await start(F(10)); await serve(10, 4);                 // a file that was cut off is not handed out
  assert.deepEqual(log, ['begin', 'cancel 7']); assert.match(cards()[0], /a\.txt.*incomplete/);

  await start(F(10)); clip.changedThere(); clip.onClip(F(10)); await tick(); await serve(10);   // the same copy announced twice
  assert.deepEqual([log, gets()], [['begin', 'commit'], 1]);

  await start(F(10)); clip.changedThere(); clip.onClip(F(9, 'b.txt')); await tick();            // a newer one
  assert.deepEqual([log, gets()], [['begin', 'begin', 'cancel 7'], 2]);
  assert.ok(fs.some((m) => m.t === 'fs_cancel'));
  await serve(9); assert.match(cards().at(-1), /^b\.txt is ready/);

  await start(F(10)); kept = true; await serve(10); assert.match(cards()[0], /^Not put on the clipboard/);

  await start(F(100 * MB)); assert.equal(gets(), 1);
  await start(F(101 * MB)); assert.equal(gets(), 0);
  assert.deepEqual(cards(), ['a.txt (101 MB) was copied on H']);
  press('Copy to this PC'); await tick(); assert.equal(gets(), 1); assert.match(cards()[0], /^Copying a\.txt from H\n/);

  press('Cancel'); await tick();
  assert.deepEqual([log, cards()], [['begin', 'cancel 7'], ['Copying a.txt from H\nCancelled']]);
  assert.ok(fs.some((m) => m.t === 'fs_cancel'));

  await start(F(101 * MB)); press('Copy to this PC'); await tick();         // asked for with the button: a text copied meanwhile, here or there, doesn't end it
  clip.changedThere(); await clip.onClip({ text: 'word' }); await serve(101 * MB);
  assert.deepEqual([log, force, cards()], [['begin', 'text', 'commit'], true, ['a.txt is ready. Press Ctrl+V on this PC.']]);
  await start(F(101 * MB)); press('Copy to this PC'); await tick(); clip.changedThere(); clip.onClip(F(9, 'b.txt')); await tick();
  assert.match(cards()[0], /^Copying a\.txt from H\nStopped: something newer/);   // other files do: their numbers are gone

  await start(F(10)); files.stopAll('Access was switched off there'); await tick();   // the host drops them without a word
  assert.deepEqual(cards(), ['Couldn\u2019t copy a.txt from H: Access was switched off there']);

  await start({ text: '', why: 'That folder is empty.' }); assert.deepEqual(cards(), ['H: That folder is empty.']);
  await start({ ...F(10), why: 'b can\'t be opened.' }); await serve(10); assert.match(cards()[0], /ready.*\nLeft out: b can't be opened\.$/);

  for (const wait of [0, 5]) {                            // the connection comes back at once, or later
    seq = 1; await start(F(10)); sent = []; seq = 4;       // something else was copied here since
    files.reset(); if (wait) await tick(wait);
    clip.resumed(); files.reset(); await tick();
    assert.match(cards()[0], /starts again/);
    assert.deepEqual(sent, [{ t: 'clipget' }]);
    clip.onClip(F(10)); await tick(); await serve(10);
    assert.deepEqual(cards(), ['a.txt is ready. Press Ctrl+V on this PC.']);
    assert.equal(since, 1);                              // which the host compares with now
  }
  seq = 1; await start(F(10)); files.reset(); clip.resumed(); files.reset(); await tick();
  clip.onClip({ text: 'other' }); await tick(); assert.match(cards().join(), /can\u2019t go on/);
  await start(F(10)); sent = []; files.reset(); clip.reset(); await tick();   // another session: nothing of it
  assert.deepEqual([sent, cards()], [[], []]);

  // and the other way, with the Ctrl+V button: any size, read part by part, by the numbers of the list that was read
  const parts = [], size = 300 * 1024, big = 30 * MB;
  let list = [{ name: 'x', size }];
  Object.assign(pc, { read: async () => ({ seq, text: '', files: list }), file: async (n, s, from, to) => { parts.push([n, s, from, to]); return new ArrayBuffer(to - from); } });
  await session(pc);
  const pasted = clip.beforePaste(); await tick();
  const put = fs.find((m) => m.t === 'fs_put');
  files.onJSON({ t: 'fs_put_r', rid: put.rid }); await tick();
  for (let n; n !== parts.length;) { n = parts.length; files.onJSON({ t: 'fs_ack', rid: put.rid, n }); await tick(); }
  assert.equal(parts.reduce((at, [n, seq, from, to]) => (assert.deepEqual([n, seq, from], [0, 1, at]), assert.ok(to - from <= 256 * 1024), to), 0), size);   // in parts, without gaps
  files.onJSON({ t: 'fs_done', rid: put.rid });
  assert.equal(await pasted, true); assert.deepEqual(cards(), ['Copied to H']);
  list = [{ name: 'y', size: big }]; seq = 5; fs = [];
  onWindow.focus(); await tick(); assert.equal(fs.length, 0);                 // by itself only what is small
  files.bind(channel(fs));
  clip.beforePaste(); await tick(); assert.equal(fs[0].name, 'y');
  press('Cancel'); await tick(); assert.equal(toasts.filter((t) => /Not pasted/.test(t)).length, 0);
  list = []; seq = 6; pc.read = async () => ({ seq, text: '', why: 'That folder is empty.' });
  assert.equal(await clip.beforePaste(), false); assert.match(toasts.at(-1), /folder is empty/);
}

// files copied there, on a phone here: they are saved, part by part
{
  const phone = { seq: async () => 1, read: async () => ({ seq: 1, text: '' }), setText: async () => ({ seq: 2 }) };
  let wrote = 0, dropped = 0;
  setSaver(null, async () => ({ write: async (b) => { wrote += b.length; }, end: async () => 'Downloads', drop() { dropped++; } }));
  await session(phone);
  clip.changedThere(); clip.onClip({ text: '', files: [{ name: 'a.pdf', size: 10 }, { name: 'b.pdf', size: 20 }] }); await tick();
  assert.deepEqual(cards(), ['2 files (30 B) were copied on H']);
  press('Save to Downloads'); await tick(); await serve(10); await serve(20);
  assert.deepEqual([wrote, dropped, cards()], [30, 0, ['Saved 2 files in Downloads']]);
  setSaver(null);
}

files.reset(); clip.reset();
console.log('clip.test.mjs: all passed');
process.exit(0);                                         // the cards' timers still run
