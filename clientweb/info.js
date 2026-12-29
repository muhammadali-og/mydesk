// The Connection panel: how fast the picture is, and what a stutter comes from: the internet, the other PC or this device.
import { $, el } from './util.js';

/** What is wrong right now. s is one second: { fps, rtt, base (the lowest rtt), loss 0..1, behind (this device can't
 *  decode fast enough), hot (its processor is at its limit), quiet (seconds without anything from the host), host: its { new, sent, want, enc, held, cpu } or null }. */
export function judge(s) {
  const h = s.host, moving = !h || h.new >= 5;
  if (s.quiet >= 3) return 'silent';
  if (s.loss >= 0.03) return 'net';                      // before behind: lost packets make this device leave out pictures too
  if (s.behind) return 'here';
  // The other PC is to blame only when it leaves out pictures its screen had (want), and not because they wait for the internet.
  if (h && h.want >= 10 && h.sent < h.want * 0.7 && h.held < 25) return h.cpu >= 90 ? 'there' : 'heavy';
  // A processor at its limit, on either side, delays the answers and the sending just as a slow network does.
  const slow = s.rtt > Math.max(200, (s.base || 0) + 150) || (h && moving && h.held >= 25);
  if (slow) return h && moving && h.cpu >= 92 ? 'there' : s.hot ? 'here' : 'net';
  if (h && h.sent >= 20 && s.fps < h.sent * 0.6) return 'here';
  return h && !moving ? 'still' : 'good';
}
export const VERDICTS = {
  good: ['Good', 'Everything runs well.'],
  still: ['Good', 'Everything runs well. Nothing moves on that screen, so few pictures are sent.'],
  net: ['Slow internet', 'The internet between the two devices is slow right now. MyDesk sends fewer or coarser pictures until it recovers.'],
  silent: ['No answer', 'Nothing arrives from the other device. Its internet or yours is interrupted.'],
  there: ['That PC is busy', 'The processor of the other PC is at its limit, so it sends fewer pictures.'],
  heavy: ['Graphics chip is slow', 'The graphics chip of the other PC can’t prepare every picture. A game or video there, or a very large screen, can cause this.'],
  here: ['This device is busy', 'This device can’t show the pictures fast enough. Close other programs, or pick a lower quality.'],
};
const PAST = { net: 'Slow internet', silent: 'No answer from the other device', there: 'The other PC was busy', heavy: 'The graphics chip of the other PC was too slow', here: 'This device was too busy', lost: 'Connection lost' };

// Problems of this session, the newest first: { kind, at, until }. One that comes back within GAP_MS goes on.
const GAP_MS = 5000, KEEP = 20, STEADY = 3;   // STEADY: seconds in a row that make it true
let past = [], run = { kind: '', n: 0, at: 0 }, fine = 0, base = 0, quiet = 0, verdict = '', last = null, hostStat = null;
export function reset() { past = []; resumed(); }
/** A new connection: what was measured on the old one says nothing about it. */
export function resumed() { run = { kind: '', n: 0, at: 0 }; fine = 0; base = 0; quiet = 0; verdict = ''; last = hostStat = null; }
export function note(kind, now = Date.now(), from = now) {
  const p = past[0];
  if (p && p.kind === kind && now - p.until < GAP_MS) { p.until = now; return; }
  past.unshift({ kind, at: from, until: now });
  past.length = Math.min(past.length, KEEP);
}
// How busy this device is, where the browser tells (Chrome, Edge and the Windows app; not Android).
let hot = false;
try { new PressureObserver((r) => { hot = r.at(-1).state === 'critical'; }).observe('cpu', { sampleInterval: 1000 })?.catch(() => {}); } catch { /* unknown here */ }
export function onStat(m) {
  const n = (k) => (Number.isFinite(m[k]) ? m[k] : 0);
  hostStat = { new: n('new'), sent: n('sent'), want: n('want'), enc: n('enc'), held: n('held'), est: n('est'), cpu: n('cpu'), hw: m.hw === true, via: typeof m.via === 'string' ? m.via.slice(0, 100) : '', fresh: true };
}
/** One second of the viewer's own measurements (viewer.js). One bad second is no problem, and one good one not its end. */
export function sample(s, now = Date.now()) {
  if (s.rtt > 0) base = base ? Math.min(base, s.rtt) : s.rtt;
  quiet = hostStat && !hostStat.fresh && !s.kbs ? quiet + 1 : 0;
  if (hostStat) hostStat.fresh = false;
  last = { ...s, base, quiet, host: hostStat, hot };
  const k = judge(last);
  run = run.kind === k ? { ...run, n: run.n + 1 } : { kind: k, n: 1, at: now };
  fine = PAST[k] ? 0 : fine + 1;                         // 'good' and 'still' may take turns
  const sure = run.n >= STEADY || k === 'silent';        // silence has already lasted
  if (sure || (!PAST[k] && (!verdict || (PAST[verdict] && fine >= STEADY)))) verdict = k;
  if (sure && PAST[k]) note(k, now, run.at);
}
/** Bars of the signal, 0 to 3, -1 while it is measured. */
export const level = () => ({ good: 3, still: 3, here: 2, there: 2, heavy: 2, net: 1, silent: 0 })[verdict] ?? -1;
export const delay = () => (last && last.rtt > 0 ? Math.round(last.rtt) + ' ms' : '');
export const label = () => (verdict ? VERDICTS[verdict][0] : 'Measuring…');
/** Why the connection may have dropped: the last problem, when it was there just before. */
export const cause = (now = Date.now()) => (past[0] && past[0].kind !== 'lost' && now - past[0].until < 15000 ? PAST[past[0].kind] + ' just before.' : '');

const mbit = (kbit) => (kbit >= 1000 ? (kbit / 1000).toFixed(1) + ' Mbit/s' : Math.round(kbit) + ' kbit/s');
const clock = (t) => new Date(t).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
export const history = () => past.map((p) => [clock(p.at), PAST[p.kind] + (p.kind === 'lost' ? '' : ', ' + Math.max(1, Math.round((p.until - p.at) / 1000) + 1) + ' s')]);
export function facts(s = last) {
  if (!s) return [];
  const h = s.host, out = [['Pictures a second', String(s.fps)]];
  if (s.rtt > 0) out.push(['Delay, there and back', Math.round(s.rtt) + ' ms']);
  out.push(['Data right now', mbit(s.kbs * 8)]);
  if (h && h.est) out.push(['Possible, about', mbit(h.est)]);
  if (s.loss >= 0) out.push(['Lost on the way', (s.loss * 100).toFixed(s.loss && s.loss < 0.1 ? 1 : 0) + ' %']);
  if (h) out.push(['Processor of that PC', h.cpu + ' %']);
  if (h && h.sent) out.push(['Preparing it there', h.enc + ' ms, ' + (h.hw ? 'graphics chip' : 'processor')]);
  if (h && h.via) out.push(['Picture made by', h.via]);
  if (s.decode > 0) out.push(['Showing it here', Math.max(1, Math.round(s.decode)) + ' ms']);
  if (s.w) out.push(['Picture size', s.w + ' × ' + s.h]);
  if (s.route) out.push(['Path', s.route]);
  return out;
}
const rows = (box, list) => box.replaceChildren(...list.map(([k, v]) => el('div', null, [el('dt', { text: k }), el('dd', { text: v })])));
export function render() {
  const v = VERDICTS[verdict];
  $('infoVerdict').textContent = v ? v[1] : 'Measuring…';
  $('infoVerdict').classList.toggle('bad', !!PAST[verdict]);
  rows($('infoFacts'), facts());
  $('infoPast').hidden = !past.length;
  rows($('infoLog'), history());
}
/** The short form on the picture. */
export function renderLine(box) {
  if (!last) { box.hidden = true; return; }
  const parts = [last.fps + ' fps', ...(last.rtt > 0 ? [Math.round(last.rtt) + ' ms'] : []), mbit(last.kbs * 8), label()];
  box.replaceChildren(...parts.map((t) => el('span', { text: t })));
  box.classList.toggle('bad', !!PAST[verdict]);
  box.hidden = false;
}
