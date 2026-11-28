/* MyDesk web client. Vanilla ES2020, no dependencies. See docs/PROTOCOL.md. */
(() => {
'use strict';

const $ = (id) => document.getElementById(id);
const clamp = (v, lo, hi) => Math.min(hi, Math.max(lo, v));
const clamp01 = (v) => clamp(v, 0, 1);
const now = () => performance.now();

const LS = {
  get(k, d) { try { const v = localStorage.getItem('mydesk.' + k); return v === null ? d : v; } catch { return d; } },
  set(k, v) { try { localStorage.setItem('mydesk.' + k, String(v)); } catch { /* ignore */ } },
};

function el(tag, props, children) {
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

// ---------------------------------------------------------------- DOM refs
const loginEl = $('login'), appEl = $('app'), stage = $('stage'), wrap = $('wrap'), canvas = $('screen');
const ctx = canvas.getContext('2d', { alpha: false });
const bannerEl = $('banner'), reconnectEl = $('reconnect'), toastsEl = $('toasts');
const fab = $('fab'), sheet = $('sheet'), statusEl = $('status'), toolsEl = $('tools'), kbd = $('kbd');

// ---------------------------------------------------------------- state
let me = null;                 // /api/me payload
let wantWs = false;            // session active (should be connected)
let ws = null, wsGen = 0, wsTimer = 0, retryMs = 1000;
let frameQ = [], pumping = false;
let streamW = 16, streamH = 9;
let monitors = [], curMonitor = 0;
let cfgState = { quality: 0, fps: 0, scale: 0 };
let appliedPresetThisConn = false;
let viewOnly = false;
let inputMode = LS.get('mode', 'touch') === 'trackpad' ? 'trackpad' : 'touch';
let qualityName = LS.get('quality', '');
const cursor = { x: 0.5, y: 0.5 };   // trackpad-tracked cursor (normalized)
const view = { z: 1, ox: 0, oy: 0 }; // zoom (>=1) and top-left offset of the scaled canvas in stage coords
let base = { w: 0, h: 0, sw: 0, sh: 0 };
const stats = { frames: 0, bytes: 0, fps: 0, kbs: 0 };
let connState = 'Connecting…', connOk = false;

const QUALITY = {
  saver: { label: 'Data saver', quality: 35, fps: 8, scale: 0.5 },
  balanced: { label: 'Balanced', quality: 55, fps: 15, scale: 0.75 },
  high: { label: 'High', quality: 80, fps: 24, scale: 1.0 },
};

// ---------------------------------------------------------------- http helpers
async function api(path, opts) {
  const o = opts || {};
  const method = o.method || 'GET';
  const init = { method, credentials: 'same-origin', headers: {} };
  if (method === 'POST') {
    init.headers['X-MyDesk'] = '1';
    if (o.json !== undefined) {
      init.headers['Content-Type'] = 'application/json';
      init.body = JSON.stringify(o.json);
    }
  }
  const r = await fetch(path, init);
  let data = null;
  try { data = await r.json(); } catch { /* not json */ }
  return { ok: r.ok, status: r.status, data };
}

// ---------------------------------------------------------------- toasts / banner
function toast(msg, info) {
  const t = el('div', { class: 'toast' + (info ? ' info' : ''), text: String(msg) });
  toastsEl.appendChild(t);
  setTimeout(() => t.remove(), 3500);
  while (toastsEl.children.length > 3) toastsEl.firstChild.remove();
}
function setBanner(msg) {
  if (msg) { bannerEl.textContent = msg; bannerEl.hidden = false; } else { bannerEl.hidden = true; bannerEl.textContent = ''; }
}

// ---------------------------------------------------------------- login
const loginForm = $('loginForm'), pwEl = $('pw'), loginBtn = $('loginBtn'), loginErr = $('loginErr');
let lockTimer = 0, lockActive = false;

function showLogin(msg) {
  wantWs = false;
  teardownWs();
  releaseAll();
  closeSheet();
  appEl.hidden = true;
  loginEl.hidden = false;
  loginErr.textContent = msg || '';
  pwEl.value = '';
  if (!lockActive) loginBtn.disabled = false;
  setBanner('');
  reconnectEl.hidden = true;
}

function showApp() {
  loginEl.hidden = true;
  appEl.hidden = false;
  layout();
}

function startLockCountdown(sec) {
  clearInterval(lockTimer);
  let left = Math.max(1, Math.ceil(sec));
  loginBtn.disabled = true;
  lockActive = true;
  const tick = () => {
    if (left <= 0) { clearInterval(lockTimer); lockActive = false; loginBtn.disabled = false; loginErr.textContent = ''; return; }
    loginErr.textContent = 'Too many attempts. Try again in ' + left + 's.';
    left--;
  };
  tick();
  lockTimer = setInterval(tick, 1000);
}

loginForm.addEventListener('submit', async (e) => {
  e.preventDefault();
  if (loginBtn.disabled) return;
  loginErr.textContent = '';
  loginBtn.disabled = true;
  try {
    const r = await api('/api/login', { method: 'POST', json: { password: pwEl.value } });
    if (r.ok) {
      pwEl.value = '';
      await boot();
      return;
    }
    if (r.status === 429) {
      const ra = r.data && Number(r.data.retry_after);
      startLockCountdown(ra > 0 ? ra : 30);
      return;
    }
    loginErr.textContent = r.status === 401 ? 'Wrong password.' : ((r.data && r.data.error) || 'Login failed (' + r.status + ').');
  } catch {
    loginErr.textContent = 'Cannot reach the PC.';
  }
  if (!lockActive) loginBtn.disabled = false;
});

async function boot() {
  let r = null;
  try { r = await api('/api/me'); } catch { /* offline */ }
  if (r && r.ok) {
    me = r.data || {};
    loginBtn.disabled = false;
    startSession();
  } else {
    showLogin(r ? '' : 'Cannot reach the PC.');
  }
}

async function logout() {
  try { await api('/api/logout', { method: 'POST' }); } catch { /* ignore */ }
  showLogin('');
}

// ---------------------------------------------------------------- websocket
function wsUrl() { return (location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/ws'; }

function setState(text, ok) {
  connState = text; connOk = !!ok;
  renderStatus();
}

function startSession() {
  showApp();
  wantWs = true;
  retryMs = 1000;
  connect();
}

function teardownWs() {
  clearTimeout(wsTimer);
  wsGen++;
  const s = ws;
  ws = null;
  frameQ.length = 0;
  if (s) { try { s.onclose = null; s.close(); } catch { /* ignore */ } }
}

function connect() {
  if (!wantWs) return;
  clearTimeout(wsTimer);
  teardownWs();
  const my = wsGen;
  setState('Connecting…', false);
  let s;
  try { s = new WebSocket(wsUrl()); } catch { scheduleReconnect(); return; }
  s.binaryType = 'arraybuffer';
  ws = s;
  appliedPresetThisConn = false;
  s.onopen = () => {
    if (my !== wsGen) return;
    retryMs = 1000;
    reconnectEl.hidden = true;
    setState('Connected', true);
  };
  s.onmessage = (ev) => {
    if (my !== wsGen) return;
    if (typeof ev.data === 'string') onText(ev.data);
    else { stats.bytes += ev.data.byteLength; frameQ.push({ buf: ev.data, gen: my }); pump(); }
  };
  s.onerror = () => { /* onclose follows */ };
  s.onclose = () => {
    if (my !== wsGen) return;
    ws = null;
    frameQ.length = 0;
    onDisconnected();
  };
}

async function onDisconnected() {
  if (!wantWs) return;
  releaseAll();
  setState('Disconnected', false);
  reconnectEl.hidden = false;
  let r = null;
  try { r = await api('/api/me'); } catch { /* host unreachable */ }
  if (!wantWs) return;
  if (r && r.status === 401) { showLogin('Session expired. Please sign in again.'); return; }
  scheduleReconnect();
}

function scheduleReconnect() {
  if (!wantWs) return;
  clearTimeout(wsTimer);
  wsTimer = setTimeout(connect, retryMs);
  retryMs = Math.min(10000, Math.round(retryMs * 1.6));
}

function send(o) {
  if (ws && ws.readyState === 1) { ws.send(JSON.stringify(o)); return true; }
  return false;
}
// anything that acts on the PC (blocked in view-only mode)
function sendInput(o) { return viewOnly ? false : send(o); }

function onText(str) {
  let m;
  try { m = JSON.parse(str); } catch { return; }
  if (!m || typeof m !== 'object') return;
  switch (m.t) {
    case 'hello': onHello(m); break;
    case 'clip': $('clipOut').value = typeof m.text === 'string' ? m.text : ''; toast('PC clipboard received', true); break;
    case 'status': setBanner(typeof m.msg === 'string' ? m.msg : ''); break;
    case 'error': toast(typeof m.msg === 'string' ? m.msg : 'Error'); break;
    default: break;
  }
}

function onHello(m) {
  if (typeof m.host === 'string' && me) me.host = m.host;
  monitors = Array.isArray(m.monitors) ? m.monitors : [];
  curMonitor = Number.isFinite(m.monitor) ? m.monitor : 0;
  cfgState = { quality: m.quality, fps: m.fps, scale: m.scale };
  if (m.w > 0 && m.h > 0) resizeCanvas(m.w, m.h);
  renderMonitors();
  renderQuality();
  renderTools();
  if (!appliedPresetThisConn) {
    appliedPresetThisConn = true;
    const p = QUALITY[qualityName];
    if (p && (p.quality !== m.quality || p.fps !== m.fps || p.scale !== m.scale)) {
      send({ t: 'cfg', quality: p.quality, fps: p.fps, scale: p.scale });
    }
  }
}

// ---------------------------------------------------------------- frames
function onFrameParseError() { /* malformed frame: ignored, next keyframe recovers */ }

function parseFrame(buf) {
  if (buf.byteLength < 12) return null;
  const dv = new DataView(buf);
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
    if (off + 12 > buf.byteLength) break;
    const x = dv.getUint16(off, true), y = dv.getUint16(off + 2, true);
    const w = dv.getUint16(off + 4, true), h = dv.getUint16(off + 6, true);
    const len = dv.getUint32(off + 8, true);
    off += 12;
    if (off + len > buf.byteLength) break;
    f.rects.push({ x, y, w, h, bytes: new Uint8Array(buf, off, len) });
    off += len;
  }
  return f;
}

async function drawFrame(buf, gen) {
  const f = parseFrame(buf);
  if (!f) { onFrameParseError(); return; }
  if (f.w > 0 && f.h > 0 && (f.w !== canvas.width || f.h !== canvas.height)) resizeCanvas(f.w, f.h);
  const decoded = await Promise.all(f.rects.map((r) =>
    createImageBitmap(new Blob([r.bytes], { type: 'image/jpeg' })).catch(() => null)));
  if (gen !== wsGen) { for (const b of decoded) if (b) b.close(); return; }
  for (let i = 0; i < decoded.length; i++) {
    const bmp = decoded[i];
    if (!bmp) continue;
    ctx.drawImage(bmp, f.rects[i].x, f.rects[i].y);
    bmp.close();
  }
  stats.frames++;
  send({ t: 'ack', seq: f.seq });
}

async function pump() {
  if (pumping) return;
  pumping = true;
  try {
    while (frameQ.length) {
      const item = frameQ.shift();
      if (item.gen !== wsGen) continue;
      try { await drawFrame(item.buf, item.gen); } catch { /* keep going */ }
    }
  } finally { pumping = false; }
}

function resizeCanvas(w, h) {
  streamW = w; streamH = h;
  if (canvas.width !== w || canvas.height !== h) { canvas.width = w; canvas.height = h; }
  layout();
  renderStatus();
}

// ---------------------------------------------------------------- view (zoom / pan)
function layout() {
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

function applyView() {
  wrap.style.transform = 'translate(' + view.ox + 'px,' + view.oy + 'px) scale(' + view.z + ')';
}

function zoomAt(cx, cy, factor) {
  const r = stage.getBoundingClientRect();
  const fx = cx - r.left, fy = cy - r.top;
  const nz = clamp(view.z * factor, 1, 8);
  const k = nz / view.z;
  // keep the point under (fx,fy) fixed; when currently centered (z==1) ox is the centered offset, which works too
  view.ox = fx - (fx - view.ox) * k;
  view.oy = fy - (fy - view.oy) * k;
  view.z = nz;
  clampView();
  applyView();
}

function panBy(dx, dy) { view.ox += dx; view.oy += dy; clampView(); applyView(); }
function resetView() { view.z = 1; clampView(); applyView(); }

function toNorm(cx, cy) {
  const r = canvas.getBoundingClientRect();
  if (!r.width || !r.height) return { x: 0.5, y: 0.5 };
  return { x: clamp01((cx - r.left) / r.width), y: clamp01((cy - r.top) / r.height) };
}

window.addEventListener('resize', () => { layout(); clampFab(); });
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
function moveNow(x, y) { cursor.x = x; cursor.y = y; pendingMove = null; sendInput({ t: 'mm', x, y }); }
function wheel(dx, dy) { wheelAcc.dx += dx; wheelAcc.dy += dy; scheduleFlush(); }

function buttonDown(b) { heldButtons.add(b); sendInput({ t: 'md', b }); }
function buttonUp(b) { heldButtons.delete(b); sendInput({ t: 'mu', b }); }

function releaseAll() {
  heldButtons.clear();
  heldKeys.clear();
  pendingMove = null;
  wheelAcc.dx = 0; wheelAcc.dy = 0;
}
function releaseHeld() {
  for (const b of Array.from(heldButtons)) buttonUp(b);
  for (const k of Array.from(heldKeys)) { heldKeys.delete(k); sendInput({ t: 'ku', k }); }
}
window.addEventListener('blur', releaseHeld);

// sticky modifiers
const MOD_ORDER = ['Control', 'Alt', 'Shift', 'Meta'];
const mods = new Set();
const modButtons = {};
function activeMods() { return MOD_ORDER.filter((m) => mods.has(m)); }
function clearMods() {
  mods.clear();
  for (const k of Object.keys(modButtons)) modButtons[k].classList.remove('on');
}

function pressKey(k) {
  if (viewOnly) return;
  if (mods.size) { sendInput({ t: 'combo', k: activeMods().concat([k]) }); clearMods(); }
  else sendInput({ t: 'key', k });
}
function typeText(s) {
  if (!s || viewOnly) return;
  if (mods.size && s.length === 1) {
    sendInput({ t: 'combo', k: activeMods().concat([/[A-Za-z]/.test(s) ? s.toLowerCase() : s]) });
    clearMods();
  } else sendInput({ t: 'text', s });
}
// run fn with the active sticky modifiers held down (used for modified clicks)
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
let g = null;                  // current gesture
let lastTap = { t: 0, x: 0, y: 0 };
let lastTouchAt = 0;

function clearGestureTimers() { if (g) { clearTimeout(g.hold); clearTimeout(g.lp); } }

function endDrag() {
  if (g && g.dragging) { g.dragging = false; flush(); buttonUp(0); }
}

function startOne(t) {
  const tm = now();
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
    if (g && g.kind === 'one') {
      clearGestureTimers();
      endDrag();
      startTwo(e.touches[0], e.touches[1]);
    } else if (g && g.kind === 'two') {
      g = { kind: 'ignore' };
    } else if (!g) {
      startTwo(e.touches[0], e.touches[1]);
    }
  } else {
    if (g) { clearGestureTimers(); endDrag(); }
    g = { kind: 'ignore' };
  }
}, { passive: false });

stage.addEventListener('touchmove', (e) => {
  e.preventDefault();
  lastTouchAt = now();
  if (!g) return;
  if (g.kind === 'one') moveOne(e);
  else if (g.kind === 'two') moveTwo(e);
}, { passive: false });

function moveOne(e) {
  const t = findTouch(e.touches, g.id);
  if (!t) return;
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
    const speed = Math.hypot(dx, dy) / dt;                 // px per ms
    const gain = 1.5 + Math.min(speed * 1.2, 3);
    moveTo(clamp01(cursor.x + (dx / r.width) * gain), clamp01(cursor.y + (dy / r.height) * gain));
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
      if (g.mode === 'scroll' && view.z <= 1.02) {
        // wheel acts at the mouse position: put it under the fingers first (touch mode)
        if (inputMode === 'touch') { const p = toNorm(mx, my); moveNow(p.x, p.y); }
      }
    }
    g.lmx = mx; g.lmy = my; g.ld = d;
    return;
  }
  const dmx = mx - g.lmx, dmy = my - g.lmy;
  if (g.mode === 'pinch') {
    view.ox += dmx; view.oy += dmy;
    if (g.ld > 0 && d > 0) zoomAt(mx, my, d / g.ld); else { clampView(); applyView(); }
  } else if (view.z > 1.02) {
    panBy(dmx, dmy);
  } else {
    wheel(-dmx * 2, -dmy * 2);     // finger up => content scrolls down => positive dy
  }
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
    if (cur.dragging) endDrag();
    else if (e.type === 'touchend' && !cur.moved && !cur.fired && now() - cur.t0 < TAP_MAX_MS) {
      const p = inputMode === 'touch' ? toNorm(cur.sx, cur.sy) : { x: cursor.x, y: cursor.y };
      clickAt(0, p.x, p.y);
      lastTap = cur.second ? { t: 0, x: 0, y: 0 } : { t: now(), x: cur.sx, y: cur.sy };
    }
    g = remaining ? { kind: 'ignore' } : null;
  } else if (g.kind === 'two') {
    if (e.type === 'touchend' && !g.moved && now() - g.t0 < 300) {
      const p = inputMode === 'trackpad' ? { x: cursor.x, y: cursor.y } : toNorm(g.lmx, g.lmy);
      clickAt(2, p.x, p.y);
    }
    g = remaining ? { kind: 'ignore' } : null;
  } else if (!remaining) g = null;
}
stage.addEventListener('touchend', onTouchEnd, { passive: false });
stage.addEventListener('touchcancel', onTouchEnd, { passive: false });

// ---------------------------------------------------------------- mouse + keyboard (desktop)
const recentTouch = () => now() - lastTouchAt < 800;
const inCanvas = (e) => {
  const r = canvas.getBoundingClientRect();
  return e.clientX >= r.left && e.clientX <= r.right && e.clientY >= r.top && e.clientY <= r.bottom;
};

stage.addEventListener('mousemove', (e) => {
  if (recentTouch() || !inCanvas(e)) return;
  const p = toNorm(e.clientX, e.clientY);
  moveTo(p.x, p.y);
});
stage.addEventListener('mousedown', (e) => {
  if (recentTouch()) return;
  stage.focus({ preventScroll: true });
  if (!inCanvas(e)) return;
  e.preventDefault();
  const p = toNorm(e.clientX, e.clientY);
  moveNow(p.x, p.y);
  buttonDown(e.button === 1 ? 1 : e.button === 2 ? 2 : 0);
});
window.addEventListener('mouseup', (e) => {
  if (recentTouch()) return;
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

const norm = (k) => (k.length === 1 && /[A-Z]/.test(k) ? k.toLowerCase() : k);
stage.addEventListener('keydown', (e) => {
  if (e.key === 'Unidentified' || e.key === 'Dead' || e.key === 'Process') return;
  e.preventDefault();
  if (viewOnly) return;
  const k = norm(e.key);
  heldKeys.add(k);
  sendInput({ t: 'kd', k });
});
stage.addEventListener('keyup', (e) => {
  if (e.key === 'Unidentified' || e.key === 'Dead' || e.key === 'Process') return;
  e.preventDefault();
  const k = norm(e.key);
  if (viewOnly && !heldKeys.has(k)) return;
  heldKeys.delete(k);
  sendInput({ t: 'ku', k });
});

// ---------------------------------------------------------------- soft keyboard
let composing = false;

function toggleKeyboard() {
  if (document.activeElement === kbd) { kbd.blur(); return; }
  kbd.value = '';
  kbd.focus({ preventScroll: true });
  closeSheet();
}
kbd.addEventListener('compositionstart', () => { composing = true; });
kbd.addEventListener('compositionend', (e) => {
  composing = false;
  const s = e.data || kbd.value;
  kbd.value = '';
  if (s) typeText(s);
});
kbd.addEventListener('beforeinput', (e) => {
  if (composing || e.isComposing) return;           // not cancelable during IME composition; compositionend sends it
  switch (e.inputType) {
    case 'insertText': if (e.data) { e.preventDefault(); typeText(e.data); } break;
    case 'insertReplacementText': if (e.data) { e.preventDefault(); typeText(e.data); } break;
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
// safety net: anything that still landed in the textarea gets sent and cleared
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
  if ((e.ctrlKey || e.altKey || e.metaKey) && e.key.length === 1) {   // hardware keyboard shortcuts
    e.preventDefault();
    const list = [];
    if (e.ctrlKey) list.push('Control');
    if (e.altKey) list.push('Alt');
    if (e.metaKey) list.push('Meta');
    sendInput({ t: 'combo', k: list.concat([norm(e.key)]) });
  }
});
kbd.addEventListener('blur', () => { composing = false; renderTools(); });
kbd.addEventListener('focus', () => renderTools());

// ---------------------------------------------------------------- toolbar / sheet
let openPanel = '';
const panelIds = ['quality', 'monitor', 'keys', 'clip', 'files'];

function openSheet() { sheet.hidden = false; fab.hidden = true; }
function closeSheet() { sheet.hidden = true; fab.hidden = false; }
function togglePanel(name) {
  openPanel = openPanel === name ? '' : name;
  for (const p of panelIds) $('p-' + p).hidden = p !== openPanel;
  if (openPanel === 'files' && !fileState.loaded) loadFiles('');
  renderTools();
}

$('sheetClose').addEventListener('click', closeSheet);
sheet.addEventListener('mousedown', (e) => {
  const t = e.target;
  if (t.tagName === 'TEXTAREA' || t.tagName === 'INPUT' || t.tagName === 'SELECT') return;
  e.preventDefault();               // keep focus (and the soft keyboard) where it is
});

function fullscreenSupported() {
  const d = document.documentElement;
  return !!(d.requestFullscreen || d.webkitRequestFullscreen);
}
function toggleFullscreen() {
  const d = document.documentElement;
  const isFs = document.fullscreenElement || document.webkitFullscreenElement;
  try {
    if (isFs) (document.exitFullscreen || document.webkitExitFullscreen).call(document);
    else (d.requestFullscreen || d.webkitRequestFullscreen).call(d);
  } catch { toast('Fullscreen not available'); }
}

function renderTools() {
  toolsEl.textContent = '';
  const add = (label, on, fn, cls, sub) => {
    const b = el('button', { type: 'button', class: 'btn' + (on ? ' on' : '') + (cls ? ' ' + cls : '') });
    b.appendChild(document.createTextNode(label));
    if (sub) { b.appendChild(el('small', { text: sub })); }
    b.addEventListener('click', fn);
    toolsEl.appendChild(b);
  };
  add('Keyboard', document.activeElement === kbd, toggleKeyboard);
  add('Keys', openPanel === 'keys', () => togglePanel('keys'));
  add(inputMode === 'touch' ? 'Touch' : 'Trackpad', false, () => {
    inputMode = inputMode === 'touch' ? 'trackpad' : 'touch';
    LS.set('mode', inputMode);
    toast('Mode: ' + (inputMode === 'touch' ? 'Touch' : 'Trackpad'), true);
    renderTools();
  }, '', 'mode');
  if (monitors.length > 1) add('Monitor', openPanel === 'monitor', () => togglePanel('monitor'), '', String(curMonitor + 1));
  add('Quality', openPanel === 'quality', () => togglePanel('quality'));
  add('Refresh', false, () => { send({ t: 'refresh' }); toast('Refreshing', true); });
  add('View only', viewOnly, () => {
    viewOnly = !viewOnly;
    if (viewOnly) { releaseHeld(); clearMods(); }
    renderTools();
  }, 'warn');
  add('Clipboard', openPanel === 'clip', () => togglePanel('clip'));
  add('Files', openPanel === 'files', () => togglePanel('files'));
  add('Reset zoom', false, () => resetView());
  if (fullscreenSupported()) add('Fullscreen', false, toggleFullscreen);
  add('Logout', false, () => { if (confirm('Disconnect and log out?')) logout(); });
}

function renderQuality() {
  const row = $('qualityRow');
  row.textContent = '';
  let active = qualityName;
  if (!active) {
    for (const k of Object.keys(QUALITY)) {
      const p = QUALITY[k];
      if (p.quality === cfgState.quality && p.fps === cfgState.fps && p.scale === cfgState.scale) active = k;
    }
  }
  for (const k of Object.keys(QUALITY)) {
    const p = QUALITY[k];
    const b = el('button', { type: 'button', class: 'btn' + (active === k ? ' on' : ''), text: p.label });
    b.addEventListener('click', () => {
      qualityName = k;
      LS.set('quality', k);
      send({ t: 'cfg', quality: p.quality, fps: p.fps, scale: p.scale });
      renderQuality();
    });
    row.appendChild(b);
  }
}

function renderMonitors() {
  const row = $('monitorRow');
  row.textContent = '';
  for (const m of monitors) {
    const label = 'Monitor ' + (m.i + 1) + (m.primary ? ' (primary)' : '') + ' ' + m.w + '×' + m.h;
    const b = el('button', { type: 'button', class: 'btn' + (m.i === curMonitor ? ' on' : ''), text: label });
    b.addEventListener('click', () => { send({ t: 'mon', i: m.i }); resetView(); });
    row.appendChild(b);
  }
}

function renderStatus() {
  const res = streamW + '×' + streamH;
  const parts = [connState];
  if (connOk) parts.push(stats.fps + ' fps', stats.kbs + ' kB/s', res);
  statusEl.textContent = (me && me.host ? me.host + ' · ' : '') + parts.join(' · ');
  statusEl.className = 'status ' + (connOk ? 'ok' : 'bad');
}
setInterval(() => {
  stats.fps = stats.frames;
  stats.kbs = Math.round(stats.bytes / 1024);
  stats.frames = 0; stats.bytes = 0;
  if (!sheet.hidden) renderStatus();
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
  b.addEventListener('click', () => { clearMods(); sendInput({ t: 'combo', k: keys }); });
  return b;
}
function actionBtn(label, a, confirmMsg) {
  const b = el('button', { type: 'button', class: 'btn small', text: label });
  b.addEventListener('click', () => {
    if (viewOnly) return;
    if (confirmMsg && !confirm(confirmMsg)) return;
    sendInput({ t: 'action', a });
  });
  return b;
}

function buildKeys() {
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
  sr.appendChild(actionBtn('Lock PC', 'lock', 'Lock the PC?'));
}

// ---------------------------------------------------------------- clipboard panel
async function copyToPhone(text) {
  try {
    if (navigator.clipboard && navigator.clipboard.writeText) { await navigator.clipboard.writeText(text); return true; }
  } catch { /* fall through */ }
  const ta = $('clipOut');
  try {
    ta.focus();
    ta.select();
    ta.setSelectionRange(0, text.length);
    return document.execCommand('copy');
  } catch { return false; }
}
$('clipGet').addEventListener('click', () => { if (!send({ t: 'clipget' })) toast('Not connected'); });
$('clipCopy').addEventListener('click', async () => {
  const ok = await copyToPhone($('clipOut').value);
  toast(ok ? 'Copied to phone' : 'Copy failed - select the text manually', ok);
});
$('clipSend').addEventListener('click', () => {
  if (viewOnly) { toast('View-only mode is on'); return; }
  if (sendInput({ t: 'clipset', text: $('clipIn').value })) toast('Sent to PC clipboard', true);
  else toast('Not connected');
});
$('clipPaste').addEventListener('click', async () => {
  try { $('clipIn').value = await navigator.clipboard.readText(); } catch { toast('Paste blocked - long-press the box to paste'); }
});

// ---------------------------------------------------------------- files panel
const fileState = { path: '', parent: null, loaded: false };

function fmtSize(n) {
  if (!Number.isFinite(n) || n < 0) return '';
  const u = ['B', 'KB', 'MB', 'GB', 'TB'];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (i === 0 ? n : n.toFixed(n < 10 ? 1 : 0)) + ' ' + u[i];
}
function joinPath(dir, name) {
  if (!dir) return name;
  return dir.endsWith('\\') ? dir + name : dir + '\\' + name;
}

async function loadFiles(path) {
  const list = $('fileList');
  list.textContent = '';
  list.appendChild(el('div', { class: 'empty', text: 'Loading…' }));
  let r;
  try { r = await api('/api/files?path=' + encodeURIComponent(path)); } catch { list.textContent = ''; list.appendChild(el('div', { class: 'empty', text: 'Cannot reach the PC.' })); return; }
  if (r.status === 401) { showLogin('Session expired. Please sign in again.'); return; }
  if (!r.ok || !r.data) {
    list.textContent = '';
    list.appendChild(el('div', { class: 'empty', text: (r.data && r.data.error) || 'Cannot open this folder.' }));
    return;
  }
  const d = r.data;
  fileState.path = typeof d.path === 'string' ? d.path : '';
  fileState.parent = typeof d.parent === 'string' ? d.parent : null;
  fileState.loaded = true;
  renderCrumbs();
  list.textContent = '';
  const entries = Array.isArray(d.entries) ? d.entries : [];
  if (!entries.length) list.appendChild(el('div', { class: 'empty', text: 'Empty folder' }));
  for (const en of entries) {
    const name = String(en.name);
    const full = fileState.path ? joinPath(fileState.path, name) : name;
    const row = el('button', { type: 'button', class: 'frow' + (en.dir ? ' dir' : '') });
    row.appendChild(el('span', { class: 'ico' }));
    row.appendChild(el('span', { class: 'nm', text: name }));
    if (!en.dir) row.appendChild(el('span', { class: 'sz', text: fmtSize(Number(en.size)) }));
    row.addEventListener('click', () => { if (en.dir) loadFiles(full); else downloadFile(full, name); });
    list.appendChild(row);
  }
  $('filesUp').disabled = fileState.path === '';
}

function renderCrumbs() {
  const c = $('crumbs');
  c.textContent = '';
  const mk = (label, path) => {
    const b = el('button', { type: 'button', class: 'btn', text: label });
    b.addEventListener('click', () => loadFiles(path));
    c.appendChild(b);
  };
  mk('Drives', '');
  const parts = fileState.path.split('\\').filter(Boolean);
  let acc = '';
  parts.forEach((p, i) => {
    c.appendChild(el('span', { class: 'sep', text: '›' }));
    acc = i === 0 ? p + '\\' : joinPath(acc, p);
    mk(p, acc);
  });
}

function downloadFile(full, name) {
  const a = el('a', { href: '/api/download?path=' + encodeURIComponent(full), download: name });
  a.style.display = 'none';
  document.body.appendChild(a);
  a.click();
  setTimeout(() => a.remove(), 1000);
  toast('Downloading ' + name, true);
}

$('filesUp').addEventListener('click', () => { if (fileState.path) loadFiles(fileState.parent || ''); });
$('filesRefresh').addEventListener('click', () => loadFiles(fileState.path));
$('filesUpload').addEventListener('click', () => {
  if (!fileState.path) { toast('Open a folder first'); return; }
  $('fileInput').click();
});
$('fileInput').addEventListener('change', () => {
  const input = $('fileInput');
  const files = Array.from(input.files || []);
  input.value = '';
  if (files.length) uploadFiles(files);
});

function uploadFiles(files) {
  const dir = fileState.path;
  const fd = new FormData();
  for (const f of files) fd.append('file', f, f.name);
  const xhr = new XMLHttpRequest();
  const prog = $('upProg'), bar = $('upBar'), txt = $('upTxt');
  prog.hidden = false;
  bar.style.width = '0%';
  txt.textContent = 'Uploading…';
  xhr.open('POST', '/api/upload?dir=' + encodeURIComponent(dir));
  xhr.withCredentials = true;
  xhr.setRequestHeader('X-MyDesk', '1');
  xhr.upload.onprogress = (e) => {
    if (!e.lengthComputable) return;
    const pct = Math.round((e.loaded / e.total) * 100);
    bar.style.width = pct + '%';
    txt.textContent = pct + '% (' + fmtSize(e.loaded) + ' / ' + fmtSize(e.total) + ')';
  };
  xhr.onload = () => {
    prog.hidden = true;
    if (xhr.status === 401) { showLogin('Session expired. Please sign in again.'); return; }
    if (xhr.status >= 200 && xhr.status < 300) { toast('Uploaded ' + files.length + ' file' + (files.length > 1 ? 's' : ''), true); loadFiles(fileState.path); return; }
    let msg = 'Upload failed (' + xhr.status + ')';
    try { const j = JSON.parse(xhr.responseText); if (j && j.error) msg = j.error; } catch { /* ignore */ }
    toast(msg);
  };
  xhr.onerror = () => { prog.hidden = true; toast('Upload failed'); };
  xhr.send(fd);
}

// ---------------------------------------------------------------- draggable floating button
let fabPos = null;
function loadFabPos() {
  try { const p = JSON.parse(LS.get('fab', 'null')); if (p && Number.isFinite(p.x) && Number.isFinite(p.y)) return p; } catch { /* ignore */ }
  return null;
}
function placeFab() {
  const w = window.innerWidth, h = window.innerHeight, s = 48, m = 8;
  if (!fabPos) fabPos = { x: w - s - 12, y: Math.round(h * 0.45) };
  fabPos.x = clamp(fabPos.x, m, Math.max(m, w - s - m));
  fabPos.y = clamp(fabPos.y, m, Math.max(m, h - s - m));
  fab.style.left = fabPos.x + 'px';
  fab.style.top = fabPos.y + 'px';
}
function clampFab() { placeFab(); }
fabPos = loadFabPos();
placeFab();

(() => {
  let sx = 0, sy = 0, ox = 0, oy = 0, dragging = false, pid = -1;
  fab.addEventListener('pointerdown', (e) => {
    pid = e.pointerId; dragging = false;
    sx = e.clientX; sy = e.clientY; ox = fabPos.x; oy = fabPos.y;
    try { fab.setPointerCapture(pid); } catch { /* ignore */ }
    e.preventDefault();
  });
  fab.addEventListener('pointermove', (e) => {
    if (e.pointerId !== pid) return;
    const dx = e.clientX - sx, dy = e.clientY - sy;
    if (!dragging && Math.hypot(dx, dy) > 6) dragging = true;
    if (dragging) { fabPos.x = ox + dx; fabPos.y = oy + dy; placeFab(); }
  });
  const up = (e) => {
    if (e.pointerId !== pid) return;
    pid = -1;
    if (dragging) LS.set('fab', JSON.stringify(fabPos));
    else if (e.type === 'pointerup') openSheet();
    dragging = false;
  };
  fab.addEventListener('pointerup', up);
  fab.addEventListener('pointercancel', up);
})();

// ---------------------------------------------------------------- init
buildKeys();
renderTools();
renderQuality();
renderStatus();
placeFab();

if ('serviceWorker' in navigator) {
  window.addEventListener('load', () => { navigator.serviceWorker.register('sw.js').catch(() => { /* ignore */ }); });
}

boot();
})();
