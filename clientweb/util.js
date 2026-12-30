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

const OUT = 'cubic-bezier(.33,1,.68,1)', edges = new WeakMap();
/** The mark of what is chosen stretches to its new place: its front edge goes first, the other one follows. The mark lies over the
 *  whole box of `to`; only what it shows is cut (clip-path). It can be sent elsewhere at any moment. */
export function slideMark(mark, to, round, still = false) {
  const W = mark?.offsetWidth, H = mark?.offsetHeight;
  if (!to || !W) return;
  const at = [to.offsetTop, W - to.offsetLeft - to.offsetWidth, H - to.offsetTop - to.offsetHeight, to.offsetLeft].map((v) => Math.max(0, v));
  const css = (a) => 'inset(' + a.map((v) => v.toFixed(1) + 'px').join(' ') + ' round ' + round + 'px)';
  const was = edges.get(mark);
  if (was && String(was) === String(at)) return;
  let from = was;
  if (was && mark.getAnimations?.().length) {            // on its way: from where it is now
    const now = (getComputedStyle(mark).clipPath.split('round')[0].match(/-?[\d.]+(?=px)/g) || []).map(Number);
    if (now.length) from = [now[0], now[1] ?? now[0], now[2] ?? now[0], now[3] ?? now[1] ?? now[0]];
  }
  edges.set(mark, at);
  mark.style.clipPath = css(at);
  for (const a of mark.getAnimations?.() || []) a.cancel();
  if (from && !still && !calm() && mark.animate) mark.animate([{ clipPath: css(from), easing: OUT }, { clipPath: css(at.map((v, i) => Math.min(v, from[i]))), offset: 0.4, easing: OUT }, { clipPath: css(at) }], 360);
}
/** A page comes in: its title rises from behind a line, the rest follows one after the other from the side it lies on. */
export function arrive(root, x = 0, y = 12) {
  if (calm() || !root.animate) return;
  const seen = [...root.querySelectorAll('h1, h2[tabindex], .card, .dev, .set-nav button, .looks button, .quiet, .over-card, .first, .rowbox, .note')]
    .filter((n) => n.offsetParent && !n.parentElement.closest('.card, .dev, .first, .quiet, .over-card, .set-nav button') && n.getBoundingClientRect().top < innerHeight).slice(0, 18);
  let i = 0;
  for (const n of seen) {
    if (/^H[12]$/.test(n.tagName)) n.animate([{ transform: 'translateY(100%)', clipPath: 'inset(0 0 100% 0)' }, { transform: 'none', clipPath: 'inset(0 0 -20% 0)' }], { duration: 380, easing: 'cubic-bezier(.16,1,.3,1)' });
    else n.animate([{ opacity: 0, transform: `translate(${x}px,${y}px)` }, { opacity: 1, transform: 'none' }], { duration: 300, delay: 30 * i++, easing: OUT, fill: 'backwards' });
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
/** A number that stays in one piece inside a sentence. */
export const whole = (s) => s.replace(/ /g, '\u00a0');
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
