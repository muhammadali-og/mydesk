// File manager over the MDP channel (fs_* messages, inner-3 chunks). See docs/PROTOCOL_V2.md B4.
import { $, el, toast, fmtSize, saveBlob } from './util.js';

const CHUNK = 256 * 1024;       // upload chunk size
const WINDOW = 8;               // max unacked upload chunks
const MAX_BUFFERED = 4 * 1024 * 1024;

let io = null;                  // { sendJSON(obj), sendChunk(Uint8Array), buffered() }
let ridCounter = 0;             // u32, unique per session
const nextRid = () => { ridCounter = (ridCounter + 1) >>> 0; return ridCounter; };

const state = { path: '', parent: null, loaded: false, listRid: 0, sep: '\\' };
const downloads = new Map();    // rid -> download
const uploads = new Map();      // rid -> upload
let uploadQueue = Promise.resolve();
let life = 0;                   // counts up with every connection: what was queued on one must never go to another

export function bind(channelIo) { io = channelIo; }

/** Session ended / reconnecting: abort everything. */
export function reset() {
  life++;
  for (const d of downloads.values()) d.fail('Connection lost', false);
  for (const u of uploads.values()) u.fail('Connection lost', false);
  downloads.clear(); uploads.clear();
  state.path = ''; state.parent = null; state.loaded = false; state.listRid = 0;
  ridCounter = 0;
  uploadQueue = Promise.resolve();
  $('fileList').textContent = '';
  $('xfers').textContent = '';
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
    row.addEventListener('click', () => { if (en.dir) load(full); else download(full, name); });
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

// ---------------------------------------------------------------- transfer rows
function makeXfer(label, onCancel) {
  const bar = el('div', { class: 'xbar' });
  const txt = el('span', { class: 'xtxt', text: label });
  const cancel = el('button', { type: 'button', class: 'btn', text: 'Cancel' });
  const prog = el('div', { class: 'prog' }, [bar, txt]);
  const row = el('div', { class: 'xfer' }, [prog, cancel]);
  cancel.addEventListener('click', onCancel);
  $('xfers').appendChild(row);
  return {
    progress(frac, text) { bar.style.transform = 'scaleX(' + Math.min(1, Math.max(0, frac)).toFixed(3) + ')'; txt.textContent = text; },
    finish(text, ok) {
      cancel.remove();
      bar.style.transform = 'none';
      txt.textContent = text;
      row.classList.add(ok ? 'ok' : 'bad');
      setTimeout(() => row.remove(), ok ? 4000 : 8000);
    },
  };
}

// ---------------------------------------------------------------- download
function download(path, name) { fetchBlob(path, name).then((b) => saveBlob(b, name)).catch(() => { /* shown in the row */ }); }

/** Fetch a remote file into memory, or part by part into sink (which returns a promise). max: the size it was listed with.
 *  Rejects when it fails, is cancelled or is larger than max. */
export function fetchBlob(path, name, sink, max = Infinity) {
  return new Promise((resolve, reject) => startDownload(path, name, resolve, reject, sink, max));
}

function startDownload(path, name, resolve, reject, sink, max) {
  const rid = nextRid();
  const d = {
    rid, name, max, size: 0, chunks: [], n: 0, got: 0, started: false, done: false, resolve, sink, tail: Promise.resolve(),
    ui: null,
    fail(msg, notify) {
      if (d.done) return;
      d.done = true;
      downloads.delete(rid);
      d.chunks = [];
      d.ui.finish(msg, false);
      reject(new Error(msg));
      if (notify) io.sendJSON({ t: 'fs_cancel', rid });
    },
  };
  d.ui = makeXfer('Downloading ' + name + '\u2026', () => d.fail('Cancelled', true));
  downloads.set(rid, d);
  io.sendJSON({ t: 'fs_get', rid, path });
}

function onGetR(m) {
  const d = downloads.get(m.rid);
  if (!d) return;
  if (!(Number.isFinite(m.size) && m.size >= 0 && m.size <= d.max)) { d.fail('The file is larger than the device said', true); return; }
  d.started = true;
  d.size = m.size;
  // Keep the name the user clicked: the remote side must not choose what
  // (or which file type) gets saved on this device.
  d.ui.progress(0, d.name + ' \u00b7 ' + fmtSize(d.size));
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
  d.ui.progress(d.size ? d.got / d.size : 0, d.name + ' \u00b7 ' + fmtSize(d.got) + ' / ' + fmtSize(d.size));
}

async function onEnd(m) {
  const d = downloads.get(m.rid);
  if (!d) return;
  try { await d.tail; } catch { return; }         // fail() has reported it
  if (d.done) return;
  d.done = true;
  downloads.delete(d.rid);
  d.resolve(new Blob(d.chunks, { type: 'application/octet-stream' }));
  d.chunks = [];
  d.ui.finish('Downloaded ' + d.name + ' (' + fmtSize(d.got) + ')', true);
}

// ---------------------------------------------------------------- upload
function enqueueUploads(files) {
  const dir = state.path;
  if (!dir) { toast('Open a folder first, the file goes there'); return; }
  uploadAll(dir, files);
}

/** Send files one after another. Resolves to true when all of them arrived. */
export function uploadAll(dir, files) {
  const my = life;
  const run = uploadQueue.then(async () => {
    let ok = true;
    for (let i = 0; i < files.length && my === life && (ok || dir !== '@clipboard'); i++) ok = await uploadOne(dir, files[i], i < files.length - 1) && ok;
    return ok && my === life;
  });
  uploadQueue = run.catch(() => { /* reported in the row */ });
  return run;
}

function uploadOne(dir, file, more) {
  const rid = nextRid();
  return new Promise((resolve) => {
    const u = {
      rid, file, sent: 0, acked: 0, cancelled: false, done: false, putOk: false, ui: null, wake: null,
      signal() { if (u.wake) { const w = u.wake; u.wake = null; w(); } },
      waitSignal() { return new Promise((r) => { u.wake = r; }); },
      fail(msg, notify) {
        if (u.done) return;
        u.done = true; u.cancelled = true;
        uploads.delete(rid);
        u.ui.finish(msg, false);
        if (notify) io.sendJSON({ t: 'fs_cancel', rid });     // host deletes the partial file
        u.signal();
        resolve(false);
      },
      complete() {
        if (u.done) return;
        u.done = true;
        uploads.delete(rid);
        u.ui.finish('Uploaded ' + file.name, true);
        u.signal();
        resolve(true);
        if (state.path === dir) load(dir);
      },
    };
    u.ui = makeXfer('Uploading ' + file.name + '\u2026', () => u.fail('Cancelled', true));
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
    const payload = new Uint8Array(4 + data.length);
    new DataView(payload.buffer).setUint32(0, u.rid, true);
    payload.set(data, 4);
    io.sendChunk(payload);
    u.sent++;
    off = end;
    u.ui.progress(total ? Math.min(u.acked * CHUNK, total) / total : 1, u.file.name + ' \u00b7 ' + fmtSize(Math.min(u.acked * CHUNK, total)) + ' / ' + fmtSize(total));
  }
  io.sendJSON({ t: 'fs_end', rid: u.rid });
  // fs_done completes it (acks keep updating progress meanwhile)
}

function onPutR(m) {
  const u = uploads.get(m.rid);
  if (!u) return;
  u.putOk = true;
  u.signal();
}
function onUpAck(m) {
  const u = uploads.get(m.rid);
  if (u) {
    u.acked = Math.max(u.acked, Number(m.n) || 0);
    const total = u.file.size;
    const bytes = Math.min(u.acked * CHUNK, total);
    u.ui.progress(total ? bytes / total : 1, u.file.name + ' \u00b7 ' + fmtSize(bytes) + ' / ' + fmtSize(total));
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
    if (!state.path) { toast('Open a folder first, the file goes there'); return; }
    $('fileInput').click();
  });
  $('fileInput').addEventListener('change', () => {
    const input = $('fileInput');
    const files = Array.from(input.files || []);
    input.value = '';
    if (files.length) enqueueUploads(files);
  });
}
