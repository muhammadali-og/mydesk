// Clipboard between this device and the remote one: Ctrl+V sends what was copied here, Ctrl+C there
// brings it back. Also dropping files on the session. docs/PROTOCOL_V2.md B4a "clipboard", "upload".
import { $, el, LS, toast, fmtSize, saveBlob } from './util.js';
import * as files from './files.js';

const COPY_WAIT_MS = 300;              // the remote program needs a moment to fill its clipboard
const MAX_AUTO_PICTURE = 32 * 1024 * 1024;

let io = null;                         // { send(obj), perm(), host() }
let caps = { files: false, downloads: false };
let lastLocal = null;                  // what this device's clipboard held when both sides were last equal
let remoteNewer = false;               // something was copied there since: don't overwrite it
let auto = 0;                          // when we asked for a "clip" ourselves (ms), else 0
let copyTimer = 0;

export const enabled = () => LS.get('clipsync', '1') === '1';
export function setEnabled(on) { LS.set('clipsync', on ? 1 : 0); }

export function bind(x) { io = x; }
export function reset() {
  caps = { files: false, downloads: false };
  lastLocal = null; remoteNewer = false; auto = 0;
  clearTimeout(copyTimer);
  $('dropZone').hidden = true;
  $('clipFiles').textContent = '';
}
export function setCaps(hello) { caps = { files: hello.clipfiles === true, downloads: hello.downloads === true }; }

/** What a clipboard or drop holds, as one comparable string. */
export function signature(text, list) {
  return list.length ? 'files:' + list.map((f) => f.name + '/' + f.size).join('|') : 'text:' + text;
}

/** Should a paste send this device's clipboard first? */
export function shouldSend(sig, last, newerThere) { return !newerThere && sig !== 'text:' && sig !== last; }

/** Ctrl+V in the session: bring the remote clipboard up to date. Resolves when the paste key may go out. */
export async function beforePaste(dt) {
  if (!enabled() || !dt || !io.perm().clipboard) return;
  const list = caps.files && io.perm().files ? Array.from(dt.files || []) : [];
  const text = list.length ? '' : dt.getData('text/plain') || '';
  const sig = signature(text, list);
  if (!shouldSend(sig, lastLocal, remoteNewer)) return;
  if (list.length) {
    toast('Copying ' + (list.length === 1 ? list[0].name : list.length + ' files') + ' to ' + io.host() + '…', true);
    if (!await files.uploadAll('@clipboard', list)) return;
  } else if (!io.send({ t: 'clipset', text })) return;
  lastLocal = sig;
}

/** Ctrl+C or Ctrl+X went to the remote device: fetch the result. */
export function copiedThere() {
  if (!enabled() || !io.perm().clipboard) return;
  remoteNewer = true;
  clearTimeout(copyTimer);
  copyTimer = setTimeout(() => { auto = Date.now(); io.send({ t: 'clipget' }); }, COPY_WAIT_MS);
}
window.addEventListener('focus', () => { remoteNewer = false; });   // back from another program: the copy may be from there

/** The host's answer to clipget. */
export async function onClip(m) {
  const wasAuto = Date.now() - auto < 5000;   // a late answer must not replace this device's clipboard
  auto = 0;
  const text = typeof m.text === 'string' ? m.text : '';
  const items = (Array.isArray(m.files) ? m.files : []).filter((f) => f && typeof f.name === 'string').slice(0, 100);
  $('clipOut').value = text;
  renderItems(items);
  if (!wasAuto) { toast(items.length || text ? 'Clipboard received' : 'The clipboard there is empty', true); return; }
  const pic = items.length === 1 && /\.png$/i.test(items[0].name) && items[0].size <= MAX_AUTO_PICTURE && globalThis.ClipboardItem;
  try {
    if (text) { await navigator.clipboard.writeText(text); lastLocal = signature(text, []); remoteNewer = false; }
    else if (pic) {
      // the promise form keeps the write tied to the key press in browsers that ask for one
      await navigator.clipboard.write([new ClipboardItem({ 'image/png': files.fetchBlob('@clipboard/0', items[0].name).then((b) => new Blob([b], { type: 'image/png' })) })]);
      remoteNewer = false;
      toast('Picture copied to this device', true);
    } else if (items.length) toast(items.length + (items.length === 1 ? ' file' : ' files') + ' copied there. Download from the Clipboard panel.', true);
  } catch { /* not allowed right now: the panel still has it */ }
}

function renderItems(items) {
  const box = $('clipFiles');
  box.textContent = '';
  items.forEach((f, i) => {
    const b = el('button', { type: 'button', class: 'frow' }, [
      el('span', { class: 'ico' }), el('span', { class: 'nm', text: f.name }), el('span', { class: 'sz', text: fmtSize(Number(f.size)) }),
    ]);
    b.addEventListener('click', () => files.fetchBlob('@clipboard/' + i, f.name).then((blob) => saveBlob(blob, f.name)).catch(() => { /* shown in the row */ }));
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
    const entries = Array.from(e.dataTransfer.items || []).map((i) => i.webkitGetAsEntry && i.webkitGetAsEntry());
    const list = Array.from(e.dataTransfer.files).filter((_, i) => !(entries[i] && entries[i].isDirectory));
    if (list.length < e.dataTransfer.files.length) toast('Folders can’t be sent. Zip them first.');
    if (!list.length) return;
    const dir = dropTarget(files.openFolder(), caps.downloads);
    if (!dir) { openFiles(); toast('Open the folder where the files should go'); return; }
    toast('Sending ' + (list.length === 1 ? list[0].name : list.length + ' files') + '…', true);
    if (await files.uploadAll(dir, list)) toast(dir === '@downloads' ? 'Saved in Downloads on ' + io.host() : 'Sent to ' + dir, true);
  });
}
