// Remote screen viewer: frame decode queue + ack, zoom/pan, touch gestures, desktop mouse/keyboard,
// soft keyboard, special keys, quality presets, monitor picker. Adapted from the v1 web client; the
// transport is abstracted behind setSender() (JSON goes over the MDP channel).
import { $, el, LS, clamp } from './util.js';

const clamp01 = (v) => clamp(v, 0, 1);
const now = () => performance.now();

const stage = $('stage'), wrap = $('wrap'), canvas = $('screen'), kbd = $('kbd');
const ctx = canvas.getContext('2d', { alpha: false });
export { canvas };

let sender = () => false;
const hooks = { renderTools() {}, onStatus() {}, keyCapture() {}, async beforePaste() {}, copied() {} };
export function setSender(fn) { sender = fn; }
export function setHooks(h) { Object.assign(hooks, h); }

// ---------------------------------------------------------------- state
let gen = 0;                       // bumped on reset: stale async work is dropped
const frameQ = [];
let pumping = false;
let streamW = 16, streamH = 9;
let monitors = [], curMonitor = 0;
let cfgState = { quality: 0, fps: 0, scale: 0 };
let appliedPreset = false;
let permInput = true, userViewOnly = false;
let inputMode = LS.get('mode', 'touch') === 'trackpad' ? 'trackpad' : 'touch';
let qualityName = LS.get('quality', '');
const cursor = { x: 0.5, y: 0.5 };
const view = { z: 1, ox: 0, oy: 0 };
let base = { w: 0, h: 0, sw: 0, sh: 0 };
const stats = { frames: 0, bytes: 0, fps: 0, kbs: 0 };

// fps is for JPEG frames; vfps when the screen comes as a video track (cheap per frame, so smoother).
export const QUALITY = {
  saver: { label: 'Data saver', quality: 35, fps: 8, vfps: 15, scale: 0.5 },
  balanced: { label: 'Balanced', quality: 55, fps: 15, vfps: 30, scale: 0.75 },
  high: { label: 'High', quality: 80, fps: 24, vfps: 30, scale: 1.0 },
};

// ---------------------------------------------------------------- video track
// A P2P connection may carry the screen as an H.264 WebRTC track (docs/PROTOCOL_P2P.md); the host
// says so in hello.video. Each decoded frame is drawn onto the same canvas, so zoom, input mapping
// and recording work unchanged.
const videoEl = document.createElement('video');
videoEl.muted = true; videoEl.playsInline = true; videoEl.autoplay = true;
// In the page (not detached) so every browser keeps decoding it; invisible, the canvas shows it.
videoEl.style.cssText = 'position:fixed;left:0;top:0;width:1px;height:1px;opacity:0;pointer-events:none';
document.body.appendChild(videoEl);
const VIDEO_WATCHDOG_MS = 5000;     // no decoded picture by then: ask the host for JPEG frames
let videoOn = false, videoRx = null, videoBytes = -1, videoWatch = 0;
const fpsFor = (p) => (videoOn ? p.vfps : p.fps);

/** The connection's incoming video track (or null). Called on every connect and resume. */
export function setVideo(track, receiver) {
  videoRx = track ? receiver || null : null;
  videoBytes = -1;
  videoEl.srcObject = track ? new MediaStream([track]) : null;
  if (track) videoEl.play().catch(() => { /* autoplay of muted video is allowed; retried on the next frame */ });
}

function drawVideo() {
  // Skip frames of another size (monitor or scale change) until the matching hello resized the canvas;
  // the encoder pads odd sizes by one pixel.
  if (videoOn && videoEl.videoWidth && Math.abs(videoEl.videoWidth - streamW) <= 1 && Math.abs(videoEl.videoHeight - streamH) <= 1) {
    ctx.drawImage(videoEl, 0, 0);   // a padded (even) size is cropped by the canvas
    stats.frames++;
  }
  if (videoEl.requestVideoFrameCallback) videoEl.requestVideoFrameCallback(drawVideo);
  else requestAnimationFrame(drawVideo);
}
if (videoEl.requestVideoFrameCallback) videoEl.requestVideoFrameCallback(drawVideo);
else requestAnimationFrame(drawVideo);

async function videoKbs() {
  if (!videoRx) return 0;
  let total = 0;
  try { (await videoRx.getStats()).forEach((r) => { if (r.type === 'inbound-rtp') total = r.bytesReceived || 0; }); } catch { return 0; }
  const d = videoBytes < 0 ? 0 : total - videoBytes;   // the first sample only sets the baseline
  videoBytes = total;
  return d > 0 ? d : 0;
}

export const getStats = () => ({ fps: stats.fps, kbs: stats.kbs, w: streamW, h: streamH, video: videoOn });
export const getMonitors = () => ({ list: monitors, cur: curMonitor });
export const getMode = () => inputMode;
export const isViewOnly = () => userViewOnly || !permInput;
export const isUserViewOnly = () => userViewOnly;
export const kbdFocused = () => document.activeElement === kbd;

const send = (o) => sender(o);
const sendInput = (o) => (isViewOnly() ? false : sender(o));

export function setPermInput(b) {
  permInput = !!b;
  if (!permInput) { releaseHeld(); clearMods(); }
  syncKeyCapture();
}
export function setUserViewOnly(b) {
  userViewOnly = !!b;
  if (userViewOnly) { releaseHeld(); clearMods(); }
  syncKeyCapture();
}
export function toggleMode() {
  inputMode = inputMode === 'touch' ? 'trackpad' : 'touch';
  LS.set('mode', inputMode);
  return inputMode;
}

/** Start of a new session (or after it ended). */
export function reset() {
  gen++;
  frameQ.length = 0;
  releaseAll();
  monitors = []; curMonitor = 0;
  setDrawing(false); rightNext = false;
  videoOn = false; clearTimeout(videoWatch);
  cfgState = { quality: 0, fps: 0, scale: 0 };
  appliedPreset = false;
  wantMonitor = null;
  userViewOnly = false; permInput = true;
  view.z = 1;
  stats.frames = 0; stats.bytes = 0; stats.fps = 0; stats.kbs = 0;
  ctx.fillStyle = '#000';
  ctx.fillRect(0, 0, canvas.width, canvas.height);
  if (document.activeElement === kbd) kbd.blur();
  clearMods();
  layout();
  syncKeyCapture();
}

let wantMonitor = null;            // monitor to restore after a resumed session

/** The connection dropped: forget held keys/buttons (the host released them) but keep the last frame. */
export function suspend() { releaseAll(); }

/** A dropped session was resumed on a new connection: drop stale frames, re-apply the quality preset and monitor. */
export function resumed() {
  gen++;
  frameQ.length = 0;
  releaseAll();
  appliedPreset = false;
  wantMonitor = curMonitor;
}

// ---------------------------------------------------------------- session messages
export function handleHello(m) {
  monitors = Array.isArray(m.monitors) ? m.monitors : [];
  curMonitor = Number.isFinite(m.monitor) ? m.monitor : 0;
  if (wantMonitor !== null) {
    const want = wantMonitor;
    wantMonitor = null;
    if (want !== curMonitor && monitors.some((x) => x && x.i === want)) send({ t: 'mon', i: want });
  }
  cfgState = { quality: m.quality, fps: m.fps, scale: m.scale };
  videoOn = !!m.video && !!videoEl.srcObject;
  clearTimeout(videoWatch);
  if (m.video && !videoOn) send({ t: 'novideo' });   // the host sends video we never received
  if (videoOn) {
    videoEl.play().catch(() => {});
    const g = gen;
    videoWatch = setTimeout(() => {    // e.g. a browser that can't decode this stream
      if (g === gen && videoOn && !videoEl.videoWidth) { videoOn = false; send({ t: 'novideo' }); }
    }, VIDEO_WATCHDOG_MS);
  }
  if (m.w > 0 && m.h > 0) resizeCanvas(m.w, m.h);
  renderMonitors();
  renderQuality();
  hooks.renderTools();
  if (!appliedPreset) {
    appliedPreset = true;
    const p = QUALITY[qualityName];
    if (p && (p.quality !== m.quality || fpsFor(p) !== m.fps || p.scale !== m.scale)) {
      send({ t: 'cfg', quality: p.quality, fps: fpsFor(p), scale: p.scale });
    }
  }
}

// ---------------------------------------------------------------- frames
// Frame (all little endian): u8 type=1, u8 flags, u32 seq, u16 w, u16 h, u16 count (12 bytes),
// then count * { u16 x, u16 y, u16 w, u16 h, u32 len, len bytes JPEG } (12-byte rect header).
// `p` is a Uint8Array view whose byteOffset is NOT 0 (the inner type byte was stripped), so the
// DataView must be created with p.byteOffset explicitly.
function parseFrame(p) {
  if (p.byteLength < 12) return null;
  const dv = new DataView(p.buffer, p.byteOffset, p.byteLength);
  if (dv.getUint8(0) !== 1) return null;
  const f = {
    flags: dv.getUint8(1),
    seq: dv.getUint32(2, true),
    w: dv.getUint16(6, true),
    h: dv.getUint16(8, true),
    rects: [],
  };
  const count = dv.getUint16(10, true);
  let off = 12;
  for (let i = 0; i < count; i++) {
    if (off + 12 > p.byteLength) break;
    const x = dv.getUint16(off, true), y = dv.getUint16(off + 2, true);
    const w = dv.getUint16(off + 4, true), h = dv.getUint16(off + 6, true);
    const len = dv.getUint32(off + 8, true);
    off += 12;
    if (off + len > p.byteLength) break;
    f.rects.push({ x, y, w, h, bytes: p.subarray(off, off + len) });
    off += len;
  }
  return f;
}

async function drawFrame(p, g) {
  const f = parseFrame(p);
  if (!f) return;
  if (f.w > 0 && f.h > 0 && (f.w !== canvas.width || f.h !== canvas.height)) resizeCanvas(f.w, f.h);
  const decoded = await Promise.all(f.rects.map((r) =>
    createImageBitmap(new Blob([r.bytes], { type: 'image/jpeg' })).catch(() => null)));
  if (g !== gen) { for (const b of decoded) if (b) b.close(); return; }
  for (let i = 0; i < decoded.length; i++) {
    const bmp = decoded[i];
    if (!bmp) continue;
    ctx.drawImage(bmp, f.rects[i].x, f.rects[i].y);
    bmp.close();
  }
  stats.frames++;
  send({ t: 'ack', seq: f.seq });   // the host keeps at most 2 unacked frames in flight
}

async function pump() {
  if (pumping) return;
  pumping = true;
  try {
    while (frameQ.length) {
      const item = frameQ.shift();
      if (item.gen !== gen) continue;
      try { await drawFrame(item.p, item.gen); } catch { /* keep going */ }
    }
  } finally { pumping = false; }
}

export function handleFrame(p) {
  stats.bytes += p.byteLength;
  frameQ.push({ p, gen });
  pump();
}

function resizeCanvas(w, h) {
  streamW = w; streamH = h;
  if (canvas.width !== w || canvas.height !== h) { canvas.width = w; canvas.height = h; }
  layout();
  hooks.onStatus();
}

// ---------------------------------------------------------------- view (zoom / pan)
export function layout() {
  const sw = stage.clientWidth, sh = stage.clientHeight;
  if (!sw || !sh) return;
  const ar = streamW / streamH;
  let bw = sw, bh = sw / ar;
  if (bh > sh) { bh = sh; bw = sh * ar; }
  base = { w: bw, h: bh, sw, sh };
  wrap.style.width = bw + 'px';
  wrap.style.height = bh + 'px';
  clampView();
  applyView();
}
function clampView() {
  view.z = clamp(view.z, 1, 8);
  const dw = base.w * view.z, dh = base.h * view.z;
  view.ox = dw <= base.sw ? (base.sw - dw) / 2 : clamp(view.ox, base.sw - dw, 0);
  view.oy = dh <= base.sh ? (base.sh - dh) / 2 : clamp(view.oy, base.sh - dh, 0);
}
function applyView() { wrap.style.transform = 'translate(' + view.ox + 'px,' + view.oy + 'px) scale(' + view.z + ')'; }
function zoomAt(cx, cy, factor) {
  const r = stage.getBoundingClientRect();
  const fx = cx - r.left, fy = cy - r.top;
  const nz = clamp(view.z * factor, 1, 8);
  const k = nz / view.z;
  view.ox = fx - (fx - view.ox) * k;
  view.oy = fy - (fy - view.oy) * k;
  view.z = nz;
  clampView();
  applyView();
}
function panBy(dx, dy) { view.ox += dx; view.oy += dy; clampView(); applyView(); }
export function resetView() { view.z = 1; clampView(); applyView(); }

function toNorm(cx, cy) {
  const r = canvas.getBoundingClientRect();
  if (!r.width || !r.height) return { x: 0.5, y: 0.5 };
  return { x: clamp01((cx - r.left) / r.width), y: clamp01((cy - r.top) / r.height) };
}

window.addEventListener('resize', layout);
if (window.visualViewport) window.visualViewport.addEventListener('resize', layout);
document.addEventListener('fullscreenchange', () => setTimeout(layout, 50));
document.addEventListener('webkitfullscreenchange', () => setTimeout(layout, 50));
document.addEventListener('gesturestart', (e) => e.preventDefault());
document.addEventListener('gesturechange', (e) => e.preventDefault());

// ---------------------------------------------------------------- input primitives
let rafId = 0, pendingMove = null;
const wheelAcc = { dx: 0, dy: 0 };
const heldButtons = new Set();
const heldKeys = new Set();

function scheduleFlush() { if (!rafId) rafId = requestAnimationFrame(flush); }
function flush() {
  rafId = 0;
  if (pendingMove) { sendInput({ t: 'mm', x: pendingMove.x, y: pendingMove.y }); pendingMove = null; }
  if (Math.abs(wheelAcc.dx) >= 1 || Math.abs(wheelAcc.dy) >= 1) {
    const dx = Math.trunc(wheelAcc.dx), dy = Math.trunc(wheelAcc.dy);
    wheelAcc.dx -= dx; wheelAcc.dy -= dy;
    sendInput({ t: 'wh', dy, dx });
  }
}
function moveTo(x, y) { cursor.x = x; cursor.y = y; pendingMove = { x, y }; scheduleFlush(); }

/** Zoomed in, the picture follows the pointer so it never leaves the screen (trackpad mode). */
export function follow(v, b, c) {
  const axis = (o, size, screen, at) => {
    const edge = screen * 0.2, pos = o + at * size;
    if (size <= screen) return o;
    return pos < edge ? o + edge - pos : pos > screen - edge ? o + screen - edge - pos : o;
  };
  return { ox: axis(v.ox, b.w * v.z, b.sw, c.x), oy: axis(v.oy, b.h * v.z, b.sh, c.y) };
}
function moveNow(x, y) { cursor.x = x; cursor.y = y; pendingMove = null; sendInput({ t: 'mm', x, y }); }
function wheel(dx, dy) { wheelAcc.dx += dx; wheelAcc.dy += dy; scheduleFlush(); }
function buttonDown(b) { heldButtons.add(b); sendInput({ t: 'md', b }); }
function buttonUp(b) { heldButtons.delete(b); sendInput({ t: 'mu', b }); }

function releaseAll() {
  heldButtons.clear(); heldKeys.clear();
  pendingMove = null; wheelAcc.dx = 0; wheelAcc.dy = 0;
}
export function releaseHeld() {
  for (const b of Array.from(heldButtons)) { heldButtons.delete(b); sender({ t: 'mu', b }); }
  for (const k of Array.from(heldKeys)) { heldKeys.delete(k); sender({ t: 'ku', k }); }
}
window.addEventListener('blur', releaseHeld);

// sticky modifiers
const MOD_ORDER = ['Control', 'Alt', 'Shift', 'Meta'];
const mods = new Set();
const modButtons = {};
const activeMods = () => MOD_ORDER.filter((m) => mods.has(m));
function clearMods() {
  mods.clear();
  for (const k of Object.keys(modButtons)) modButtons[k].classList.remove('on');
}
function pressKey(k) {
  if (isViewOnly()) return;
  if (mods.size) { sendInput({ t: 'combo', k: activeMods().concat([k]) }); clearMods(); }
  else sendInput({ t: 'key', k });
}
function typeText(s) {
  if (!s || isViewOnly()) return;
  if (mods.size && s.length === 1) {
    sendInput({ t: 'combo', k: activeMods().concat([/[A-Za-z]/.test(s) ? s.toLowerCase() : s]) });
    clearMods();
  } else sendInput({ t: 'text', s });
}
function withMods(fn) {
  if (!mods.size) { fn(); return; }
  const list = activeMods();
  for (const m of list) sendInput({ t: 'kd', k: m });
  fn();
  for (const m of list.slice().reverse()) sendInput({ t: 'ku', k: m });
  clearMods();
}
function clickAt(b, x, y) {
  cursor.x = x; cursor.y = y; pendingMove = null;
  withMods(() => sendInput({ t: 'click', b, x, y, n: 1 }));
}
function buzz(ms) { try { if (navigator.vibrate) navigator.vibrate(ms); } catch { /* ignore */ } }

// ---------------------------------------------------------------- touch gestures
const SLOP = 10;
const HOLD_MS = 250, LONG_MS = 500, TAP_MAX_MS = 500, DBL_MS = 320;
let g = null;
let lastTap = { t: 0, x: 0, y: 0 };
let lastTouchAt = 0;

function clearGestureTimers() { if (g) { clearTimeout(g.hold); clearTimeout(g.lp); } }
function endDrag() { if (g && g.dragging) { g.dragging = false; flush(); buttonUp(0); } }

function startOne(t) {
  const tm = now();
  if (drawing) {
    g = { kind: 'one', id: t.identifier, stroke: true, hold: 0, lp: 0 };
    startStroke(toNorm(t.clientX, t.clientY));
    return;
  }
  g = {
    kind: 'one', id: t.identifier, sx: t.clientX, sy: t.clientY, lx: t.clientX, ly: t.clientY,
    lt: tm, t0: tm, moved: false, holdReady: false, dragging: false, pan: false, fired: false,
    second: tm - lastTap.t < DBL_MS && Math.hypot(t.clientX - lastTap.x, t.clientY - lastTap.y) < 40,
    hold: 0, lp: 0,
  };
  if (inputMode === 'touch') {
    g.hold = setTimeout(() => { if (g && g.kind === 'one' && !g.moved) g.holdReady = true; }, HOLD_MS);
    g.lp = setTimeout(() => {
      if (g && g.kind === 'one' && !g.moved && !g.dragging) {
        g.fired = true;
        const p = toNorm(g.sx, g.sy);
        clickAt(2, p.x, p.y);
        buzz(15);
      }
    }, LONG_MS);
  }
}
function startTwo(a, b) {
  const mx = (a.clientX + b.clientX) / 2, my = (a.clientY + b.clientY) / 2;
  const d = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY);
  g = { kind: 'two', ids: [a.identifier, b.identifier], t0: now(), d0: d, ld: d, mx0: mx, my0: my, lmx: mx, lmy: my, moved: false, mode: null };
}
function findTouch(list, id) {
  for (let i = 0; i < list.length; i++) if (list[i].identifier === id) return list[i];
  return null;
}

stage.addEventListener('touchstart', (e) => {
  e.preventDefault();
  lastTouchAt = now();
  const n = e.touches.length;
  if (n === 1) {
    if (g) { clearGestureTimers(); endDrag(); }
    startOne(e.touches[0]);
  } else if (n === 2) {
    if (g && g.kind === 'one') { clearGestureTimers(); endDrag(); if (g.stroke) endStroke(); startTwo(e.touches[0], e.touches[1]); }
    else if (g && g.kind === 'two') g = { kind: 'ignore' };
    else if (!g) startTwo(e.touches[0], e.touches[1]);
  } else {
    if (g) { clearGestureTimers(); endDrag(); if (g.stroke) endStroke(); }
    g = n === 3 && !drawing ? { kind: 'three', t0: now(), at: spot(e.touches), moved: false } : { kind: 'ignore' };
  }
}, { passive: false });
const spot = (l) => ({ x: (l[0].clientX + l[1].clientX + l[2].clientX) / 3, y: (l[0].clientY + l[1].clientY + l[2].clientY) / 3 });

stage.addEventListener('touchmove', (e) => {
  e.preventDefault();
  lastTouchAt = now();
  if (!g) return;
  if (g.kind === 'one') moveOne(e);
  else if (g.kind === 'two') moveTwo(e);
  else if (g.kind === 'three' && e.touches.length === 3) {
    const p = spot(e.touches);
    if (Math.hypot(p.x - g.at.x, p.y - g.at.y) > SLOP * 2) g.moved = true;
  }
}, { passive: false });

function moveOne(e) {
  const t = findTouch(e.touches, g.id);
  if (!t) return;
  if (g.stroke) { addPoint(toNorm(t.clientX, t.clientY)); return; }
  const tm = now();
  const dx = t.clientX - g.lx, dy = t.clientY - g.ly;
  const dt = Math.max(1, tm - g.lt);
  g.lx = t.clientX; g.ly = t.clientY; g.lt = tm;

  if (!g.moved && Math.hypot(t.clientX - g.sx, t.clientY - g.sy) > SLOP) {
    g.moved = true;
    clearTimeout(g.lp);
    clearTimeout(g.hold);
    if (inputMode === 'touch') {
      if (g.holdReady) {
        const p = toNorm(g.sx, g.sy);
        moveNow(p.x, p.y);
        buttonDown(0);
        g.dragging = true;
        buzz(10);
      } else if (view.z > 1.02) g.pan = true;
    } else if (g.second) {
      buttonDown(0);
      g.dragging = true;
    }
  }
  if (!g.moved) return;

  if (inputMode === 'touch') {
    if (g.dragging) { const p = toNorm(t.clientX, t.clientY); moveTo(p.x, p.y); }
    else if (g.pan) panBy(dx, dy);
  } else {
    const r = canvas.getBoundingClientRect();
    if (!r.width || !r.height) return;
    const speed = Math.hypot(dx, dy) / dt;
    const gain = 1.5 + Math.min(speed * 1.2, 3);
    moveTo(clamp01(cursor.x + (dx / r.width) * gain), clamp01(cursor.y + (dy / r.height) * gain));
    if (view.z > 1.02) { Object.assign(view, follow(view, base, cursor)); clampView(); applyView(); }
  }
}

function moveTwo(e) {
  const a = findTouch(e.touches, g.ids[0]), b = findTouch(e.touches, g.ids[1]);
  if (!a || !b) return;
  const mx = (a.clientX + b.clientX) / 2, my = (a.clientY + b.clientY) / 2;
  const d = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY);
  if (!g.mode) {
    const tm = Math.hypot(mx - g.mx0, my - g.my0), dd = Math.abs(d - g.d0);
    if (tm > SLOP || dd > SLOP) {
      g.moved = true;
      g.mode = dd >= tm ? 'pinch' : 'scroll';
      if (g.mode === 'scroll' && view.z <= 1.02 && inputMode === 'touch') {
        const p = toNorm(mx, my); moveNow(p.x, p.y);
      }
    }
    g.lmx = mx; g.lmy = my; g.ld = d;
    return;
  }
  const dmx = mx - g.lmx, dmy = my - g.lmy;
  if (g.mode === 'pinch') {
    view.ox += dmx; view.oy += dmy;
    if (g.ld > 0 && d > 0) zoomAt(mx, my, d / g.ld); else { clampView(); applyView(); }
  } else if (view.z > 1.02 && inputMode === 'touch') panBy(dmx, dmy);
  else wheel(-dmx * 2, -dmy * 2);
  g.lmx = mx; g.lmy = my; g.ld = d;
}

function onTouchEnd(e) {
  e.preventDefault();
  lastTouchAt = now();
  if (!g) return;
  const remaining = e.touches.length;
  if (g.kind === 'one') {
    clearGestureTimers();
    const cur = g;
    if (cur.stroke) endStroke();
    else if (cur.dragging) endDrag();
    else if (e.type === 'touchend' && !cur.moved && !cur.fired && now() - cur.t0 < TAP_MAX_MS) {
      const p = inputMode === 'touch' ? toNorm(cur.sx, cur.sy) : { x: cursor.x, y: cursor.y };
      clickAt(rightNext ? 2 : 0, p.x, p.y);
      if (rightNext) setRightNext(false);
      lastTap = cur.second ? { t: 0, x: 0, y: 0 } : { t: now(), x: cur.sx, y: cur.sy };
    }
    g = remaining ? { kind: 'ignore' } : null;
  } else if (g.kind === 'two') {
    if (e.type === 'touchend' && !g.moved && now() - g.t0 < 300) {
      const p = inputMode === 'trackpad' ? { x: cursor.x, y: cursor.y } : toNorm(g.lmx, g.lmy);
      clickAt(2, p.x, p.y);
    }
    g = remaining ? { kind: 'ignore' } : null;
  } else if (g.kind === 'three') {
    if (!remaining) {
      if (e.type === 'touchend' && !g.moved && now() - g.t0 < TAP_MAX_MS && !isViewOnly()) toggleKeyboard();
      g = null;
    }
  } else if (!remaining) g = null;
}
stage.addEventListener('touchend', onTouchEnd, { passive: false });
stage.addEventListener('touchcancel', onTouchEnd, { passive: false });

// ---------------------------------------------------------------- mouse + keyboard (desktop)
// ---------------------------------------------------------------- drawing on the remote screen (B4a "pointer")
export const DRAW_COLORS = ['Red', 'Yellow', 'Green', 'Blue'];
const DRAW_BATCH_MS = 40;
let drawing = false, drawColor = 0, stroke = null, strokeTimer = 0;
export const isDrawing = () => drawing;
export const getDrawColor = () => drawColor;
export function setDrawColor(c) { drawColor = c; }
export function setDrawing(on) {
  if (stroke) endStroke();
  drawing = !!on;
  stage.classList.toggle('drawing', drawing);
}
export function clearDrawing() { sendInput({ t: 'draw', clear: true }); }
function sendStroke() {
  strokeTimer = 0;
  if (!stroke || !stroke.pts.length) return;
  const m = { t: 'draw', c: drawColor, p: stroke.pts.splice(0, 64) };
  if (stroke.fresh) { m.new = true; stroke.fresh = false; }
  sendInput(m);
  if (stroke.pts.length) sendStroke();
}
const round4 = (v) => Math.round(v * 1e4) / 1e4;
function startStroke(p) { stroke = { pts: [[round4(p.x), round4(p.y)]], fresh: true }; sendStroke(); }
function addPoint(p) {
  if (!stroke) return;
  stroke.pts.push([round4(p.x), round4(p.y)]);
  if (!strokeTimer) strokeTimer = setTimeout(sendStroke, DRAW_BATCH_MS);
}
function endStroke() { clearTimeout(strokeTimer); sendStroke(); stroke = null; }

// The next tap is a right click (toolbar button, for people who don't know the gestures).
let rightNext = false;
export const isRightNext = () => rightNext;
export function setRightNext(on) { rightNext = !!on; hooks.renderTools(); }

const recentTouch = () => now() - lastTouchAt < 800;
const inCanvas = (e) => {
  const r = canvas.getBoundingClientRect();
  return e.clientX >= r.left && e.clientX <= r.right && e.clientY >= r.top && e.clientY <= r.bottom;
};

stage.addEventListener('mousemove', (e) => {
  if (recentTouch() || !inCanvas(e)) return;
  const p = toNorm(e.clientX, e.clientY);
  if (drawing) { if (stroke) addPoint(p); return; }
  moveTo(p.x, p.y);
});
stage.addEventListener('mousedown', (e) => {
  if (recentTouch()) return;
  stage.focus({ preventScroll: true });
  if (!inCanvas(e)) return;
  e.preventDefault();
  const p = toNorm(e.clientX, e.clientY);
  if (drawing) { if (e.button === 0) startStroke(p); return; }
  moveNow(p.x, p.y);
  buttonDown(e.button === 1 ? 1 : e.button === 2 ? 2 : 0);
});
window.addEventListener('mouseup', (e) => {
  if (recentTouch()) return;
  if (stroke) endStroke();
  const b = e.button === 1 ? 1 : e.button === 2 ? 2 : 0;
  if (heldButtons.has(b)) { flush(); buttonUp(b); }
});
stage.addEventListener('contextmenu', (e) => e.preventDefault());
stage.addEventListener('wheel', (e) => {
  e.preventDefault();
  if (e.ctrlKey) { zoomAt(e.clientX, e.clientY, Math.exp(-e.deltaY * 0.01)); return; }
  if (!inCanvas(e)) return;
  const unit = e.deltaMode === 1 ? 40 : e.deltaMode === 2 ? 800 : 1;
  const p = toNorm(e.clientX, e.clientY);
  if (Math.abs(p.x - cursor.x) > 1e-4 || Math.abs(p.y - cursor.y) > 1e-4) moveNow(p.x, p.y);
  wheel(e.deltaX * unit * 1.2, e.deltaY * unit * 1.2);
}, { passive: false });

// The Windows app re-sends Win, Alt+Tab's Tab, Ctrl/Alt+Esc's Esc and Alt+F4's F4 as F24/F23/F22/F21,
// keys Windows ignores, so they reach the remote PC (host/keyhook_windows.go).
const STAND_IN = { F21: 'F4', F22: 'Escape', F23: 'Tab', F24: 'Meta' };
const norm = (k) => STAND_IN[k] || (k.length === 1 && /[A-Z]/.test(k) ? k.toLowerCase() : k);
let keyCaptured = false;
function syncKeyCapture() {
  const on = document.activeElement === stage && !isViewOnly();
  if (on !== keyCaptured) { keyCaptured = on; hooks.keyCapture(on); }
}
stage.addEventListener('focus', syncKeyCapture);
stage.addEventListener('blur', syncKeyCapture);
stage.addEventListener('keydown', (e) => {
  if (e.key === 'Unidentified' || e.key === 'Dead' || e.key === 'Process') return;
  const k = norm(e.key);
  const chord = (e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey;
  if (chord && k === 'v' && !isViewOnly()) {            // the browser hands out this device's clipboard in "paste"
    if (!e.repeat) { clearTimeout(pasteTimer); pasteTimer = setTimeout(() => paste(null), 120); }
    return;
  }
  e.preventDefault();
  if (isViewOnly()) return;
  if (chord && (k === 'c' || k === 'x') && !e.repeat) hooks.copied();
  heldKeys.add(k);
  // ch: the typed character itself (keeps Caps Lock case for hosts that type text, e.g. Android)
  sendInput([...e.key].length === 1 && e.key !== k ? { t: 'kd', k, ch: e.key } : { t: 'kd', k });
});
// Ctrl+V: first bring the remote clipboard up to date, then paste there. Sent as one combination,
// because Ctrl may be up again by the time a file has arrived.
let pasteTimer = 0;
async function paste(data) {
  clearTimeout(pasteTimer);
  pasteTimer = 0;
  const my = gen;
  await hooks.beforePaste(data);
  if (my !== gen) return;
  sendInput({ t: 'combo', k: ['Control', 'v'] });
  for (const m of ['Control', 'Meta']) if (heldKeys.has(m)) sendInput({ t: 'kd', k: m });   // still held here
}
document.addEventListener('paste', (e) => {
  if (!pasteTimer || document.activeElement !== stage) return;
  e.preventDefault();
  paste(e.clipboardData);
});
stage.addEventListener('keyup', (e) => {
  if (e.key === 'Unidentified' || e.key === 'Dead' || e.key === 'Process') return;
  e.preventDefault();
  const k = norm(e.key);
  if (isViewOnly() && !heldKeys.has(k)) return;
  heldKeys.delete(k);
  sender({ t: 'ku', k });
});

// ---------------------------------------------------------------- soft keyboard
let composing = false;
export function toggleKeyboard() {
  if (document.activeElement === kbd) { kbd.blur(); return false; }
  kbd.value = '';
  kbd.focus({ preventScroll: true });
  return true;
}
kbd.addEventListener('compositionstart', () => { composing = true; });
kbd.addEventListener('compositionend', (e) => {
  composing = false;
  const s = e.data || kbd.value;
  kbd.value = '';
  if (s) typeText(s);
});
kbd.addEventListener('beforeinput', (e) => {
  if (composing || e.isComposing) return;
  switch (e.inputType) {
    case 'insertText': case 'insertReplacementText': if (e.data) { e.preventDefault(); typeText(e.data); } break;
    case 'insertLineBreak': case 'insertParagraph': e.preventDefault(); pressKey('Enter'); break;
    case 'deleteContentBackward': e.preventDefault(); pressKey('Backspace'); break;
    case 'deleteContentForward': e.preventDefault(); pressKey('Delete'); break;
    case 'insertFromPaste': case 'insertFromDrop': {
      e.preventDefault();
      const s = e.data || (e.dataTransfer && e.dataTransfer.getData('text/plain')) || '';
      if (s) typeText(s);
      break;
    }
    default: break;
  }
});
kbd.addEventListener('input', (e) => {
  if (composing || e.isComposing) return;
  const s = kbd.value;
  if (s) { kbd.value = ''; typeText(s); }
});
const KBD_KEYS = {
  Enter: 'Enter', Backspace: 'Backspace', Tab: 'Tab', Delete: 'Delete', Escape: 'Escape',
  ArrowUp: 'ArrowUp', ArrowDown: 'ArrowDown', ArrowLeft: 'ArrowLeft', ArrowRight: 'ArrowRight',
  Home: 'Home', End: 'End', PageUp: 'PageUp', PageDown: 'PageDown',
};
kbd.addEventListener('keydown', (e) => {
  if (composing || e.isComposing || e.keyCode === 229) return;
  const k = KBD_KEYS[e.key];
  if (k) { e.preventDefault(); pressKey(k); return; }
  if ((e.ctrlKey || e.altKey || e.metaKey) && e.key.length === 1) {
    e.preventDefault();
    const list = [];
    if (e.ctrlKey) list.push('Control');
    if (e.altKey) list.push('Alt');
    if (e.metaKey) list.push('Meta');
    sendInput({ t: 'combo', k: list.concat([norm(e.key)]) });
  }
});
kbd.addEventListener('blur', () => { composing = false; hooks.renderTools(); });
kbd.addEventListener('focus', () => hooks.renderTools());

// ---------------------------------------------------------------- quality / monitors
export function renderQuality() {
  const row = $('qualityRow');
  row.textContent = '';
  let active = qualityName;
  if (!active) {
    for (const k of Object.keys(QUALITY)) {
      const p = QUALITY[k];
      if (p.quality === cfgState.quality && fpsFor(p) === cfgState.fps && p.scale === cfgState.scale) active = k;
    }
  }
  for (const k of Object.keys(QUALITY)) {
    const p = QUALITY[k];
    const b = el('button', { type: 'button', class: 'btn' + (active === k ? ' on' : ''), text: p.label });
    b.addEventListener('click', () => {
      qualityName = k;
      LS.set('quality', k);
      send({ t: 'cfg', quality: p.quality, fps: fpsFor(p), scale: p.scale });
      renderQuality();
    });
    row.appendChild(b);
  }
}
export function renderMonitors() {
  const row = $('monitorRow');
  row.textContent = '';
  for (const m of monitors) {
    const label = 'Monitor ' + (m.i + 1) + (m.primary ? ' (primary)' : '') + ' ' + m.w + '×' + m.h;
    const b = el('button', { type: 'button', class: 'btn' + (m.i === curMonitor ? ' on' : ''), text: label });
    b.addEventListener('click', () => { send({ t: 'mon', i: m.i }); resetView(); });
    row.appendChild(b);
  }
}
export function requestRefresh() { send({ t: 'refresh' }); }

setInterval(async () => {
  stats.fps = stats.frames;
  const vb = videoOn ? await videoKbs() : 0;
  stats.kbs = Math.round((stats.bytes + vb) / 1024);
  stats.frames = 0; stats.bytes = 0;
  hooks.onStatus();
}, 1000);

// ---------------------------------------------------------------- keys panel
function repeatBtn(label, key) {
  const b = el('button', { type: 'button', class: 'btn small', text: label });
  let delay = 0, iv = 0;
  const stop = () => { clearTimeout(delay); clearInterval(iv); delay = 0; iv = 0; };
  b.addEventListener('pointerdown', (e) => {
    e.preventDefault();
    stop();
    pressKey(key);
    delay = setTimeout(() => { iv = setInterval(() => pressKey(key), 70); }, 400);
  });
  for (const ev of ['pointerup', 'pointercancel', 'pointerleave']) b.addEventListener(ev, stop);
  b.addEventListener('contextmenu', (e) => e.preventDefault());
  return b;
}
function keyBtn(label, key) {
  const b = el('button', { type: 'button', class: 'btn small', text: label });
  b.addEventListener('click', () => pressKey(key));
  return b;
}
function comboBtn(label, keys) {
  const b = el('button', { type: 'button', class: 'btn small', text: label });
  b.addEventListener('click', () => {
    clearMods();
    sendInput({ t: 'combo', k: keys });
    if (keys[0] === 'Control' && (keys[1] === 'c' || keys[1] === 'x')) hooks.copied();
  });
  return b;
}
function actionBtn(label, a) {
  const b = el('button', { type: 'button', class: 'btn small', text: label });
  b.addEventListener('click', () => sendInput({ t: 'action', a }));
  return b;
}

export function buildKeys() {
  const modRow = $('modRow');
  for (const [label, key] of [['Ctrl', 'Control'], ['Alt', 'Alt'], ['Shift', 'Shift'], ['Win', 'Meta']]) {
    const b = el('button', { type: 'button', class: 'btn small', text: label });
    b.addEventListener('click', () => {
      if (mods.has(key)) { mods.delete(key); b.classList.remove('on'); } else { mods.add(key); b.classList.add('on'); }
    });
    modButtons[key] = b;
    modRow.appendChild(b);
  }
  const r1 = $('keyRow1');
  r1.appendChild(keyBtn('Esc', 'Escape'));
  r1.appendChild(keyBtn('Tab', 'Tab'));
  r1.appendChild(keyBtn('Win', 'Meta'));
  r1.appendChild(keyBtn('Enter', 'Enter'));
  r1.appendChild(repeatBtn('Bksp', 'Backspace'));
  r1.appendChild(repeatBtn('Del', 'Delete'));
  const r2 = $('keyRow2');
  for (const [l, k] of [['←', 'ArrowLeft'], ['↑', 'ArrowUp'], ['↓', 'ArrowDown'], ['→', 'ArrowRight']]) r2.appendChild(repeatBtn(l, k));
  for (const [l, k] of [['Home', 'Home'], ['End', 'End'], ['PgUp', 'PageUp'], ['PgDn', 'PageDown']]) r2.appendChild(keyBtn(l, k));
  const fn = $('fnRow');
  for (let i = 1; i <= 12; i++) fn.appendChild(keyBtn('F' + i, 'F' + i));
  $('fnToggle').addEventListener('click', () => { fn.hidden = !fn.hidden; });
  const sr = $('shortRow');
  sr.appendChild(comboBtn('Ctrl+C', ['Control', 'c']));
  sr.appendChild(comboBtn('Ctrl+V', ['Control', 'v']));
  sr.appendChild(comboBtn('Ctrl+X', ['Control', 'x']));
  sr.appendChild(comboBtn('Ctrl+Z', ['Control', 'z']));
  sr.appendChild(comboBtn('Ctrl+A', ['Control', 'a']));
  sr.appendChild(comboBtn('Ctrl+S', ['Control', 's']));
  sr.appendChild(comboBtn('Alt+Tab', ['Alt', 'Tab']));
  sr.appendChild(comboBtn('Alt+F4', ['Alt', 'F4']));
  sr.appendChild(actionBtn('Win+D', 'desktop'));
  sr.appendChild(actionBtn('Task Mgr', 'taskmgr'));
  sr.appendChild(actionBtn('Ctrl+Alt+Del', 'cad'));
}

export function focusStage() { try { stage.focus({ preventScroll: true }); } catch { /* ignore */ } }
