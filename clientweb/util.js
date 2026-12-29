// Small DOM / storage helpers shared by all modules. DOM building uses textContent only (never innerHTML).
export const $ = (id) => document.getElementById(id);
export const clamp = (v, lo, hi) => Math.min(hi, Math.max(lo, v));

export const LS = {
  get(k, d) { try { const v = localStorage.getItem('mydesk.' + k); return v === null ? d : v; } catch { return d; } },
  set(k, v) { try { localStorage.setItem('mydesk.' + k, String(v)); } catch { /* ignore */ } },
  del(k) { try { localStorage.removeItem('mydesk.' + k); } catch { /* ignore */ } },
};

export function el(tag, props, children) {
  const n = document.createElement(tag);
  if (props) {
    for (const k of Object.keys(props)) {
      if (k === 'class') n.className = props[k];
      else if (k === 'text') n.textContent = props[k];
      else n.setAttribute(k, props[k]);
    }
  }
  if (children) for (const c of children) n.appendChild(c);
  return n;
}

/** Copies a text; false when this device does not let us. */
export async function copyText(text) {
  try { await navigator.clipboard.writeText(text); return true; } catch {     // no permission or not a secure page
    const t = el('textarea', { class: 'offscreen' }), had = document.activeElement;
    t.value = text;
    document.body.appendChild(t); t.select();
    try { return document.execCommand('copy'); } catch { return false; } finally { t.remove(); had?.focus({ preventScroll: true }); }
  }
}

export function toast(msg, info) {
  const box = $('toasts');
  const t = el('div', { class: 'toast' + (info ? '' : ' bad'), text: String(msg) });
  box.appendChild(t);
  setTimeout(() => { t.classList.add('out'); setTimeout(() => t.remove(), 180); }, clamp(t.textContent.length * 65, 3500, 9000));     // long enough to read
  while (box.children.length > 3) box.firstChild.remove();
}
/** What was said about a session has no place after it. */
export function clearToasts() { $('toasts').textContent = ''; }

let asked = null;
/** A question in our own box. text: "Title?\n\nMore about it". yes: what the button does ("Disconnect"). Resolves to true or false. */
export function ask(text, yes, danger = false) {
  const d = $('askDlg'), cut = text.indexOf('\n\n');
  asked?.(false);
  if (d.open) d.close('');
  $('askTitle').textContent = cut < 0 ? text : text.slice(0, cut);
  $('askTxt').textContent = cut < 0 ? '' : text.slice(cut + 2);
  $('askOk').textContent = yes;
  $('askOk').className = 'btn ' + (danger ? 'fill-bad' : 'primary');
  d.returnValue = '';
  d.showModal();
  $(danger ? 'askNo' : 'askOk').focus();
  d.onclose = () => { if (!d.open) asked?.(d.returnValue === 'ok'); };
  return new Promise((done) => { asked = (yes) => { asked = null; done(yes); }; });
}
/** The thing asked about is gone: that is a no. */
export function closeAsk() { if ($('askDlg').open) $('askDlg').close(''); }

export const calm = () => !!globalThis.matchMedia?.('(prefers-reduced-motion: reduce)').matches;
/** Changes a list so that what stays glides to its new place and what is new fades in. */
export function glide(list, change) {
  if (calm() || !list.animate || !list.offsetParent) { change(); return; }
  const was = new Map([...list.children].map((n) => [n, n.getBoundingClientRect()]));
  change();
  for (const n of list.children) {
    const a = was.get(n), b = n.getBoundingClientRect();
    if (b.top > innerHeight) break;
    if (!a) { if (was.size) n.animate([{ opacity: 0 }, { opacity: 1 }], 200); }
    else if (a.left !== b.left || a.top !== b.top) n.animate([{ transform: `translate(${a.left - b.left}px,${a.top - b.top}px)` }, { transform: 'none' }], { duration: 220, easing: 'cubic-bezier(.23,1,.32,1)' });
  }
}

export function fmtSize(n) {
  if (!Number.isFinite(n) || n < 0) return '';
  const u = ['B', 'KB', 'MB', 'GB', 'TB'];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (i === 0 ? n : n.toFixed(n < 10 ? 1 : 0)) + ' ' + u[i];
}

/** "1234567890" -> "1 234 567 890" (also formats partial input) */
export function fmtId(id) {
  const d = String(id).replace(/\D/g, '');
  return (d.slice(0, 1) + ' ' + d.slice(1).replace(/(\d{3})(?=\d)/g, '$1 ')).trim();
}

export function timeAgo(ts) {
  if (!ts) return 'never';
  const s = Math.max(0, (Date.now() - ts) / 1000);
  if (s < 60) return 'just now';
  if (s < 3600) return Math.floor(s / 60) + ' min ago';
  if (s < 86400) return Math.floor(s / 3600) + ' h ago';
  const d = Math.floor(s / 86400);
  return d === 1 ? 'yesterday' : d + ' days ago';
}

let saver = null, opener = null;
/** The Android app writes into the phone's Downloads itself: a WebView can't download what the page holds. open: part by part. */
export function setSaver(fn, open) { saver = fn || null; opener = open || null; }
/** { write(bytes), end(), drop() } for a new file in the phone's Downloads; null when only saveBlob can save here. */
export const openSave = async (name) => (opener ? opener(name) : null);
export const savesInParts = () => !!opener;

/** Save a file on this device. Returns true when a message about it follows by itself. */
export function saveBlob(blob, name) {
  if (saver) {
    saver(blob, name).then((where) => toast('Saved in ' + where, true), (e) => toast('Couldn’t save ' + name + ': ' + (e.message || 'failed')));
    return true;
  }
  const url = URL.createObjectURL(blob);
  const a = el('a', { href: url, download: name });
  a.style.display = 'none';
  document.body.appendChild(a);
  a.click();
  setTimeout(() => { a.remove(); URL.revokeObjectURL(url); }, 4000);
  return false;
}
