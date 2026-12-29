// File manager over the MDP channel (fs_* messages, inner-3 chunks). See docs/PROTOCOL_V2.md B4.
import { $, el, toast, fmtSize, saveBlob, openSave } from './util.js';

const CHUNK = 256 * 1024;       // upload chunk size
const WINDOW = 8;               // max unacked upload chunks
const MAX_BUFFERED = 4 * 1024 * 1024;
const LEAVE_MS = 8000;          // how long a card stays that needs no answer
const OFFER_MS = 30000;
const RATE_MS = 5000;           // the speed shown is that of the last 5 seconds
const STALL_MS = 10000;
export const LOST = 'Connection lost';

let io = null;                  // { sendJSON(obj), sendChunk(Uint8Array), buffered() }
let ridCounter = 0;             // u32, unique per session
const nextRid = () => { ridCounter = (ridCounter + 1) >>> 0; return ridCounter; };

const state = { path: '', parent: null, loaded: false, listRid: 0, sep: '\\' };
const downloads = new Map();    // rid -> download
const uploads = new Map();      // rid -> upload
let uploadQueue = Promise.resolve();
let ended = LOST;               // why the last life ended
let life = 0;                   // counts up with every connection: what was queued on one must never go to another

export function bind(channelIo) { io = channelIo; }

/** The other device has dropped every transfer. */
export function stopAll(why) {
  life++;
  ended = why;
  for (const d of downloads.values()) d.fail(why, false);
  for (const u of uploads.values()) u.fail(why, false);
  downloads.clear(); uploads.clear();
  uploadQueue = Promise.resolve();
}

/** Session ended / reconnecting: abort everything. */
export function reset() {
  stopAll(LOST);
  state.path = ''; state.parent = null; state.loaded = false; state.listRid = 0;
  ridCounter = 0;
  $('fileList').textContent = '';
  renderCrumbs();
}

export const isLoaded = () => state.loaded;

export const openFolder = () => state.path;

function joinPath(dir, name) {
  if (!dir) return name;
  return dir.endsWith(state.sep) ? dir + name : dir + state.sep + name;
}

// ---------------------------------------------------------------- listing
export function load(path) {
  const list = $('fileList');
  list.textContent = '';
  list.appendChild(el('div', { class: 'empty', text: 'Loading\u2026' }));
  const rid = nextRid();
  state.listRid = rid;
  io.sendJSON({ t: 'fs_list', rid, path });
}

function showListError(msg) {
  const list = $('fileList');
  list.textContent = '';
  list.appendChild(el('div', { class: 'empty', text: msg }));
}

function onList(m) {
  if (m.rid !== state.listRid) return;
  state.path = typeof m.path === 'string' ? m.path : '';
  state.sep = m.sep === '/' ? '/' : '\\';              // '/': an Android device and its shared folders
  state.parent = typeof m.parent === 'string' ? m.parent : null;
  state.loaded = true;
  renderCrumbs();
  const list = $('fileList');
  list.textContent = '';
  const entries = Array.isArray(m.entries) ? m.entries : [];
  if (!entries.length) list.appendChild(el('div', { class: 'empty', text: state.path ? 'Empty folder' : 'No folder is shared on that device.' }));
  for (const en of entries) {
    if (!en || typeof en.name !== 'string') continue;
    const name = en.name;
    const full = state.path ? joinPath(state.path, name) : name;   // drive list: name is "C:\"
    const row = el('button', { type: 'button', class: 'frow' + (en.dir ? ' dir' : '') });
    row.appendChild(el('span', { class: 'ico' }));
    row.appendChild(el('span', { class: 'nm', text: name }));
    if (!en.dir) row.appendChild(el('span', { class: 'sz', text: fmtSize(Number(en.size)) }));
    row.addEventListener('click', () => { if (en.dir) load(full); else download(full, name, Number(en.size) || 0); });
    list.appendChild(row);
  }
  $('filesUp').disabled = state.path === '';
}

function renderCrumbs() {
  const c = $('crumbs');
  c.textContent = '';
  const mk = (label, path) => {
    const b = el('button', { type: 'button', class: 'btn', text: label });
    b.addEventListener('click', () => load(path));
    c.appendChild(b);
  };
  mk(state.sep === '/' ? 'Folders' : 'Drives', '');
  const parts = state.path.split(state.sep).filter(Boolean);
  let acc = '';
  parts.forEach((p, i) => {
    c.appendChild(el('span', { class: 'sep', text: '\u203a' }));
    acc = i === 0 ? (state.sep === '/' ? p : p + '\\') : joinPath(acc, p);
    mk(p, acc);
  });
}

// ---------------------------------------------------------------- cards over the picture: one for every copy
const leaving = new Set();      // cards that go by themselves: the next card takes their place

/** Runs fn after ms, counted from when the window is in front. */
function whenSeen(fn, ms) {
  if (document.hasFocus()) setTimeout(fn, ms);
  else window.addEventListener('focus', () => setTimeout(fn, ms), { once: true });
}

function makeCard(text, label, onButton) {
  for (const close of [...leaving]) close();
  const bar = el('div', { class: 'xbar' });
  const txt = el('span', { class: 'xtxt', text });
  const btn = el('button', { type: 'button', class: 'btn small', text: label });
  const row = el('div', { class: 'xfer' }, [el('div', { class: 'prog' }, [bar, txt]), btn]);
  btn.addEventListener('click', () => onButton());
  row.addEventListener('mousedown', (e) => e.preventDefault());   // the keyboard stays with the session
  $('xfers').appendChild(row);
  const close = () => { card.gone = true; leaving.delete(close); row.remove(); };
  const card = {
    row, close, gone: false,
    progress(frac, text) {
      const pct = Math.round(Math.min(1, Math.max(0, frac)) * 100);
      bar.style.width = pct + '%';
      bar.setAttribute('role', 'progressbar');
      bar.setAttribute('aria-valuenow', pct);
      txt.textContent = text;
    },
    /** stay: until the user closes it. */
    finish(text, ok, stay = !ok) {
      bar.style.width = '100%';
      bar.setAttribute('role', 'presentation');
      txt.textContent = text;
      $('xferSay').textContent = text;
      row.classList.add(ok ? 'ok' : 'bad');
      btn.textContent = 'Close';
      onButton = close;
      if (!stay) { leaving.add(close); whenSeen(close, LEAVE_MS); }
    },
  };
  return card;
}

/** Something the user should know about a copy. */
export function note(text, stay = false) { makeCard(text, 'Close').finish(text, false, stay); }

/** Asks before a copy starts. Returns the card. */
export function offer(text, label, fn) {
  const c = makeCard(text, label, () => { c.close(); fn(); });
  const no = el('button', { type: 'button', class: 'btn small', text: 'Close' });
  no.addEventListener('click', c.close);
  c.row.appendChild(no);
  $('xferSay').textContent = text;
  whenSeen(c.close, OFFER_MS);
  return c;
}

const timeLeft = (s) => 'about ' + (s < 55 ? Math.max(5, Math.ceil(s / 5) * 5) + ' s' : s < 5400 ? Math.round(s / 60) + ' min' : Math.round(s / 3600) + ' h') + ' left';

/** Second part of a card: file i of n, how much of it all, how fast (rate null: not known yet, 0: nothing moves). */
export function progressText({ name, i, n, done, total, rate }) {
  const bits = [fmtSize(done) + ' of ' + fmtSize(total)];
  if (rate === 0) bits.push('waiting\u2026');
  else if (rate > 0) { bits.push(fmtSize(Math.ceil(rate)) + '/s'); if (done < total) bits.push(timeLeft((total - done) / rate)); }
  return (n > 1 ? i + ' of ' + n + ': ' + name + '\n' : '') + bits.join(' \u00b7 ');
}

/** Bytes per second out of marks [{ at, done }], the newest last. As progressText's rate. */
export function rateOf(marks, now) {
  const first = marks[0], last = marks[marks.length - 1];
  if (now - last.at >= STALL_MS) return 0;
  return last.done > first.done && now - first.at >= 1000 ? (last.done - first.done) * 1000 / (now - first.at) : null;
}

/**
 * The card of one copy, and what the transfers of its files report to. head: "Copying a.txt from LAPTOP"; list: [{ name, size }].
 * A transfer sets stop, which ends it when the user cancels, and calls at() with how much of the current file is there.
 */
export function startJob(head, list) {
  const sizes = list.map((f) => Number(f.size) || 0);
  let total = sizes.reduce((a, b) => a + b, 0), before = 0, cur = 0, i = 0, drawn = 0;
  let marks = [{ at: Date.now(), done: 0 }];
  const card = makeCard(head, 'Cancel', () => job.cancel());
  const draw = () => {
    drawn = Date.now();
    const done = before + cur, k = Math.min(i, list.length - 1);
    card.progress(total ? done / total : 0, head + '\n' + progressText({ name: list[k].name, i: k + 1, n: list.length, done, total, rate: rateOf(marks, drawn) }));
  };
  const job = {
    stop: null, cancelled: false, ended: false, close: card.close,
    at(bytes, size = sizes[i]) {
      total += size - sizes[i];
      sizes[i] = size;
      cur = bytes;
      const now = Date.now(), done = before + cur;
      if (!done) marks = [{ at: now, done }];             // it may have waited for the copy before it
      else if (done > marks[marks.length - 1].done) marks.push({ at: now, done });
      while (marks.length > 2 && now - marks[1].at > RATE_MS) marks.shift();
      if (now - drawn >= 250 && !job.ended) draw();
    },
    next() { before += sizes[i]; cur = 0; i++; },
    finish(text, ok, stay) {
      if (job.ended) return;
      job.ended = true;
      clearInterval(timer);
      card.finish(text, ok, stay);
    },
    cancel(why = 'Cancelled', stay) {
      if (job.ended) return;
      job.cancelled = true;
      job.finish(head + '\n' + why, !stay, stay);
      if (job.stop) job.stop();
    },
  };
  const timer = setInterval(draw, 1000);                  // so that a standstill shows
  draw();
  return job;
}

// ---------------------------------------------------------------- download
/** Save a remote file on this device, with a card of its own. max: as fetchBlob's. */
export async function download(path, name, size, max) {
  const job = startJob('Downloading ' + name, [{ name, size }]);
  try {
    const where = await saveRemote(path, name, max, job);
    job.finish(where ? 'Saved ' + name + ' in ' + where : 'Downloaded ' + name, true);
  } catch (e) { job.finish('Couldn\u2019t download ' + name + ': ' + e.message, false); }
}

/** Fetch a remote file and save it. Resolves to the folder's name if this device tells it (the Android app, which writes it part by part). */
export async function saveRemote(path, name, max, job) {
  const f = await openSave(name);
  if (!f) { saveBlob(await fetchBlob(path, name, null, max, job), name); return ''; }
  try { await fetchBlob(path, name, f.write, max, job); return await f.end(); } catch (e) { f.drop(); throw e; }
}

/** Fetch a remote file into memory, or part by part into sink (which returns a promise). max: the size it was listed with.
 *  job: the card it reports to (startJob). Rejects when it fails, is cancelled or is larger than max. */
export function fetchBlob(path, name, sink, max = Infinity, job = null) {
  return new Promise((resolve, reject) => startDownload(path, name, resolve, reject, sink, max, job));
}

function startDownload(path, name, resolve, reject, sink, max, job) {
  if (job && job.ended) { reject(new Error('Cancelled')); return; }
  const rid = nextRid();
  const d = {
    rid, name, max, job, size: 0, chunks: [], n: 0, got: 0, started: false, done: false, resolve, sink, tail: Promise.resolve(),
    fail(msg, notify) {
      if (d.done) return;
      d.done = true;
      downloads.delete(rid);
      d.chunks = [];
      reject(new Error(msg));
      if (notify) io.sendJSON({ t: 'fs_cancel', rid });
    },
  };
  if (job) job.stop = () => d.fail('Cancelled', true);
  downloads.set(rid, d);
  io.sendJSON({ t: 'fs_get', rid, path });
}

function onGetR(m) {
  const d = downloads.get(m.rid);
  if (!d) return;
  if (!(Number.isFinite(m.size) && m.size >= 0 && m.size <= d.max)) { d.fail('The file is larger than the device said', true); return; }
  d.started = true;
  d.size = m.size;
  // m.name is not used: the remote side must not choose what
  // (or which file type) gets saved on this device.
  if (d.job) d.job.at(0, d.size);
}

/** Inner-3 payload: u32 rid (LE) + data. */
export function onChunk(p) {
  if (p.length < 4) return;
  const rid = new DataView(p.buffer, p.byteOffset, p.byteLength).getUint32(0, true);
  const d = downloads.get(rid);
  if (!d || d.done) return;
  const data = p.subarray(4);
  if (!d.started || d.got + data.length > d.size) {   // never buffer more than announced
    d.fail('Download aborted: the device sent more data than announced', true);
    return;
  }
  d.got += data.length;
  const n = ++d.n;                                // total chunks received so far
  if (d.sink) {
    d.tail = d.tail.then(() => d.done || d.sink(data)).then(() => { if (!d.done) io.sendJSON({ t: 'fs_ack', rid, n }); });
    d.tail.catch((e) => d.fail(e.message || 'Can\u2019t save it here', true));
  } else {
    d.chunks.push(data);        // payload buffer is private to this record: safe to retain
    io.sendJSON({ t: 'fs_ack', rid, n });
  }
  if (d.job) d.job.at(d.got);
}

async function onEnd(m) {
  const d = downloads.get(m.rid);
  if (!d) return;
  try { await d.tail; } catch { return; }         // fail() has reported it
  if (d.done) return;
  if (!d.started || d.got !== d.size) { d.fail('the file arrived incomplete', false); return; }
  d.done = true;
  downloads.delete(d.rid);
  d.resolve(new Blob(d.chunks, { type: 'application/octet-stream' }));
  d.chunks = [];
}

// ---------------------------------------------------------------- upload
function enqueueUploads(files) {
  const dir = state.path;
  if (!dir) { toast('Open a folder first'); return; }
  uploadAll(dir, files);
}

/** Send files one after another. job: their card; done: its last words. Resolves to true when all of them arrived. */
export function uploadAll(dir, files, job = startJob('Sending ' + (files.length === 1 ? files[0].name : files.length + ' files') + ' to ' + dir, files), done = 'Sent to ' + dir) {
  const my = life;
  const run = uploadQueue.then(async () => {
    const bad = [];
    for (let i = 0; i < files.length && my === life && !job.ended && (!bad.length || dir !== '@clipboard'); i++) {
      const why = await uploadOne(dir, files[i], i < files.length - 1, job);
      if (why) bad.push(files[i].name + ': ' + why);
      job.next();
    }
    if (my !== life && !bad.length) bad.push(files[0].name + ': ' + ended);
    const ok = !bad.length && !job.ended;
    job.finish(ok ? done : 'Couldn\u2019t send ' + bad[0] + (bad.length > 1 ? '\n' + (bad.length - 1) + ' more failed' : ''), ok);
    return ok;
  });
  uploadQueue = run.catch(() => { /* reported in the card */ });
  return run;
}

/** Resolves to '' or to why the file didn't arrive. */
function uploadOne(dir, file, more, job) {
  const rid = nextRid();
  return new Promise((resolve) => {
    const u = {
      rid, file, sent: 0, acked: 0, done: false, putOk: false, job, wake: null,
      signal() { if (u.wake) { const w = u.wake; u.wake = null; w(); } },
      waitSignal() { return new Promise((r) => { u.wake = r; }); },
      fail(msg, notify) {
        if (u.done) return;
        u.done = true;
        uploads.delete(rid);
        if (notify) io.sendJSON({ t: 'fs_cancel', rid });     // host deletes the partial file
        u.signal();
        resolve(msg);
      },
      complete() {
        if (u.done) return;
        u.done = true;
        uploads.delete(rid);
        u.signal();
        resolve('');
        if (state.path === dir) load(dir);
      },
    };
    job.stop = () => u.fail('Cancelled', true);
    uploads.set(rid, u);
    io.sendJSON(Object.assign({ t: 'fs_put', rid, dir, name: file.name, size: file.size }, file.sub ? { sub: file.sub } : {}, more && dir === '@clipboard' ? { more: true } : {}));
    run(u).catch((e) => u.fail(e && e.message ? e.message : 'Upload failed', true));
  });
}

async function run(u) {
  // wait for fs_put_r (file opened) before sending chunks
  while (!u.putOk && !u.done) await u.waitSignal();
  if (u.done) return;
  const total = u.file.size;
  let off = 0;
  while (off < total) {
    // flow control: at most WINDOW unacked chunks, and don't overfill the socket buffer
    while (!u.done && u.sent - u.acked >= WINDOW) await u.waitSignal();
    while (!u.done && io.buffered() > MAX_BUFFERED) await new Promise((r) => setTimeout(r, 40));
    if (u.done) return;
    const end = Math.min(total, off + CHUNK);
    const data = new Uint8Array(await u.file.slice(off, end).arrayBuffer());
    if (u.done) return;
    if (data.length !== end - off) throw new Error('it was changed while it was being copied');
    const payload = new Uint8Array(4 + data.length);
    new DataView(payload.buffer).setUint32(0, u.rid, true);
    payload.set(data, 4);
    io.sendChunk(payload);
    u.sent++;
    off = end;
  }
  io.sendJSON({ t: 'fs_end', rid: u.rid });
  // fs_done completes it (acks keep updating progress meanwhile)
}

function onPutR(m) {
  const u = uploads.get(m.rid);
  if (!u) return;
  u.putOk = true;
  u.job.at(0);
  u.signal();
}
function onUpAck(m) {
  const u = uploads.get(m.rid);
  if (u) {
    u.acked = Math.max(u.acked, Number(m.n) || 0);
    u.job.at(Math.min(u.acked * CHUNK, u.file.size));
    u.signal();
  }
}

// ---------------------------------------------------------------- dispatch
/** Returns true when the message was an fs_* message. */
export function onJSON(m) {
  switch (m.t) {
    case 'fs_list_r': onList(m); return true;
    case 'fs_get_r': onGetR(m); return true;
    case 'fs_put_r': onPutR(m); return true;
    case 'fs_ack': onUpAck(m); return true;
    case 'fs_end': onEnd(m); return true;
    case 'fs_done': { const u = uploads.get(m.rid); if (u) u.complete(); return true; }
    case 'fs_cancel': {
      const d = downloads.get(m.rid); if (d) d.fail('Cancelled by the PC', false);
      const u = uploads.get(m.rid); if (u) u.fail('Cancelled by the PC', false);
      return true;
    }
    case 'fs_err': {
      const msg = typeof m.error === 'string' ? m.error : 'File error';
      if (m.rid === state.listRid && !downloads.has(m.rid) && !uploads.has(m.rid)) { showListError(msg); return true; }
      const d = downloads.get(m.rid); if (d) d.fail(msg, false);
      const u = uploads.get(m.rid); if (u) u.fail(msg, false);
      if (!d && !u) toast(msg);
      return true;
    }
    default: return false;
  }
}

// ---------------------------------------------------------------- UI wiring
export function initUI() {
  $('filesUp').addEventListener('click', () => { if (state.path) load(state.parent || ''); });
  $('filesRefresh').addEventListener('click', () => load(state.path));
  $('filesUpload').addEventListener('click', () => {
    if (!state.path) { toast('Open a folder first'); return; }
    $('fileInput').click();
  });
  $('fileInput').addEventListener('change', () => {
    const input = $('fileInput');
    const files = Array.from(input.files || []);
    input.value = '';
    if (files.length) enqueueUploads(files);
  });
}
