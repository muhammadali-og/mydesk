// Clipboard between this device and the remote one: Ctrl+V sends what was copied here, Ctrl+C there
// brings it back. Also dropping files on the session. docs/PROTOCOL_V2.md B4a "clipboard", "upload".
import { $, el, LS, toast, fmtSize, savesInParts } from './util.js';
import * as files from './files.js';

const COPY_WAIT_MS = 300;              // the remote program needs a moment to fill its clipboard
const NEWS_WAIT_MS = 1500;             // no news by then: that Ctrl+C copied nothing
const ANSWER_MS = 5000;                // a later answer must not replace this device's clipboard
const LIST_MS = 30000;                 // ... but listing a big folder there takes its time
const MAX_AUTO_PICTURE = 32 * 1024 * 1024;
const MAX_AUTO_FILES = 20 * 1024 * 1024;   // more than this only goes there when asked for
const MAX_AUTO_FETCH = 100 * 1024 * 1024;  // ... and only comes here when asked for
const MAX_FILES = 2000;                // as clipMaxFiles in host/clipfiles.go
const NO_FOLDERS = 'Folders can\u2019t be sent to this device. Zip them first.';
const TOO_MANY = 'That is more than ' + MAX_FILES + ' files. Zip them first.';

let io = null;                         // { send(obj), perm(), host() }
let native = null;                     // the apps: this device's own clipboard (host/localclip.go; Android: text only, no begin())
let life = 0;                          // counts up with every connection: what was started on one must never go on in another
let caps = { files: false, downloads: false, folders: false, news: false };
let lastLocal = null;                  // what this device's clipboard held when both sides were last equal
let seenSeq = null;                    // the apps: this device's clipboard when we last looked at it
let sending = null;                    // { sig, done, job } while files of a copy are on their way there
let remoteNewer = false;               // something was copied there since: don't overwrite it
let missed = false;                    // ... while this window was in the background
let blurredAt = 0;
let answers = 0;                       // counts up with every answer to them
let asks = [];                         // the "clipget"s still to be answered, in order: { byUser, at }
let copyTimer = 0, before = false;     // before: remoteNewer until the Ctrl+C that may turn out to have copied nothing
let taking = null;                     // { sig, job, again, asked, seq } while files are fetched from there. again: starts over after a lost connection;
                                       // asked: by the user, with a button; seq: this device's clipboard when it began
let retry = null;                      // the taking that the lost connection ended: it starts again when it is back
let offered = null;                    // { sig, card }: the card that asks before a big copy

export const enabled = () => LS.get('clipsync', '1') === '1';
export function setEnabled(on) { LS.set('clipsync', on ? 1 : 0); }
const on = () => enabled() && !!io && !!io.perm().clipboard;

export function bind(x) { io = x; }
export function setNative(n) { native = n || null; }
/** The same session on a new connection: transfers are gone, what we know about both clipboards still holds. */
export function resumed() {
  life++;
  if (taking) { if (taking.again) lost(taking); else taking.job.finish(files.LOST, false); }
  taking = null; sending = null; asks = [];
  stopCopyTimer();
  if ((retry || (offered && !offered.card.gone)) && io.perm().clipboard) ask(false);   // the new connection knows no numbers yet
}
/** shortcut: it starts again at the first file; keep what has arrived if big copies over bad lines matter. */
function lost(t) {
  retry = t;
  t.job.finish('The connection was lost. The copy starts again when it is back.', false);
}
function stopCopyTimer() { clearTimeout(copyTimer); copyTimer = 0; }
export function reset() {
  if (taking) taking.job.finish(files.LOST, false);
  taking = null; retry = null; offered = null;
  resumed();
  $('xfers').textContent = '';
  caps = { files: false, downloads: false, folders: false, news: false };
  lastLocal = null; seenSeq = null; remoteNewer = false; missed = false;
  $('dropZone').hidden = true;
  $('clipFiles').textContent = '';
}
export function setCaps(hello) {
  caps = { files: hello.clipfiles === true, downloads: hello.downloads === true, folders: hello.clipfolders === true, news: hello.clipnews === true };
  const my = life;
  if (native && seenSeq === null) native.seq().then((n) => { if (my === life && seenSeq === null) seenSeq = n; }).catch(() => {});   // only what is copied from now on goes there by itself
}

/** What a clipboard or drop holds, as one comparable string. */
export function signature(text, list) {
  const when = (f) => (list.length === 1 && f.name === 'image.png' ? 0 : f.lastModified || 0);   // a copied picture gets the time of the paste
  return list.length ? 'files:' + list.map((f) => (f.sub ? f.sub + '/' : '') + f.name + '/' + f.size + '/' + when(f)).join('|') : 'text:' + text;
}

/** Should a paste send this device's clipboard first? */
export function shouldSend(sig, last, newerThere) { return !newerThere && sig !== 'text:' && sig !== last; }

const count = (list) => (list.length === 1 ? list[0].name : list.length + ' files');
const listSig = (items) => signature('', items.map((f) => ({ name: f.name, sub: f.sub, size: f.size, lastModified: f.mod })));
const total = (list) => list.reduce((n, f) => n + (Number(f.size) || 0), 0);

async function walk(entry, sub, out) {
  if (out.length > MAX_FILES) throw new Error(TOO_MANY);
  if (entry.isFile) {
    const f = await new Promise((ok, no) => entry.file(ok, no));
    if (sub) f.sub = sub;                                // files.js sends it along
    out.push(f);
    return;
  }
  const r = entry.createReader(), dir = (sub ? sub + '/' : '') + entry.name;
  for (;;) {
    const list = await new Promise((ok, no) => r.readEntries(ok, no));   // hands out 100 at a time
    if (!list.length) return;
    for (const e of list) await walk(e, dir, out);
  }
}

/** The files of a paste or drop, those inside folders too. Reads dt before it first waits: afterwards dt is empty. */
export async function collect(dt, folders, say = toast) {
  const plain = Array.from(dt.files || []);
  const entries = Array.from(dt.items || []).filter((i) => i.kind === 'file').map((i) => (i.webkitGetAsEntry ? i.webkitGetAsEntry() : null));
  if (!entries.some((e) => e && e.isDirectory)) return plain;
  if (!folders) { say(NO_FOLDERS); return plain.filter((_, i) => !(entries[i] && entries[i].isDirectory)); }
  const out = [];
  for (const e of entries) if (e) await walk(e, '', out);
  if (!out.length) say('That folder is empty');
  return out;
}

/** Resolves to true when all of them arrived. */
async function sendFiles(list, sig) {
  const my = life, job = files.startJob('Copying ' + count(list) + ' to ' + io.host(), list);
  const me = sending = { sig, job, done: files.uploadAll('@clipboard', list, job, 'Copied to ' + io.host()).catch(() => false) };
  const ok = await me.done;
  if (sending === me) sending = null;
  if (ok) lastLocal = sig;
  if (native && my === life && document.hasFocus()) pushLocal().catch(() => { /* the clipboard is busy */ });   // it waited for this one
  return ok;
}

/** For a paste that waits for the files being sent: false when it must not go out, and why when they didn't arrive. */
async function arrived() {
  const my = life, { done, job } = sending;
  if (sending.pasting) return false;                     // Ctrl+V again out of impatience: the first one pastes it
  sending.pasting = true;
  const ok = await done;
  if (!ok && my === life && !job.cancelled) toast('Not pasted: the files didn\u2019t reach ' + io.host());
  return ok;
}
function noFiles() {
  toast('Not pasted: ' + io.host() + (caps.files ? ' doesn\u2019t let you send files' : ' can\u2019t take files from the clipboard'));
  return false;
}

/**
 * Ctrl+V in the session: bring the remote clipboard up to date. Resolves when the paste key may go out, to false when it
 * must not: what was copied here didn't get there, and something older would be pasted. dt: the page's paste event;
 * without one (a Ctrl+V button) the apps read the clipboard themselves.
 */
export async function beforePaste(dt) {
  if (!on()) return;
  if (!dt) {
    if (!native) return;
    try { return await pushLocal(true); } catch { toast('Not pasted: this device\u2019s clipboard can\u2019t be read right now'); return false; }
  }
  if (remoteNewer && !native) return;
  const my = life, text = dt.getData('text/plain') || '', some = !!dt.files && dt.files.length > 0, may = caps.files && io.perm().files, said = [];
  const read = some && may ? collect(dt, caps.folders, (m) => said.push(m)) : Promise.resolve([]);   // now: dt is empty after the first wait
  read.catch(() => {});
  let sig = signature(text, []), list = [];
  if (native && (some || text)) try {
    const n = await native.seq();
    if (my !== life) return false;
    if (seenSeq !== null && n !== seenSeq) { remoteNewer = false; missed = false; }   // copied here without leaving the window (Win+Shift+S)
    seenSeq = n; sig = 'seq:' + n;
  } catch { /* compare the content then */ }
  if (remoteNewer) return;
  if (some) {
    if (may) {
      try { list = await read; } catch (e) { toast(e.message || 'Can\u2019t read those files'); return false; }
      said.forEach((m) => toast(m));
      if (!list.length && !text) return false;           // collect() has said why
      if (list.length > MAX_FILES) { toast(TOO_MANY); return false; }   // else the host says so after 2000 of them
    } else if (!text) return noFiles();
  }
  if (list.length && !sig.startsWith('seq:')) sig = signature('', list);
  if (my !== life) return false;
  if (sending && sending.sig === sig && !sending.job.ended) return arrived();
  if (!shouldSend(sig, lastLocal, remoteNewer)) return;
  if (list.length) { sendFiles(list, sig); return arrived(); }
  if (io.send({ t: 'clipset', text })) lastLocal = sig;
}

/**
 * The apps: send what was copied on this device while its user was elsewhere, so that Paste in a menu works there too.
 * pasting: the user asked for it now, so also what was there before. Resolves as beforePaste does.
 */
async function pushLocal(pasting) {
  if (!native || !on() || !io.perm().input) return;
  if (sending && !pasting) return;                       // reading the clipboard anew would end that copy: its files have numbers
  const my = life, seq = await native.seq();
  let sig = 'seq:' + seq;
  if (my !== life) return false;
  if (seenSeq === null && !pasting) { seenSeq = seq; return; }   // only what is copied from now on goes there by itself
  if (sending && sending.sig === sig && !sending.job.ended) return pasting ? arrived() : undefined;
  if (seenSeq !== null && seq !== seenSeq) { remoteNewer = false; missed = false; }
  else if (!pasting || !shouldSend(sig, lastLocal, remoteNewer)) return;
  const c = await native.read(pasting);
  if (my !== life) return false;
  seenSeq = c.seq; sig = 'seq:' + c.seq;                 // reading can change the number
  if (sig === lastLocal || !on()) return;
  if (c.text) { if (io.send({ t: 'clipset', text: c.text })) lastLocal = sig; return; }
  if (pasting && typeof c.text !== 'string') { toast('Not pasted: what you copied here is hidden (a password)'); return false; }
  if (pasting && c.tooMany === true) { toast(TOO_MANY); return false; }
  const list = Array.isArray(c.files) ? c.files : [];
  if (!list.length) {
    if (!pasting || !c.why) return;
    toast('Not pasted: ' + c.why);
    return false;
  }
  if (!caps.files || !io.perm().files) return pasting ? noFiles() : undefined;
  if (!caps.folders && list.some((f) => f.sub)) { if (pasting) toast(NO_FOLDERS); return false; }
  if (!pasting && total(list) > MAX_AUTO_FILES) { toast('Press Ctrl+V to paste ' + count(list) + ' there', true); return false; }
  // as File objects, but read from the disk part by part
  const done = sendFiles(list.map((f, i) => ({ name: f.name, size: f.size, sub: f.sub, slice: (from, to) => ({ arrayBuffer: () => native.file(i, c.seq, from, to) }) })), sig);
  return pasting ? arrived() : done;
}

/** The text on this device's clipboard, for the box in the panel. */
export async function localText() {
  const c = native ? await native.read(true) : {};
  return typeof c.text === 'string' ? c.text : navigator.clipboard.readText();
}

/** Ask for the clipboard there. byUser: shown in the panel; else it also replaces the clipboard here. */
export function ask(byUser) {
  const now = Date.now();
  asks = asks.filter((a) => now - a.at < ANSWER_MS);     // a refused one is never answered
  asks.push({ byUser, at: now });
  return io.send({ t: 'clipget' });
}

/** Ctrl+C or Ctrl+X went to the remote device. */
export function copiedThere() {
  if (!on()) return;
  if (!copyTimer) before = remoteNewer;                  // else a second Ctrl+C within the wait would take its own guess for a fact
  remoteNewer = true;
  clearTimeout(copyTimer);
  copyTimer = setTimeout(() => { copyTimer = 0; if (caps.news) remoteNewer = before; else ask(false); }, caps.news ? NEWS_WAIT_MS : COPY_WAIT_MS);
}

/** The device there says that something new is on its clipboard. hidden: a password, which stays there. */
export function changedThere(hidden) {
  if (!on()) return;
  stopCopyTimer();
  remoteNewer = true;
  if (hidden) { missed = false; return; }
  if (document.hasFocus() || Date.now() - blurredAt < 3000) ask(false);
  else missed = true;                                    // don't take over the clipboard while someone works elsewhere
}
window.addEventListener('blur', () => { blurredAt = Date.now(); });
window.addEventListener('focus', async () => {
  if (native) { try { await pushLocal(); } catch { /* the clipboard is busy: Ctrl+V still works */ } }
  else if (!missed) remoteNewer = false;                 // back from another program: the copy may be from there
  if (missed && on()) { missed = false; ask(false); }
});

/** The host's answer to clipget. */
export async function onClip(m) {
  const my = life, nr = ++answers, asked = asks.shift();
  const text = typeof m.text === 'string' ? m.text : '', why = typeof m.why === 'string' ? m.why.slice(0, 300) : '';
  let items = (Array.isArray(m.files) ? m.files : []).slice(0, MAX_FILES);
  if (!items.every((f) => f && typeof f.name === 'string' && Number.isFinite(f.size) && f.size >= 0)) items = [];   // all or nothing: they are fetched by number
  const wasAuto = !!asked && !asked.byUser && on() && Date.now() - asked.at < (items.length ? LIST_MS : ANSWER_MS);
  $('clipOut').value = text;
  renderItems(items);
  const sig = items.length ? listSig(items) : '', again = retry && retry.sig === sig ? retry : null;
  if (retry) {                                           // it starts again now, or never
    retry.job.close(); retry = null;
    if (!again) files.note('The copy that was interrupted can\u2019t go on: something else is on the clipboard there now. Copy it there again.', true);
  }
  if (m.hidden === true) { remoteNewer = true; if (asked && asked.byUser) toast('The clipboard there is hidden (a password)', true); return; }
  if (why && !items.length && !text) { files.note(io.host() + ': ' + why); return; }
  // The numbers are those of the new list; a text leaves them as they are, and doesn't end what the user asked for.
  if (taking && taking.sig !== sig && !(text && taking.asked)) { taking.job.cancel('Stopped: something newer was copied there', taking.asked); taking = null; }
  if (offered && offered.sig !== sig) { offered.card.close(); offered = null; }
  if (m.tooMany === true) { files.note(TOO_MANY); return; }
  if (again) { bring(items, why, again.asked, again.seq); return; }
  if (!wasAuto) { toast(items.length || text ? 'Clipboard received' : 'The clipboard there is empty', true); return; }
  if (native && text) {
    try { const r = await native.setText(text); if (my === life) same(r); } catch { /* busy: the panel still has it */ }
    return;
  }
  if (text) {
    try { await navigator.clipboard.writeText(text); if (my === life) { lastLocal = signature(text, []); remoteNewer = false; } } catch { /* not allowed right now: the panel still has it */ }
    return;
  }
  if (!items.length || taking) return;                   // taking: announced twice, it is on its way
  if (native && native.begin) {
    if (total(items) <= MAX_AUTO_FETCH) bring(items, why);
    else offerCopy(items, sig, 'Copy to this PC', () => bring(items, why, true));
  } else if (!await takePicture(items) && my === life && nr === answers) offerCopy(items, sig, savesInParts() ? 'Save to Downloads' : 'Download', () => save(items, why));
}

function offerCopy(items, sig, label, fn) {
  if (offered) offered.card.close();
  offered = { sig, card: files.offer(count(items) + ' (' + fmtSize(total(items)) + (items.length === 1 ? ') was' : ') were') + ' copied on ' + io.host(), label, fn) };
}

function same(r) { seenSeq = r.seq; lastLocal = 'seq:' + r.seq; remoteNewer = false; }

/**
 * Fetch what was copied there. one(i, job) takes file i, end(job) finishes and returns the last words.
 * why: what had to be left out. how: as in taking.
 */
async function take(items, why, how, one, end) {
  if (taking) taking.job.cancel();
  const host = io.host(), job = files.startJob('Copying ' + count(items) + ' from ' + host, items);
  const me = taking = { sig: listSig(items), job, ...how };
  let i = 0;
  try {
    for (; i < items.length; i++) { await one(i, job); job.next(); }
    const said = await end(job);
    job.finish(said + (why ? '\nLeft out: ' + why : ''), true, !!why);
  } catch (e) {
    if (taking === me && me.again && e.message === files.LOST) lost(me);
    else job.finish('Couldn\u2019t copy ' + (items[i] ? items[i].name : count(items)) + ' from ' + host + ': ' + (e.message || 'failed'), false);
  }
  if (taking === me) taking = null;
}

/** Windows app: put it on this PC's clipboard, folders included. since: the seq of the one that starts over. */
async function bring(items, why, asked, since) {
  let id = null, done = false;
  const how = { again: true, asked, seq: since };
  await take(items, why, how, async (i, job) => {
    if (!i) {
      const g = await native.begin(since);
      id = g.id;
      if (taking && taking.job === job) taking.seq = g.seq;
    }
    await native.newFile(id, items[i].name, typeof items[i].sub === 'string' ? items[i].sub : '');
    await files.fetchBlob('@clipboard/' + i, items[i].name, (part) => native.data(id, part), items[i].size, job);
  }, async (job) => {
    if (job.ended) return '';
    const r = await native.commit(id, asked);
    done = true;
    if (r.kept) return 'Not put on the clipboard: you copied something else on this PC meanwhile.';
    same(r);
    return count(items) + (items.length === 1 ? ' is' : ' are') + ' ready. Press Ctrl+V on this PC.';
  });
  if (id !== null && !done) native.cancel(id).catch(() => { /* a newer copy has replaced it */ });
}

/** Phones and browsers can't put files on their clipboard: they are saved. */
function save(items, why) {
  let where = '';
  return take(items, why, { asked: true }, async (i, job) => { where = await files.saveRemote('@clipboard/' + i, items[i].name, items[i].size, job); },
    () => (where ? 'Saved ' + count(items) + ' in ' + where : 'Downloaded ' + count(items)));
}

/** One picture can go on the clipboard of phones and browsers too, if they allow it now. */
async function takePicture(items) {
  const f = items[0], my = life;
  if (items.length > 1 || !/\.png$/i.test(f.name) || f.size > MAX_AUTO_PICTURE || !globalThis.ClipboardItem) return false;
  const job = files.startJob('Copying ' + f.name + ' from ' + io.host(), items);
  try {
    // the promise form keeps the write tied to the key press in browsers that ask for one
    await navigator.clipboard.write([new ClipboardItem({ 'image/png': files.fetchBlob('@clipboard/0', f.name, null, f.size, job).then((b) => new Blob([b], { type: 'image/png' })) })]);
    const seq = native ? await native.seq() : 0;
    if (my !== life) return true;
    if (native) same({ seq }); else remoteNewer = false;
    job.finish('Picture copied to this device', true);
    return true;
  } catch {
    if (job.cancelled) return true;
    job.cancel(); job.close();
    return false;
  }
}

function renderItems(items) {
  const box = $('clipFiles');
  box.textContent = '';
  if (native && native.begin && items.length) {
    const all = el('button', { type: 'button', class: 'btn', text: 'Copy to this PC' });
    all.addEventListener('click', () => bring(items, '', true));
    box.appendChild(el('div', { class: 'row' }, [all]));
  }
  items.slice(0, 100).forEach((f, i) => {
    const b = el('button', { type: 'button', class: 'frow' }, [
      el('span', { class: 'ico' }), el('span', { class: 'nm', text: (typeof f.sub === 'string' && f.sub ? f.sub + '/' : '') + f.name }), el('span', { class: 'sz', text: fmtSize(Number(f.size)) }),
    ]);
    b.addEventListener('click', () => files.download('@clipboard/' + i, f.name, f.size, f.size));
    box.appendChild(b);
  });
}

// ---------------------------------------------------------------- drag and drop
let depth = 0;
const carriesFiles = (e) => !!e.dataTransfer && Array.from(e.dataTransfer.types || []).includes('Files');

/** Where dropped files go: the folder open under Files, else Downloads there, else nowhere yet. */
export function dropTarget(openFolder, downloads) { return openFolder || (downloads ? '@downloads' : ''); }

export function initDrop(root, openFiles) {
  const zone = $('dropZone');
  const end = () => { depth = 0; zone.hidden = true; };
  root.addEventListener('dragenter', (e) => {
    if (!carriesFiles(e) || !io.perm().files) return;
    e.preventDefault();
    depth++;
    const dir = dropTarget(files.openFolder(), caps.downloads);
    $('dropTxt').textContent = !dir ? 'Open a folder under Files first' : dir === '@downloads' ? 'Drop to send to Downloads on ' + io.host() : 'Drop to send to ' + dir;
    zone.hidden = false;
  });
  root.addEventListener('dragover', (e) => { if (carriesFiles(e)) { e.preventDefault(); e.dataTransfer.dropEffect = io.perm().files ? 'copy' : 'none'; } });
  root.addEventListener('dragleave', (e) => { if (carriesFiles(e) && depth > 0 && --depth === 0) end(); });
  root.addEventListener('drop', async (e) => {
    if (!carriesFiles(e)) return;
    e.preventDefault();                                 // never let the page open the file instead
    end();
    if (!io.perm().files) { toast('File access is not permitted'); return; }
    let list;
    try { list = await collect(e.dataTransfer, caps.folders); } catch (err) { toast(err.message || 'Can\u2019t read those files'); return; }
    if (!list.length) return;
    const dir = dropTarget(files.openFolder(), caps.downloads);
    if (!dir) { openFiles(); toast('Open the folder where the files should go'); return; }
    if (dir === '@downloads') files.uploadAll(dir, list, files.startJob('Sending ' + count(list) + ' to ' + io.host(), list), 'Saved in Downloads on ' + io.host());
    else files.uploadAll(dir, list);
  });
}
