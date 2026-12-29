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

export function toast(msg, info) {
  const box = $('toasts');
  const t = el('div', { class: 'toast' + (info ? ' info' : ''), text: String(msg) });
  box.appendChild(t);
  setTimeout(() => t.remove(), clamp(t.textContent.length * 60, 3500, 9000));   // time to read it
  while (box.children.length > 3) box.firstChild.remove();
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
  return Math.floor(s / 86400) + ' d ago';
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
