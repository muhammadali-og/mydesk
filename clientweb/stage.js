// The big picture behind connecting and signing in: the view of a device grows out of its tile, stands behind the
// sign-in card, lifts off the remote picture and goes back into the tile. Only transform and opacity move, so nothing here
// can hold up the video; once a session runs the layer is empty and hidden.
import { $, calm } from './util.js';
import { master, MASTER } from './place.js';

const GROW = 440, SHRINK = 320, STEPS = 30;
const box = $('place'), land = $('placeLand');
let on = null;                     // { fp, night } while it is up
let flight = null;                 // { anims, end } while it moves

const bezier = (x1, y1, x2, y2) => (x) => {   // y of a CSS curve at x
  let lo = 0, hi = 1, t = x;
  const at = (a, b) => 3 * a * t * (1 - t) ** 2 + 3 * b * t * t * (1 - t) + t ** 3;
  for (let i = 0; i < 20; i++) { t = (lo + hi) / 2; if (at(x1, x2) < x) lo = t; else hi = t; }
  return at(y1, y2);
};
const glide = bezier(0.32, 0.72, 0, 1);

/** Where the middle of the horizon stands in the window and how large the drawing is there: in the part the card leaves free. */
function frame() {
  const W = innerWidth, H = innerHeight, card = document.querySelector('.screen:not([hidden]) .signcard');
  let w = W, h = H;
  if (card) { if (card.offsetLeft > W * 0.3) w = card.offsetLeft; else h = Math.max(card.offsetTop, 60); }
  const x = w / 2, y = h * 0.6;
  // 0.86: the landmark keeps its distance to the edges. The others: the drawing covers the whole window.
  return { x, y, s: Math.max(Math.min(w, h) * 0.86 / 200, x / 300, (W - x) / 300, y / 320, (H - y) / 520) };
}
let stands = null;                 // the frame() the drawing was put into
function put(svg, f = frame()) {
  stands = f;
  Object.assign(svg.style, { left: f.x + MASTER.x * f.s + 'px', top: f.y + MASTER.y * f.s + 'px', width: MASTER.w * f.s + 'px', height: MASTER.h * f.s + 'px' });
}
function fill(fp, night) {
  on = { fp, night };
  land.innerHTML = master(fp, night);        // our own drawing: nothing from outside is in it but digits
  put(land.firstElementChild);
}
/** Away at once. */
export function clear() { stop(); empty(); }
function empty() { on = null; box.hidden = true; box.className = ''; land.textContent = ''; }
function stop() { if (flight) { const f = flight; flight = null; for (const a of f.anims) a.cancel(); f.end(); } }

/** From the picture `from` (a rectangle in the window) to the whole window. Both boxes are scaled unevenly, so the
 *  inner one undoes what the outer one does to the drawing. */
function path(from, home) {
  const W = innerWidth, H = innerHeight, f = frame(), s0 = Math.min(from.width, from.height) / 200, x0 = from.left + from.width / 2, y0 = from.top + from.height * 0.6;
  const outer = [], inner = [], px = (v) => v.toFixed(3) + 'px';
  for (let i = 0; i <= STEPS; i++) {
    const p = home ? 1 - glide(i / STEPS) : glide(i / STEPS), m = (a, b) => a + (b - a) * p;
    const rx = m(from.left, 0), ry = m(from.top, 0), sx = m(from.width / W, 1), sy = m(from.height / H, 1), k = m(s0, f.s) / f.s;
    outer.push({ transform: `translate(${px(rx)},${px(ry)}) scale(${sx},${sy})` });
    inner.push({ transform: `translate(${px((m(x0, f.x) - rx) / sx - k / sx * f.x)},${px((m(y0, f.y) - ry) / sy - k / sy * f.y)}) scale(${k / sx},${k / sy})` });
  }
  return [outer, inner];
}
const seen = (r) => r && r.width > 0 && r.bottom > 0 && r.top < innerHeight;

/** Shows the view of a device over the whole window; it grows out of `tile` when that is in sight. done(): it stands. */
export function open(fp, night, tile, done = () => {}) {
  stop();
  const r = tile?.getBoundingClientRect();
  box.hidden = false;
  box.className = '';
  fill(fp, night);
  const stand = done;
  done = () => { if (on && !box.classList.contains('leaving')) box.classList.add('calling'); stand(); };   // the landmark comes alive once it stands
  if (calm() || !box.animate) { done(); return; }
  if (seen(r)) {
    const [a, b] = path(r);
    run([box.animate(a, { duration: GROW, fill: 'both' }), land.animate(b, { duration: GROW, fill: 'both' })], done);
  } else run([box.animate([{ opacity: 0 }, { opacity: 1 }], { duration: 160 })], done);
}
function run(anims, end) {
  const mine = { anims, end };
  flight = mine;
  anims[0].onfinish = () => { if (flight === mine) { stop(); refit(); } };
}
/** The card has another size now (a form came, the keyboard opened): the drawing glides into the room that is left. */
function refit() {
  if (!on || flight || box.classList.contains('leaving')) return;
  const a = stands, b = frame(), k = a.s / b.s;
  if (Math.abs(a.x - b.x) + Math.abs(a.y - b.y) < 1 && Math.abs(k - 1) < 0.01) return;
  for (const s of land.children) put(s, b);
  if (!calm() && land.animate) land.animate([{ transform: `translate(${a.x - b.x * k}px,${a.y - b.y * k}px) scale(${k})` }, { transform: 'none' }], { duration: 320, easing: 'cubic-bezier(.32,.72,0,1)' });
}
if (globalThis.ResizeObserver) new ResizeObserver(refit).observe(document.querySelector('.signcard'));
/** Back into the tile (or away, when it is not in sight). The window under it can be used at once. */
export function back(tile, fp) {
  const r = tile?.getBoundingClientRect();
  if (!on && fp && !calm() && seen(r)) { box.hidden = false; fill(fp, false); }   // a session ends: its place comes back from behind it
  if (!on) return;
  stop();
  box.classList.add('leaving');
  if (calm() || !box.animate) { empty(); return; }
  if (seen(r)) {
    const [a, b] = path(r, true);
    run([box.animate(a, { duration: SHRINK, fill: 'both' }), land.animate(b, { duration: SHRINK, fill: 'both' })], empty);
  } else run([box.animate([{ opacity: 1 }, { opacity: 0 }], { duration: 200, fill: 'both' })], empty);
}
/** The remote picture is there: the view lifts off it. */
export function lift() {
  if (!on || box.classList.contains('leaving')) return;
  box.classList.add('leaving');
  if (!box.animate) { stop(); empty(); return; }
  const rest = flight;                       // still growing: it goes on while it fades
  run([box.animate([{ opacity: 1 }, { opacity: 0 }], { duration: calm() ? 120 : 220, easing: 'ease-out', fill: 'both' }), ...(rest ? rest.anims : [])], () => { rest?.end(); empty(); });
}
/** The device answered: the fog lifts at a first contact, the sun rises over one that was thought to be asleep. */
export function reveal(fp) {
  if (!on || (on.fp === fp && !on.night)) return;
  const old = land.lastElementChild;
  on = { fp, night: false };
  old.insertAdjacentHTML('afterend', master(fp, false));
  put(old.nextElementSibling);
  sunrise(old.nextElementSibling, () => old.remove(), 900);
}
export const isUp = () => !!on && !box.classList.contains('leaving');
/** Nobody is being called any more: the landmark rests. */
export const rest = () => box.classList.remove('calling');
addEventListener('resize', () => { if (!on) return; stop(); if (on) for (const s of land.children) put(s); });

/** A day view that has just been laid over the night: it fades in and its sun comes up from behind the land. */
export function sunrise(day, done, ms = 1400) {
  if (!day.animate) { done(); return; }
  const quiet = calm(), a = day.animate([{ opacity: 0 }, { opacity: 1 }], { duration: quiet ? 300 : ms * 0.65, easing: 'ease-out' });
  const sun = day.querySelector('.sun');
  if (!quiet && sun) sun.animate([{ transform: 'translateY(120px)' }, { transform: 'none' }], { duration: ms, easing: 'cubic-bezier(.22,.61,.36,1)' });
  a.onfinish = done;
}
