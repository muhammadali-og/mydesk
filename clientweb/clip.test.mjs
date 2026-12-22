// Clipboard and file transfers of the viewer, on a stand-in page: node clientweb/clip.test.mjs
import assert from 'node:assert/strict';

const node = () => {
  const n = {
    style: {}, dataset: {}, classList: { add() {}, remove() {}, toggle() {} }, children: [], hidden: false, text: '',
    appendChild(c) { this.children.push(c); return c; }, remove() {}, setAttribute() {}, addEventListener() {},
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
const tick = (ms = 5) => new Promise((r) => setTimeout(r, ms));
const file = (n) => new File(['0123456789'], n);
const paste = (text, list = []) => ({ getData: () => text, files: list, items: [] });
const CAPS = { clipfiles: true, downloads: true, clipfolders: true, clipnews: true };
let sent = [], fs = [], perm;
clip.bind({ send: (o) => { sent.push(o); return true; }, perm: () => perm, host: () => 'H' });
const channel = (log) => ({ sendJSON: (o) => log.push(o), sendChunk() {}, buffered: () => 0 });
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
  const pc = { seq: async () => 1, begin: async () => ({ id: 1 }), newFile: async () => {}, data: async (_, b) => { wrote += b.length; }, commit: async () => ({ seq: 2 }) };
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
  await session(phone);
  await clip.beforePaste(); assert.deepEqual(texts(), ['from there']);           // copied before connecting, pasted by hand
  await session({ ...phone, seq: async () => { throw new Error('no focus'); } });
  assert.equal(await clip.beforePaste(), false);
}

files.reset(); clip.reset();
console.log('clip.test.mjs: all passed');
