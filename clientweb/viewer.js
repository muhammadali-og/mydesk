// Remote screen viewer: frame decode queue + ack, zoom/pan, touch gestures, desktop mouse/keyboard,
// soft keyboard, special keys, quality presets, monitor picker. Adapted from the v1 web client; the
// transport is abstracted behind setSender() (JSON goes over the MDP channel).
import { $, el, LS, clamp, toast, calm as still } from './util.js';

const clamp01 = (v) => clamp(v, 0, 1);
const now = () => performance.now();

const stage = $('stage'), wrap = $('wrap'), canvas = $('screen'), kbd = $('kbd');
const ctx = canvas.getContext('2d', { alpha: false });
export { canvas };

let sender = () => false, buffered = () => 0;
const hooks = { renderTools() {}, onStatus() {}, keyCapture() {}, async beforePaste() {}, copied() {}, waiting() {}, link() {}, picture() {}, keyboard() {}, recording: () => false, full: () => false };
export function setSender(fn, waiting) { sender = fn; buffered = waiting; }   // waiting(): bytes not sent yet
export function setHooks(h) { Object.assign(hooks, h); }

// ---------------------------------------------------------------- state
let gen = 0;                       // bumped on reset: stale async work is dropped
const frameQ = [];
let pumping = false;
let streamW = 16, streamH = 9;
let monitors = [], curMonitor = 0;
let cfgState = { quality: 0, fps: 0, scale: 0 };
let presetFor = null;              // videoOn when the quality preset was last sent, null = not yet
let permInput = true, userViewOnly = false;
let sideButtons = false;           // it knows the back and forward buttons of a mouse; an older one takes them for the left one
let hostPhone = false;             // it is a phone or tablet: a finger that swipes here is one that swipes there
export const isPhone = () => hostPhone;
let hostTouch = false;             // the other device is a phone, or shows no pointer: fingers fit it better
let noInput = '';                  // it can't be controlled right now: 'off' (its user can switch that on) or 'none' (its app can't)
const modeKey = () => (hostTouch ? 'modephone' : 'mode');   // what the user chose, if anything, for that kind of device
/** A phone or tablet: a finger is the main way to point. */
export const coarse = () => !!globalThis.matchMedia?.('(pointer: coarse)').matches;
const modeFor = () => { const m = LS.get(modeKey(), ''); return m === 'touch' || m === 'trackpad' ? m : coarse() && !hostTouch ? 'trackpad' : 'touch'; };
let inputMode = modeFor();
let qualityName = LS.get('quality', 'balanced');
// What was chosen for this remote device: { quality, sound, stretch, match, monitor }. One without a choice gets the defaults,
// which are what was set for all of them before 3.7.
let prefs = {}, prefKey = '';
export function remember(k, v) { prefs[k] = v; if (prefKey) LS.set(prefKey, JSON.stringify(prefs)); }
export const remembered = (k, d) => (typeof prefs[k] === typeof d ? prefs[k] : d);
/** A session with this device begins; after reset(). */
export function setDevice(id) {
  prefKey = 'view.' + id;
  try { prefs = JSON.parse(LS.get(prefKey, '')) || {}; } catch { prefs = {}; }
  qualityName = remembered('quality', LS.get('quality', 'balanced'));
  stretch = remembered('stretch', LS.get('stretch', '') === '1');
  wantMonitor = remembered('monitor', -1);
  if (wantMonitor < 0) wantMonitor = null;
  matchNext = remembered('match', false);
}
export const forgetDevice = (id) => LS.del('view.' + id);
const cursor = { x: 0.5, y: 0.5 };
const view = { z: 1, ox: 0, oy: 0 };
let base = { w: 0, h: 0, sw: 0, sh: 0, box: { x: 0, y: 0, w: 0, h: 0 }, tall: 0 };   // box: where the picture may be now; tall: its height without the on-screen keyboard
const stats = { frames: 0, bytes: 0, fps: 0, kbs: 0 };

// fps and scale are for JPEG frames; vfps and vscale when the screen comes as a video track: a coarser picture of full
// size reads better than a small one, and sharpens when it stands still. quality differs between presets: presetOf()
// tells them apart by it.
export const QUALITY = {
  smooth: { label: 'Smooth', desc: 'Best for motion, a little softer', quality: 50, fps: 20, vfps: 60, scale: 0.75, vscale: 1 },
  balanced: { label: 'Balanced', desc: 'Fluid and clear', quality: 60, fps: 15, vfps: 60, scale: 1 },
  high: { label: 'Sharp', desc: 'Finest picture, uses more data', quality: 85, fps: 15, vfps: 60, scale: 1 },
  saver: { label: 'Data saver', desc: 'For slow connections', quality: 35, fps: 8, vfps: 15, scale: 0.5, vscale: 1 },
};
/** The preset the host says it uses, or ''. Not by fps (older hosts allow 30 at most) nor by scale (it follows the window). */
export const presetOf = (c) => Object.keys(QUALITY).find((k) => QUALITY[k].quality === c.quality) || '';
const preset = () => QUALITY[qualityName] || QUALITY.balanced;
export const qualityLabel = () => (ease ? preset().label + ', lowered for now' : (QUALITY[presetOf(cfgState)] || { label: 'Custom' }).label);

// A device too weak or too busy to decode the picture asks for less: first fewer frames, then a smaller picture. After a
// calm while (a screen at rest counts) it tries the step before again; when that fails, the next try waits twice as long.
// shortcut: the limits in fellBehind() are reasoned, not measured; tune them if a phone is lowered for no reason or too late.
const EASE = [{ fps: 60, scale: 1 }, { fps: 30, scale: 1 }, { fps: 30, scale: 0.75 }, { fps: 30, scale: 0.5 }];
const LAG_SECONDS = 3, SETTLE_SECONDS = 5, CALM_SECONDS = 20, CALM_MOST = 320;
let ease = 0, lag = 0;             // lag: bad seconds in a row; below 0 while the last change settles
let calm = 0, calmWait = CALM_SECONDS;   // good seconds in a row, and how many a step back up takes
let raised = false;                // the last change was a step up that hasn't proved itself yet
function fullQuality() { ease = 0; lag = 0; calm = 0; calmWait = CALM_SECONDS; raised = false; }
let paused = false;                // nobody sees the picture: one frame a second
/** What to ask the host for. fit: the part of the remote screen's size that this window shows. */
export const wanted = (p, video, level, idle, fit = 1) => ({
  quality: p.quality, fps: idle ? 1 : Math.min(video ? p.vfps : p.fps, EASE[level].fps), scale: Math.max(0.25, Math.min(fit, (video && p.vscale || p.scale) * EASE[level].scale)),
});
/** Did decoding fall behind between two samples, a second apart, of { got, decoded, dropped, lost (packets), time (seconds from
 *  each picture's start to its end, added up) }? Pictures that arrive in a bunch or in part are dropped too: that is the network's
 *  doing, so drops count only when decoding fills the time. A decoder that works on several at once is slow with each, not too slow. */
export function fellBehind(a, b) {
  const lost = b.lost > a.lost;                          // then pictures wait for packets, not for this device
  const got = b.got - a.got, waiting = (s) => s.got - s.decoded - s.dropped, done = b.decoded - a.decoded;
  const spent = b.time - a.time, each = done > 0 && spent >= 0 ? spent / done : 0;
  const busy = each ? each * got >= 1 && (spent < 1.2 || each > 0.1) : !lost;
  return got >= 5 && ((b.dropped - a.dropped >= got * 0.2 && busy) || (!lost && waiting(b) > 15 && waiting(b) > waiting(a)));
}
export function checkLag(a, b) {
  if (lag < 0) { lag++; return; }
  const skip = preset().vfps <= 30;                      // already at 30: only a smaller picture helps
  if (fellBehind(a, b)) {
    calm = 0;
    if (++lag < LAG_SECONDS || ease === EASE.length - 1) return;
    if (!ease) toast('This device is too busy for the full picture. MyDesk lowers it for now and raises it again by itself.', true);
    ease += !ease && skip ? 2 : 1;
    if (raised) calmWait = Math.min(calmWait * 2, CALM_MOST);
    raised = false;
  } else {
    lag = 0;
    if (++calm < calmWait) return;
    if (!ease) { raised = false; calmWait = CALM_SECONDS; return; }
    ease -= ease === 2 && skip ? 2 : 1;
    raised = true;
  }
  calm = 0;
  lag = -SETTLE_SECONDS;
  sendQuality();
  renderQuality();
  hooks.renderTools();
}

// ---------------------------------------------------------------- video track
// A P2P connection may carry the screen as an H.264 WebRTC track (docs/PROTOCOL_P2P.md); the host
// says so in hello.video. It has the canvas's place and size, so zoom, input mapping
// and recording work unchanged.
const videoEl = document.createElement('video');
videoEl.muted = true; videoEl.playsInline = true; videoEl.autoplay = true;
// It lies over the canvas and is shown as it is: copying every frame to the canvas cost half of them. The canvas
// keeps the input, the size and the JPEG frames, and gets the video only while a recording reads it.
videoEl.className = 'remote-video';
wrap.appendChild(videoEl);
// Extra-sharp text: parts of a resting screen that the video's halved colours would blur come once more without loss and
// lie over it until the host says that they changed. Hidden while empty: a layer over the video costs the graphics chip.
const fineEl = el('canvas', { class: 'remote-fine' });
fineEl.hidden = true;
wrap.appendChild(fineEl);
const fineCtx = fineEl.getContext('2d');
const fineTiles = new Set();
let fineOn = LS.get('fine', '1') === '1', hostFine = false;
export const isFine = () => fineOn;
export function setFine(on) { fineOn = !!on; LS.set('fine', fineOn ? '1' : '0'); sendFine(); }
function sendFine() {
  dropFine();
  if (!hostFine) return;
  send({ t: 'fine', on: fineOn && videoOn && qualityName !== 'saver' });
}
function dropFine(rects) {
  if (rects) for (const [x, y, w, h] of rects) {
    fineCtx.clearRect(x, y, w, h);
    for (const k of fineTiles) { const [kx, ky] = k.split(','); if (kx >= x && kx < x + w && ky >= y && ky < y + h) fineTiles.delete(k); }
  } else { fineCtx.clearRect(0, 0, fineEl.width, fineEl.height); fineTiles.clear(); }
  fineEl.hidden = !fineTiles.size;
}
/** { t:'fine', clear: [[x, y, w, h]] }: these changed. In the frames' queue: a tile may still be on its way to the canvas. */
export function handleFine(m) { if (Array.isArray(m.clear)) { frameQ.push({ gen, clear: m.clear.filter((r) => Array.isArray(r) && r.length === 4 && r.every(Number.isFinite)) }); pump(); } }
const PAUSE_MS = 10000;             // the page hidden for longer: save data and battery
const VIDEO_NUDGE_MS = 5000;        // no decoded picture by then: ask for a key frame and go on waiting
const VIDEO_GIVE_UP_MS = 20000;     // still none: JPEG frames, for the rest of the session
let videoOn = false, videoRx = null, videoBytes = -1, videoWatch = 0, decode = null;

/** Wait for the first picture. A slow phone or a lost key frame needs time; some browsers can't decode the stream at all. */
function watchVideo() {
  if (videoWatch || videoEl.videoWidth) return;          // a hello that comes again doesn't start the wait anew
  videoWatch = setTimeout(() => {
    if (videoEl.videoWidth) { stopWatch(); return; }
    hooks.waiting(true);
    requestRefresh();
    videoWatch = setTimeout(() => {
      stopWatch();
      if (!videoEl.videoWidth) { videoOn = false; send({ t: 'novideo' }); }
    }, VIDEO_GIVE_UP_MS - VIDEO_NUDGE_MS);
  }, VIDEO_NUDGE_MS);
}
function stopWatch() { clearTimeout(videoWatch); videoWatch = 0; hooks.waiting(false); }

/** The connection's incoming video track (or null). Called on every connect and resume. */
export function setVideo(track, receiver, stats) {
  showVideo(false);
  linkStats = stats || null; seen = ping = null;
  videoRx = track ? receiver || null : null;
  videoBytes = -1; decode = null;
  videoEl.srcObject = track ? new MediaStream([track]) : null;
  if (track) videoEl.play().catch(() => { /* autoplay of muted video is allowed; retried on the next frame */ });
}

let videoShown = false, pictured = false;   // pictured: the first real picture of this session was here
function firstPicture() { if (!pictured) { pictured = true; hooks.picture(); } }
function showVideo(on) {
  if (on === videoShown) return;
  if (!on) paintVideo(false);                        // the last picture stays while the next one is on its way; the pointer goes on over it
  videoShown = on;
  videoEl.classList.toggle('on', on);
}
/** Copies the picture to the canvas, for a recording. */
export function paintVideo(withPointer = true) {
  if (!videoShown) return;
  if (Math.abs(videoEl.videoWidth - streamW) <= 1) ctx.drawImage(videoEl, 0, 0);
  else ctx.drawImage(videoEl, 0, 0, canvas.width, canvas.height);   // the last picture of the old size, until the new one is here
  if (fineTiles.size) ctx.drawImage(fineEl, 0, 0);
  if (withPointer && shape && pointer.known) ctx.drawImage(shape.img, cursor.x * streamW - shape.hx, cursor.y * streamH - shape.hy);
}   // a padded (even) size is cropped by the canvas
let presented = 0;                   // the browser shows more frames than it calls us for
function drawVideo(now, meta) {
  const shown = meta?.presentedFrames ? Math.max(1, meta.presentedFrames - presented) : 1;
  presented = meta?.presentedFrames || 0;
  // Skip frames of another size (monitor or scale change) until the matching hello resized the canvas;
  // the encoder pads odd sizes by one pixel.
  if (videoOn && videoEl.videoWidth && Math.abs(videoEl.videoWidth - streamW) <= 1 && Math.abs(videoEl.videoHeight - streamH) <= 1) {
    showVideo(true);
    firstPicture();
    if (hooks.recording()) paintVideo();
    stats.frames += Math.min(shown, 120);   // a new stream starts its own count
    if (videoWatch) stopWatch();
  } else showVideo(false);
  if (videoEl.requestVideoFrameCallback) videoEl.requestVideoFrameCallback(drawVideo);
  else requestAnimationFrame(drawVideo);
}
if (videoEl.requestVideoFrameCallback) videoEl.requestVideoFrameCallback(drawVideo);
else requestAnimationFrame(drawVideo);

async function videoKbs() {
  if (!videoRx) return 0;
  let total = 0, s = null;
  const g = gen;
  try { (await videoRx.getStats()).forEach((r) => { if (r.type === 'inbound-rtp') { rtp = r; total = r.bytesReceived || 0; s = { got: r.framesReceived, decoded: r.framesDecoded, dropped: r.framesDropped, lost: r.packetsLost, time: r.totalDecodeTime }; } }); } catch { return 0; }
  if (g !== gen) return 0;
  if (document.hidden || paused || !videoEl.videoWidth) s = null;   // a page in the background drops frames on purpose
  behind = !!(s && decode && fellBehind(decode, s));
  if (s && decode) checkLag(decode, s);
  decode = s;
  const d = videoBytes < 0 ? 0 : total - videoBytes;   // the first sample only sets the baseline
  videoBytes = total;
  return d > 0 ? d : 0;
}

// For the Connection panel (info.js): the delay and the path of the connection, and what got lost of the video.
let linkStats = null, rtp = null, seen = null, behind = false, ping = null;
/** The delay to report. key changes with every answer the browser got: it checks only every few seconds and repeats the last
 *  one until then, so a single late answer would look like a slow connection for as long. Of the last two, the quicker counts. */
export function answered(last, key, ms) { return !ms || last?.key === key ? last : { key, ms, rtt: Math.min(ms, last?.ms ?? ms) }; }
const ROUTES = { host: 'Direct, same network', relay: 'Through a relay server' };
async function measureLink() {
  const out = { rtt: 0, loss: -1, decode: 0, route: '', behind };
  behind = false;
  const pair = {}, cand = {};
  let used = '';
  try {
    (await linkStats()).forEach((r) => {
      if (r.type === 'transport') used = r.selectedCandidatePairId || used;
      else if (r.type === 'candidate-pair') { pair[r.id] = r; if (r.selected) used = r.id; }
      else if (/-candidate$/.test(r.type)) cand[r.id] = r.candidateType;
    });
  } catch { return out; }
  const p = pair[used];
  if (p) {
    ping = answered(ping, p.responsesReceived ?? p.currentRoundTripTime, (p.currentRoundTripTime || 0) * 1000);
    out.rtt = ping?.rtt || 0;
    const types = [cand[p.localCandidateId], cand[p.remoteCandidateId]];
    out.route = types.includes('relay') ? ROUTES.relay : types.every((t) => t === 'host') ? ROUTES.host : 'Direct, over the internet';
  }
  if (rtp) {
    const d = (k) => Math.max(0, (rtp[k] || 0) - (seen?.[k] || 0));
    if (seen) {
      const lost = d('packetsLost'), got = d('packetsReceived'), n = d('framesDecoded');
      out.loss = lost + got >= 20 ? lost / (lost + got) : 0;
      if (n) out.decode = d('totalDecodeTime') * 1000 / n;
    }
    seen = rtp; rtp = null;
  }
  return out;
}

export const getStats = () => ({ fps: stats.fps, kbs: stats.kbs, w: streamW, h: streamH, video: videoOn });
export const getMonitors = () => ({ list: monitors, cur: curMonitor });
export const getMode = () => inputMode;
export const isViewOnly = () => userViewOnly || !permInput || !!noInput;
export const getNoInput = () => noInput;
export const isUserViewOnly = () => userViewOnly;
export const kbdFocused = () => document.activeElement === kbd;

const send = (o) => sender(o);
function sendInput(o) {
  const often = o.t === 'mm' || o.t === 'wh';
  if (!often) comp.fixed = [...comp.sent].length;   // a click or a key may have moved the caret there: what was typed before it stays
  if (isViewOnly()) return false;
  if (!often) nudge();
  return sender(o);
}
// A lost message is sent again as soon as three later ones arrive, else only after 0.4 s or more: so long a button whose
// release was lost stays pressed there. So a few empty messages follow each press and release; hosts ignore them.
// Measured with 10 % loss: without them 1 in 10 came later than 0.2 s, with three 1 in 20, with six 1 in 100.
let nudges = [];
function nudge() {
  nudges.forEach(clearTimeout);
  nudges = [8, 16, 26, 40, 60, 90].map((ms) => setTimeout(() => sender({ t: 'nop' }), ms));
}

export function setPermInput(b) {
  permInput = !!b;
  if (!permInput) { releaseHeld(); clearMods(); setDrawing(false); }
  syncKeyCapture();
  layout();                                             // the trackpad comes and goes with it
}
export function setUserViewOnly(b) {
  userViewOnly = !!b;
  if (userViewOnly) { releaseHeld(); clearMods(); rightNext = false; setDrawing(false); }
  syncKeyCapture();
}
export function setMode(m) { tapUp(); inputMode = m; LS.set(modeKey(), m); ownPointer(); layout(); }

/** Start of a new session (or after it ended). */
export function reset() {
  gen++;
  pictured = false;
  frameQ.length = 0;
  releaseAll();
  monitors = []; curMonitor = 0;
  setDrawing(false);
  resetPointer();
  videoOn = false; stopWatch(); dropFine();
  cfgState = { quality: 0, fps: 0, scale: 0 };
  presetFor = null; fullQuality();
  wantMonitor = null; noInput = '';
  matchOn = matchNext = false; matchFor = -1;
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
  stopWatch();
  presetFor = null; fullQuality();
  matchFor = -1;                      // the host undid it with the old session
  wantMonitor = curMonitor;
}

// ---------------------------------------------------------------- session messages
export function handleHello(m) {
  monitors = Array.isArray(m.monitors) ? m.monitors : [];
  curMonitor = Number.isFinite(m.monitor) ? m.monitor : 0;
  let moving = false;                  // to another monitor: its hello follows
  if (wantMonitor !== null) {
    const want = wantMonitor;
    wantMonitor = null;
    if (want !== curMonitor && monitors.some((x) => x && x.i === want)) { moving = true; send({ t: 'mon', i: want }); }
  }
  cfgState = { quality: m.quality, fps: m.fps, scale: m.scale };
  hostFits = m.fit === true;
  hostPhone = m.touch === true;
  sideButtons = m.sidebuttons === true;
  hostTouch = hostPhone || m.cursor !== true;
  renderKeys();
  inputMode = modeFor();
  ownPointer();
  const no = m.noinput === 'off' || m.noinput === 'none' ? m.noinput : '';
  if (no !== noInput) { noInput = no; if (no) { releaseHeld(); clearMods(); } syncKeyCapture(); }
  videoOn = !!m.video && !!videoEl.srcObject;
  if (m.video && !videoOn) send({ t: 'novideo' });   // the host sends video we never received
  hostFine = m.fine === true;
  if (videoOn) { videoEl.play().catch(() => {}); watchVideo(); } else stopWatch();
  if (m.w > 0 && m.h > 0) resizeCanvas(m.w, m.h);
  if (presetFor !== videoOn) {         // first hello, or the picture switched between video and JPEG frames
    presetFor = videoOn;
    const p = wish();
    if (p.quality !== m.quality || p.fps !== m.fps || p.scale !== m.scale) sendQuality();
  }
  if (m.stat === true) send({ t: 'stat' });
  sendFine();
  if (matchNext && m.res === true && permInput) { matchOn = true; matchNext = false; }
  if (matchOn && matchFor !== curMonitor && !moving) sendMatch();
  if (m.cursor === true) send({ t: 'cursor' });          // the pointer's shape instead of a pointer in the picture
  renderMonitors();
  renderQuality();
  hooks.renderTools();
}
function sendQuality() {
  cfgState = wish();                                    // shown at once; the next hello confirms it
  send({ t: 'cfg', ...cfgState });
}
// A picture shrunk here is blurry: the browser only blends neighbouring pixels. The host shrinks it better, before it is
// encoded, and exactly to this window's pixels. Not where the pixels are too small to see, nor for JPEG frames.
let hostFits = false, fitTimer = 0;
const FIT_MS = 400;                // a window being dragged asks once
const dpr = () => window.devicePixelRatio || 1;
function fit4host() {
  const m = monitors.find((x) => x && x.i === curMonitor);
  if (!hostFits || !videoOn || !m?.w || !m?.h || !base.w || dpr() >= 2) return 1;
  // from the monitor's shape: the picture's is rounded, and asking again for each rounding never came to an end
  const s = (stretch ? Math.max : Math.min)(base.box.w / m.w, base.tall / m.h) * dpr() * view.z;
  return s > 0.999 ? 1 : s;
}
// Match my window: the remote monitor takes the resolution that suits this window best, and its picture is shown pixel by pixel.
const MATCH_MS = 1500;             // the monitor over there goes black for a moment: not while the window is being dragged
let matchNext = false;             // it was on in the last session with this device: again, once the host says it can
let matchOn = false, matchAsked = false, matchFor = -1, matchSize = '', matchTimer = 0;
export const isMatched = () => matchOn;
export function setMatch(on) {
  matchOn = matchAsked = !!on;
  remember('match', matchOn);
  if (matchOn) sendMatch(); else { matchFor = -1; clearTimeout(matchTimer); send({ t: 'res' }); layout(); }
}
/** The host's answer, or that it undid it. */
export function handleMatch(m) {
  const mon = monitors.find((x) => x && x.i === curMonitor);
  if (m.on === true && matchAsked) toast(mon && m.w === mon.w && m.h === mon.h ? 'That screen already has the best resolution for your window. “Fill screen” removes the borders.'
    : 'The other screen changes its resolution to suit this window. It changes back when you leave.', true);
  matchAsked = false;
  if (m.on !== true) { matchOn = false; matchFor = -1; clearTimeout(matchTimer); }
  layout(); hooks.renderTools();
}
/** The window in pixels. On a small, dense screen those are too small to read: count fewer. */
function windowPixels() { const k = dpr() / Math.max(1, dpr() / 1.5); return { w: Math.round(stage.clientWidth * k), h: Math.round(stage.clientHeight * k) }; }
function sendMatch() {
  const p = windowPixels();
  if (!p.w || !p.h) return;
  matchFor = curMonitor; matchSize = p.w + 'x' + p.h;
  send({ t: 'res', ...p });
}
function askMatch() {
  clearTimeout(matchTimer);
  if (!matchOn || matchFor < 0) return;
  matchTimer = setTimeout(() => { const p = windowPixels(); if (matchOn && matchFor >= 0 && matchSize !== p.w + 'x' + p.h && !kbdFocused()) sendMatch(); }, MATCH_MS);
}
const wish = () => wanted(preset(), videoOn, ease, paused, fit4host());
function askFit() {
  clearTimeout(fitTimer);
  if (!hostFits) return;
  fitTimer = setTimeout(() => {
    if (presetFor === null) return;
    const m = monitors.find((x) => x && x.i === curMonitor);
    if (m && Math.abs(wish().scale - cfgState.scale) * m.w >= 2) sendQuality();   // the host rounds to even sizes
  }, FIT_MS);
}
let pauseTimer = 0;
function setPaused(p) {
  if (p === paused || (p && hooks.recording())) return;
  paused = p;
  if (presetFor !== null) sendQuality();
}
document.addEventListener('visibilitychange', () => {
  clearTimeout(pauseTimer);
  if (document.hidden) pauseTimer = setTimeout(setPaused, PAUSE_MS, true); else setPaused(false);
});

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
  const fine = !!(f.flags & 2);
  if (!fine && f.w > 0 && f.h > 0 && (f.w !== canvas.width || f.h !== canvas.height)) resizeCanvas(f.w, f.h);
  const decoded = await Promise.all(f.rects.map((r) =>
    createImageBitmap(new Blob([r.bytes], { type: fine ? 'image/png' : 'image/jpeg' })).catch(() => null)));
  if (g !== gen) { for (const b of decoded) if (b) b.close(); return; }
  for (let i = 0; i < decoded.length; i++) {
    const bmp = decoded[i];
    if (!bmp) continue;
    if (fine) {
      if (f.w === fineEl.width && f.h === fineEl.height) { fineCtx.drawImage(bmp, f.rects[i].x, f.rects[i].y); fineTiles.add(f.rects[i].x + ',' + f.rects[i].y); }
      bmp.close();
      continue;
    }
    ctx.drawImage(bmp, f.rects[i].x, f.rects[i].y);
    bmp.close();
  }
  if (fine) fineEl.hidden = !fineTiles.size; else { stats.frames++; firstPicture(); }
  send({ t: 'ack', seq: f.seq });   // the host keeps at most 2 unacked frames in flight
}

async function pump() {
  if (pumping) return;
  pumping = true;
  try {
    while (frameQ.length) {
      const item = frameQ.shift();
      if (item.gen !== gen) continue;
      if (item.clear) { dropFine(item.clear); continue; }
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
  if (canvas.width !== w || canvas.height !== h) {       // a new size clears it: keep the last picture until the next one is here
    const old = el('canvas', { width: canvas.width, height: canvas.height });
    old.getContext('2d').drawImage(canvas, 0, 0);
    canvas.width = w; canvas.height = h;
    ctx.drawImage(old, 0, 0, w, h);
  }
  if (fineEl.width !== w || fineEl.height !== h) { fineEl.width = w; fineEl.height = h; dropFine(); }
  layout();
  hooks.onStatus();
}

// ---------------------------------------------------------------- view (zoom / pan)
const app = $('app'), sheet = $('sheet'), pad = $('pad');
const TOOLS_W = 68;                    // the tools beside the picture on a sideways phone (style.css .wide)
/** Keep the session inside what is really visible (a browser's on-screen keyboard covers the page without
 *  resizing it) and pick where the tools go for that size: style.css .desk, .up, .wide, .float, .strip. */
function fit() {
  const vv = window.visualViewport;
  if (vv && vv.scale < 1.01) { app.style.top = vv.offsetTop + 'px'; app.style.height = vv.height + 'px'; }
  const w = app.clientWidth, h = app.clientHeight, up = w < 600, wide = !up && h < 500 && coarse();
  const beside = w - (stretch ? w : h * streamW / streamH) >= TOOLS_W;    // they take nothing from the picture there
  const set = { up, wide, desk: !up && !wide, float: wide ? !beside : !up && hooks.full(), strip: (up || wide) && !sheet.hidden && !$('p-keys').hidden };
  const desk = app.classList.contains('desk');
  for (const k in set) app.classList.toggle(k, set[k]);
  if (!set.float) app.classList.remove('open');
  watchKeyboard(w, h);
  if (desk !== set.desk) hooks.renderTools();           // a tablet's keyboard changes the height only
}
/** by finger the picture goes to the top of an upright phone: what is free below it is the trackpad */
const onTop = () => app.classList.contains('up') && inputMode === 'trackpad' && coarse() && !isViewOnly();
function showPad() {
  const end = base.box.y + base.h, free = base.sh - end;
  pad.hidden = !(onTop() && view.z <= 1.02 && free >= 110);
  pad.style.top = end + 16 + 'px';
  app.style.setProperty('--over', app.classList.contains('up') ? 44 + 12 + (pad.hidden ? 0 : end) + 'px' : app.classList.contains('desk') && !app.classList.contains('float') ? '56px' : '12px');
}
// Android's Back and the keyboard's own hide button close the on-screen keyboard but leave the focus in our field, so
// it would still count as open: the height that comes back says it is closed.
const room = { w: 0, h: 0, low: 0 };   // at this width: the most height seen, and the least while the keyboard has the focus
function watchKeyboard(w, h) {
  if (w !== room.w || !kbdFocused()) {                   // without the keyboard this is all there is: another app may share the screen
    const other = w !== room.w;
    room.w = w; room.h = h; room.low = h;
    if (other) hooks.renderTools();                      // another width has room for other tools
  }
  room.h = Math.max(room.h, h);
  if (h > room.low + 100 && h > room.h - 40) kbd.blur();
  else room.low = Math.min(room.low, h);
}
let stretch = LS.get('stretch', '') === '1';
export const isStretched = () => stretch;
/** Fill the whole window, without borders, when the two screens have different shapes. */
export function setStretch(on) { stretch = !!on; remember('stretch', stretch); layout(); }
export const hasBorders = () => { const w = stage.clientWidth, h = stage.clientHeight; return h > 0 && Math.abs(w / h - streamW / streamH) > 0.02; };
/** Where a picture of shape ar is largest with nothing of the phone over it: { x, y, w, h }. hard: always kept free (cutout, bars). soft:
 *  how far the phone's rounded corners reach from each side; clear of them along one side, or of both by 1 - 1/sqrt(2), is enough. */
export function safeBox(sw, sh, ar, hard, soft, fill) {   // hard, soft: [left, top, right, bottom]
  let best = null;
  for (const [kx, ky] of [[1, 0], [0, 1], [0.3, 0.3]]) {
    const x = Math.max(hard[0], soft[0] * kx), y = Math.max(hard[1], soft[1] * ky);
    const w = sw - x - Math.max(hard[2], soft[2] * kx), h = sh - y - Math.max(hard[3], soft[3] * ky);
    const area = fill ? w * h : Math.min(w, h * ar) ** 2 / ar;
    if (w > 0 && h > 0 && (!best || area > best.area + 1)) best = { x, y, w, h, area };
  }
  return best || { x: 0, y: 0, w: sw, h: sh };
}
const CORNER = 40;                 // px, for a page: no browser says how round the screen is
let cornersOf = null;              // the Android app knows it; null from an older one
export function setCorners(f) { cornersOf = f; layout(); }
function guessCorners() {
  const s = globalThis.screen, a = Math.min(s?.width, s?.height), b = Math.max(s?.width, s?.height);
  if (!coarse() || !(b / a >= 1.9)) return [0, 0, 0, 0];
  const wide = innerWidth > innerHeight, left = (size, seen) => Math.max(0, CORNER - Math.max(0, size - seen));   // a side with a bar on it needs none
  const x = left(wide ? b : a, innerWidth), y = left(wide ? a : b, innerHeight);
  return [x, y, x, y];
}
/** [hard, soft] of safeBox for a stage of this height. The bars around it, the keyboard and the key strip keep it clear of an edge already. */
function insets(sh) {
  const c = globalThis.getComputedStyle?.(stage), x = stage.offsetLeft || 0, y = stage.offsetTop || 0;
  const off = [x, y, app.clientWidth - x - stage.clientWidth || 0, globalThis.innerHeight - sh - y - (app.offsetTop || 0) || 0];
  const cut = (a) => a.map((v, i) => Math.max(0, v - Math.max(0, off[i])));
  const soft = cut(cornersOf?.() || guessCorners());
  corner = Math.round(Math.max(...soft) * 0.3);
  app.style.setProperty?.('--corner', corner + 'px');
  return [cut(['--sal', '--sat', '--sar', '--sab'].map((n) => parseFloat(c?.getPropertyValue(n)) || 0)), soft];
}
let corner = 0;                    // px that something in a corner must stay clear of both sides
export const getCorner = () => corner;
let free = null;                   // the insets without the keyboard
/** Larger than the place it has: zoomed in, or the on-screen keyboard is open. */
const overflows = () => base.w * view.z > base.box.w * 1.02 || base.h * view.z > base.box.h * 1.02;
export function layout() {
  if (!app.hidden) fit();
  const sw = stage.clientWidth, sh = stage.clientHeight;
  if (!sw || !sh) return;
  const ar = streamW / streamH;
  // The on-screen keyboard makes the place smaller, not the picture: a small picture is hard to read just when one types.
  const tall = kbdFocused() ? sh + Math.max(0, room.h - app.clientHeight) : sh;
  if (tall === sh || !free) free = insets(sh);
  const box = safeBox(sw, tall, ar, ...free, stretch), old = base;
  let bw = Math.min(box.w, box.h * ar), bh = bw / ar;
  if (stretch) { bw = box.w; bh = box.h; }
  // one pixel of the picture on one pixel of this screen, when it came in this size
  const d = dpr(), m = matchOn && !stretch && monitors.find((x) => x && x.i === curMonitor);
  if (m && bw * d > m.w && bw * d < m.w * 1.3) { bw = m.w / d; bh = m.h / d; }   // sharper with a border than blown up a little
  if (Math.abs(bw * d - streamW) <= 3 && Math.abs(bh * d - streamH) <= 3) { bw = streamW / d; bh = streamH / d; }
  base = { w: bw, h: bh, sw, sh, box: tall === sh ? box : { ...box, h: Math.max(1, Math.min(box.h, sh - box.y)) }, tall: box.h };
  wrap.style.width = bw + 'px';
  wrap.style.height = bh + 'px';
  // What is worked on stays in sight when the keyboard comes up or the phone turns.
  if (overflows() && ((tall > sh && sh < old.sh) || (inputMode === 'trackpad' && (sw !== old.sw || sh !== old.sh)))) Object.assign(view, follow(view, base, cursor));
  clampView();
  applyView();
  showPad();
  askFit();
  askMatch();
}
function clampView() {
  view.z = clamp(view.z, 1, 8);
  const dw = base.w * view.z, dh = base.h * view.z;
  const { x, y, w, h } = base.box;                       // zoomed in, each edge of the picture can still be moved out from under a round corner
  view.ox = dw <= w + 0.5 ? clamp((base.sw - dw) / 2, x, Math.max(x, x + w - dw)) : clamp(view.ox, x + w - dw, x);
  view.oy = dh <= h + 0.5 ? (onTop() ? y : clamp((base.sh - dh) / 2, y, Math.max(y, y + h - dh))) : clamp(view.oy, y + h - dh, y);
  if (view.z === 1) { const d = dpr(); view.ox = Math.round(view.ox * d) / d; view.oy = Math.round(view.oy * d) / d; }   // between two pixels it blurs
}
function applyView() { wrap.style.transform = 'translate(' + view.ox + 'px,' + view.oy + 'px) scale(' + view.z + ')'; placePointer(); }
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
  showPad();
  askFit();
}
function panBy(dx, dy) { view.ox += dx; view.oy += dy; clampView(); applyView(); }
export function resetView() { view.z = 1; clampView(); applyView(); showPad(); askFit(); }
export const isUpright = () => app.classList.contains('up');
export const isDesk = () => app.classList.contains('desk');
export const zoomPercent = () => Math.round(view.z * 100);

function toNorm(cx, cy) {
  const r = canvas.getBoundingClientRect();
  if (!r.width || !r.height) return { x: 0.5, y: 0.5 };
  return { x: clamp01((cx - r.left) / r.width), y: clamp01((cy - r.top) / r.height) };
}

window.addEventListener('resize', layout);
if (globalThis.ResizeObserver) {   // a cutout reported late changes env(), and nothing else says so
  const probe = el('div', { style: 'position:fixed;visibility:hidden;pointer-events:none;width:calc(var(--sal) + 2*var(--sar));height:calc(var(--sat) + 2*var(--sab))' });
  document.body.append(probe);
  new ResizeObserver(() => layout()).observe(probe);
}
for (const ev of ['resize', 'scroll']) window.visualViewport?.addEventListener(ev, layout);
document.addEventListener('fullscreenchange', () => setTimeout(layout, 50));
document.addEventListener('webkitfullscreenchange', () => setTimeout(layout, 50));
document.addEventListener('gesturestart', (e) => e.preventDefault());
document.addEventListener('gesturechange', (e) => e.preventDefault());

// ---------------------------------------------------------------- the remote pointer
// The host sends its shape and leaves it out of the picture, where it would trail behind this device's mouse as a second
// pointer. The mouse wears the shape; without a mouse, or when the remote side moves it, it is drawn on the picture.
const pointerEl = el('img', { class: 'remote-pointer', alt: '' });
pointerEl.hidden = true;
wrap.appendChild(pointerEl);
const POINTER_LEAST = 0.4;         // of its real size: about 13 px
const POINTER_MS = 2000;           // how long a pointer moved by the remote side stays beside the mouse
const shapes = new Map();
const pointer = { known: false, byMouse: false, mine: true, timer: 0 };   // known: cursor says where it is
let shape = null;                  // null = the remote side hides it
function resetPointer() {
  clearTimeout(pointer.timer);
  Object.assign(pointer, { known: false, byMouse: false, mine: true });
  shape = null; shapes.clear();
  pointerEl.hidden = true;
  wrap.style.cursor = '';
}
/** A phone shows no pointer. With the trackpad it gets one here, or nobody would see where a tap lands. */
function ownPointer() {
  const on = inputMode === 'trackpad';
  if (!hostPhone || on === !!shape) return;
  shape = null;
  if (on) {
    const img = new Image();
    img.src = 'data:image/svg+xml,' + encodeURIComponent('<svg xmlns="http://www.w3.org/2000/svg" width="48" height="48"><path d="M2 2v36l9-8 6 14 7-3-6-14h12z" fill="#fff" stroke="#000" stroke-width="2"/></svg>');
    shape = { img, hx: 2, hy: 2 };
    pointerEl.src = img.src;
    pointer.known = true;
  }
  placePointer();
}
/** mine: this device moved it (else the remote side did). */
function pointerMoved(mine) {
  pointer.known = true; pointer.mine = mine;
  clearTimeout(pointer.timer);
  if (!mine && pointer.byMouse && !isViewOnly()) pointer.timer = setTimeout(() => { pointer.mine = true; placePointer(); }, POINTER_MS);
  placePointer();
  if (hooks.recording()) paintVideo();   // shortcut: a recording of JPEG frames has no pointer; draw it on a copy if anyone needs that
}
function placePointer() {
  const inside = cursor.x >= 0 && cursor.x <= 1 && cursor.y >= 0 && cursor.y <= 1;
  pointerEl.hidden = !shape || !pointer.known || !inside || (pointer.mine && pointer.byMouse);
  if (pointerEl.hidden) return;
  // as large as in the picture, but never too small to find on a phone; the zoom enlarges it once more
  const m = monitors.find((x) => x && x.i === curMonitor);
  const k = Math.max(base.w * view.z / (m?.w || streamW), POINTER_LEAST) / view.z;
  pointerEl.style.transform = 'translate(' + (cursor.x * base.w - shape.hx * k) + 'px,' + (cursor.y * base.h - shape.hy * k) + 'px) scale(' + k + ')';
}
/** { t:'cur', id, png?, hx, hy }: a shape, known by its id from then on; id 0 = hidden. */
export function handleCursor(m) {
  if (typeof m.png === 'string' && m.id && shapes.size < 500) {
    const img = new Image();
    img.src = 'data:image/png;base64,' + m.png;
    shapes.set(m.id, { img, hx: m.hx | 0, hy: m.hy | 0 });
  }
  shape = shapes.get(m.id) || null;
  if (shape) pointerEl.src = shape.img.src;
  // drawn: a window is being dragged there, and Windows has put the pointer into the picture
  wrap.style.cursor = m.drawn === true ? 'none' : shape ? 'url(' + shape.img.src + ') ' + shape.hx + ' ' + shape.hy + ', default' : '';
  if (m.drawn === true) shape = null;
  placePointer();
}
/** { t:'curpos', x, y }: the remote side moved it. */
export function handleCursorPos(m) {
  if (!Number.isFinite(m.x) || !Number.isFinite(m.y) || pendingMove) return;
  cursor.x = m.x; cursor.y = m.y;
  pointerMoved(false);
}

// ---------------------------------------------------------------- input primitives
let rafId = 0, pendingMove = null;
const wheelAcc = { dx: 0, dy: 0 };
const heldButtons = new Set();
const heldKeys = new Set();

// While this much is still waiting to be sent, positions go out only every SLOW_MS: a queue of old ones makes the
// pointer trail behind. Never held back for good: a file upload keeps the buffer full all the time.
const SLOW_BYTES = 4096, SLOW_MS = 100;
let lastFlush = 0;
function scheduleFlush() {
  if (rafId) return;
  rafId = requestAnimationFrame(() => {
    rafId = 0;
    if (buffered() > SLOW_BYTES && now() - lastFlush < SLOW_MS) scheduleFlush(); else flush();
  });
}
function flush() {
  lastFlush = now();
  if (pendingMove) { sendInput({ t: 'mm', x: pendingMove.x, y: pendingMove.y }); pendingMove = null; }
  if (Math.abs(wheelAcc.dx) >= 1 || Math.abs(wheelAcc.dy) >= 1) {
    const dx = Math.trunc(wheelAcc.dx), dy = Math.trunc(wheelAcc.dy);
    wheelAcc.dx -= dx; wheelAcc.dy -= dy;
    sendInput({ t: 'wh', dy, dx });
  }
}
function moveTo(x, y) { if (isViewOnly()) return; cursor.x = x; cursor.y = y; pointerMoved(true); pendingMove = { x, y }; scheduleFlush(); }

/** Zoomed in, the picture follows the pointer so it never leaves the screen (trackpad mode). */
export function follow(v, b, c) {
  const axis = (o, size, screen, at) => {
    const edge = screen * 0.2, pos = o + at * size;
    if (size <= screen) return o;
    return pos < edge ? o + edge - pos : pos > screen - edge ? o + screen - edge - pos : o;
  };
  return { ox: axis(v.ox, b.w * v.z, b.sw, c.x), oy: axis(v.oy, b.h * v.z, b.sh, c.y) };
}
function moveNow(x, y) { if (isViewOnly()) return; cursor.x = x; cursor.y = y; pointerMoved(true); pendingMove = null; sendInput({ t: 'mm', x, y }); }
function wheel(dx, dy) { wheelAcc.dx += dx; wheelAcc.dy += dy; scheduleFlush(); }
// own: a click of its own, not the second one of a double-click. Windows there only sees when they arrive, and after a
// stall of the connection that is all at once.
function buttonDown(b, own = true) { heldButtons.add(b); sendInput({ t: 'md', b, new: own }); }
function buttonUp(b) { heldButtons.delete(b); sendInput({ t: 'mu', b }); }

function releaseAll() {
  clearGestureTimers(); g = null; clearTimeout(tapTimer); tapDown = false; rightNext = false;
  heldButtons.clear(); heldKeys.clear();
  pendingMove = null; wheelAcc.dx = 0; wheelAcc.dy = 0;
}
export function releaseHeld() {
  clearTimeout(tapTimer); tapDown = false;
  if (heldButtons.size) nudge();
  for (const b of Array.from(heldButtons)) { heldButtons.delete(b); sender({ t: 'mu', b }); }
  releaseKeys();
}
function releaseKeys() { for (const k of Array.from(heldKeys)) { heldKeys.delete(k); sender({ t: 'ku', k }); } }
window.addEventListener('blur', releaseHeld);

// sticky modifiers
const MOD_ORDER = ['Control', 'Alt', 'Shift', 'Meta'];
const mods = new Set();
const modButtons = {};
const activeMods = () => MOD_ORDER.filter((m) => mods.has(m));
function clearMods() {
  if (!mods.size) return;
  mods.clear();
  renderMods();
}
function renderMods() {
  for (const k of Object.keys(modButtons)) modButtons[k].setAttribute('aria-pressed', String(mods.has(k)));
  hooks.renderTools();
}
export const heldMods = () => activeMods().map((k) => modButtons[k].textContent).join(' + ');
function pressKey(k) {
  if (isViewOnly()) return;
  if (mods.size) { combo(activeMods().concat([k])); clearMods(); }
  else sendInput({ t: 'key', k });
}
/** A key combination made here: Ctrl+V takes this device's clipboard along, Ctrl+C and Ctrl+X bring theirs back. */
function combo(keys) {
  const k = keys.length === 2 && keys[0] === 'Control' ? keys[1] : '';
  if (k === 'v' && !isViewOnly()) paste();
  else if (sendInput({ t: 'combo', k: keys }) && (k === 'c' || k === 'x')) hooks.copied();
}
function typeText(s) {
  if (!s || isViewOnly()) return;
  if (mods.size && s.length === 1) {
    combo(activeMods().concat([/[A-Za-z]/.test(s) ? s.toLowerCase() : s]));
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
function clickAt(b, x, y, n = 1, own = true) {
  if (isViewOnly()) return;
  cursor.x = x; cursor.y = y; pointerMoved(true); pendingMove = null;
  withMods(() => sendInput({ t: 'click', b, x, y, n, new: own }));
}
function buzz(ms) { try { if (navigator.vibrate) navigator.vibrate(ms); } catch { /* ignore */ } }

// ---------------------------------------------------------------- touch gestures
// Touch mode, one finger: a tap clicks; held for LONG_MS and lifted is a right-click; held for HOLD_MS and moved
// drags. The right-click waits for the lift, so a finger that slips while lifting can't press the left button too.
// Durations come from the events' own times: a busy page delays handlers and timers.
const SLOP = { touch: 14, trackpad: 10 };     // px a finger may move and still be a tap
const HOLD_MS = 300, LONG_MS = 500, TAP_MAX_MS = 500, DBL_MS = 320;
let g = null;
let lastTap = { t: 0, x: 0, y: 0 };
let lastTouchAt = 0;
let longHeld = false;

function setLongHeld(on) { if (on !== longHeld) { longHeld = on; hooks.renderTools(); } }
/** A ring where a finger's click went: glass gives no click of its own. */
function ring(p, right) {
  if (isViewOnly()) return;
  const r = canvas.getBoundingClientRect(), s = stage.getBoundingClientRect(), n = el('i', { class: 'touch' + (right ? ' right' : '') });
  if (!n.animate) return;
  n.style.left = r.left - s.left + p.x * r.width + 'px'; n.style.top = r.top - s.top + p.y * r.height + 'px';
  stage.appendChild(n);
  n.animate(still() ? [{ opacity: 0.9 }, { opacity: 0 }] : [{ opacity: 0.9, transform: 'scale(.3)' }, { opacity: 0, transform: 'none' }], { duration: 320, easing: 'cubic-bezier(.23,1,.32,1)' }).onfinish = () => n.remove();
}
function clearGestureTimers() { if (g) clearTimeout(g.lp); setLongHeld(false); }
// Trackpad: a tap presses at once and lets go only when no finger comes back at once: one that does, and moves, drags with the
// button still down. A click followed by a press would be a double-click, which enlarges the window that was to be moved.
// A phone gets the whole tap at its end instead: a press that waits for its release is long there, or even a long press.
const TAP_HOLD_MS = 180;
let tapDown = false, tapTimer = 0;
function tapUp() {
  clearTimeout(tapTimer);
  if (!tapDown) return;
  tapDown = false;
  if (hostPhone) clickAt(0, cursor.x, cursor.y); else if (heldButtons.has(0)) buttonUp(0);
}
function tapAt(x, y) {
  if (isViewOnly()) return;
  if (mods.size) { clickAt(0, x, y); return; }           // Ctrl+click and the like: all in one
  moveNow(x, y);
  if (!hostPhone) buttonDown(0);
  tapDown = true;
  tapTimer = setTimeout(tapUp, TAP_HOLD_MS);
}
/** By finger a little beside the picture still counts; the black around it is no part of the remote screen, least of all its taskbar. */
const BESIDE = 8;
const onPicture = (x, y) => { const r = canvas.getBoundingClientRect(); return x >= r.left - BESIDE && x <= r.right + BESIDE && y >= r.top - BESIDE && y <= r.bottom + BESIDE; };
function endDrag() { if (g && g.dragging) { g.dragging = false; flush(); buttonUp(0); } }

function startOne(t, tm) {
  if (drawing) {
    g = { kind: 'one', id: t.identifier, stroke: true, lp: 0 };
    startStroke(toNorm(t.clientX, t.clientY));
    return;
  }
  g = {
    kind: 'one', id: t.identifier, sx: t.clientX, sy: t.clientY, lx: t.clientX, ly: t.clientY,
    lt: tm, t0: tm, moved: false, dragging: false, pan: false,
    second: (inputMode === 'touch' ? tm - lastTap.t < DBL_MS : tapDown) && Math.hypot(t.clientX - lastTap.x, t.clientY - lastTap.y) < (inputMode === 'touch' ? 24 : 40),
    beside: inputMode === 'touch' && !onPicture(t.clientX, t.clientY), lp: 0,
  };
  if (tapDown) { if (g.second) clearTimeout(tapTimer); else tapUp(); }
  if (inputMode === 'touch' && !isViewOnly() && !g.beside) g.lp = setTimeout(() => { buzz(15); setLongHeld(true); }, LONG_MS);
}
function startTwo(a, b, tm) {
  const mx = (a.clientX + b.clientX) / 2, my = (a.clientY + b.clientY) / 2;
  const d = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY);
  g = { kind: 'two', ids: [a.identifier, b.identifier], t0: tm, d0: d, ld: d, mx0: mx, my0: my, lmx: mx, lmy: my, moved: false, mode: null };
}
function findTouch(list, id) {
  for (let i = 0; i < list.length; i++) if (list[i].identifier === id) return list[i];
  return null;
}

stage.addEventListener('touchstart', (e) => {
  e.preventDefault();
  if (pointer.byMouse) { pointer.byMouse = false; placePointer(); }
  lastTouchAt = now();
  const n = e.touches.length;
  if (n > 1) tapUp();
  if (n === 1) {
    if (g) { clearGestureTimers(); endDrag(); }
    startOne(e.touches[0], e.timeStamp);
  } else if (n === 2) {
    if (g && g.kind === 'one') { clearGestureTimers(); endDrag(); if (g.stroke) endStroke(); startTwo(e.touches[0], e.touches[1], e.timeStamp); }
    else if (g && g.kind === 'two') g = { kind: 'ignore' };
    else if (!g) startTwo(e.touches[0], e.touches[1], e.timeStamp);
  } else {
    if (g) { clearGestureTimers(); endDrag(); if (g.stroke) endStroke(); }
    g = n === 3 && !drawing ? { kind: 'three', t0: e.timeStamp, at: spot(e.touches), moved: false } : { kind: 'ignore' };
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
    if (Math.hypot(p.x - g.at.x, p.y - g.at.y) > SLOP.touch * 2) g.moved = true;
  }
}, { passive: false });

function moveOne(e) {
  const t = findTouch(e.touches, g.id);
  if (!t) return;
  if (g.stroke) { addPoint(toNorm(t.clientX, t.clientY)); return; }
  const tm = e.timeStamp;
  const dx = t.clientX - g.lx, dy = t.clientY - g.ly;
  const dt = Math.max(1, tm - g.lt);
  g.lx = t.clientX; g.ly = t.clientY; g.lt = tm;

  if (!g.moved && Math.hypot(t.clientX - g.sx, t.clientY - g.sy) > SLOP[inputMode]) {
    g.moved = true;
    clearGestureTimers();
    if (inputMode === 'touch') {
      const swipe = hostPhone && !overflows();           // on a phone's screen a finger swipes: no need to hold first
      if ((swipe || tm - g.t0 >= HOLD_MS) && !isViewOnly() && !g.beside) {
        const p = toNorm(g.sx, g.sy);
        moveNow(p.x, p.y);
        buttonDown(0);
        g.dragging = true;
        if (!swipe) buzz(10);
      } else if (overflows()) g.pan = true;
    } else if (tapDown) {
      tapDown = false;
      if (hostPhone) buttonDown(0);
      g.dragging = true;
    }
  }
  if (!g.moved) return;

  if (inputMode === 'touch') {
    if (g.dragging) { const p = toNorm(t.clientX, t.clientY); moveTo(p.x, p.y); }
    else if (g.pan) panBy(dx, dy);
  } else {
    if (isViewOnly()) { panBy(dx, dy); return; }
    const r = canvas.getBoundingClientRect();
    if (!r.width || !r.height) return;
    const speed = Math.hypot(dx, dy) / dt;
    const gain = 1.5 + Math.min(speed * 1.2, 3);
    moveTo(clamp01(cursor.x + (dx / r.width) * gain), clamp01(cursor.y + (dy / r.height) * gain));
    if (overflows()) { Object.assign(view, follow(view, base, cursor)); clampView(); applyView(); }
  }
}

function moveTwo(e) {
  const a = findTouch(e.touches, g.ids[0]), b = findTouch(e.touches, g.ids[1]);
  if (!a || !b) return;
  const mx = (a.clientX + b.clientX) / 2, my = (a.clientY + b.clientY) / 2;
  const d = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY);
  if (!g.mode) {
    const tm = Math.hypot(mx - g.mx0, my - g.my0), dd = Math.abs(d - g.d0);
    if (tm > SLOP.touch || dd > SLOP.touch) {
      g.moved = true;
      g.mode = dd >= tm ? 'pinch' : 'scroll';
      if (g.mode === 'scroll' && inputMode === 'touch' && onPicture(mx, my)) {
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
  } else if (isViewOnly()) panBy(dmx, dmy);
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
    const cur = g, touch = inputMode === 'touch', long = e.timeStamp - cur.t0 >= TAP_MAX_MS;
    if (cur.stroke) endStroke();
    else if (cur.dragging) endDrag();
    else if (tapDown && (e.type !== 'touchend' || long)) tapUp();
    else if (e.type === 'touchend' && !cur.moved && !cur.beside && (touch || !long || rightNext)) {
      const twice = hostPhone && tapDown;                 // both in one message: a phone breaks off a tap when the next one starts
      if (twice) { clearTimeout(tapTimer); tapDown = false; } else tapUp();
      const right = rightNext || long;
      // the second tap of a double-click lands where the first did: Windows wants both within a few pixels
      const at = cur.second && !right ? lastTap : { x: cur.sx, y: cur.sy };
      const p = touch ? toNorm(at.x, at.y) : { x: cursor.x, y: cursor.y };
      ring(p, right);
      if (right) rightClick(p); else if (touch || cur.second) clickAt(0, p.x, p.y, twice ? 2 : 1, !cur.second); else tapAt(p.x, p.y);
      lastTap = cur.second || right ? { t: 0, x: 0, y: 0 } : { t: e.timeStamp, x: cur.sx, y: cur.sy };
    }
    g = remaining ? { kind: 'ignore' } : null;
  } else if (g.kind === 'two') {
    if (e.type === 'touchend' && !g.moved && !drawing && e.timeStamp - g.t0 < TAP_MAX_MS && (inputMode === 'trackpad' || onPicture(g.lmx, g.lmy))) {
      const p = inputMode === 'trackpad' ? { x: cursor.x, y: cursor.y } : toNorm(g.lmx, g.lmy);
      ring(p, true);
      rightClick(p);
    }
    g = remaining ? { kind: 'ignore' } : null;
  } else if (g.kind === 'three') {
    if (!remaining) {
      if (e.type === 'touchend' && !g.moved && e.timeStamp - g.t0 < TAP_MAX_MS && !isViewOnly()) toggleKeyboard();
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
const sendDraw = (o) => (userViewOnly || !permInput ? false : sender(o));   // a phone that can't be controlled still shows it
export function clearDrawing() { sendDraw({ t: 'draw', clear: true }); }
function sendStroke() {
  strokeTimer = 0;
  if (!stroke || !stroke.pts.length) return;
  const m = { t: 'draw', c: drawColor, p: stroke.pts.splice(0, 64) };
  if (stroke.fresh) { m.new = true; stroke.fresh = false; }
  sendDraw(m);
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

// The next tap is a right click (toolbar button, for people who don't know the gestures). Good for one right-click,
// however it is made, and shown on the picture as long as it waits.
let rightNext = false;
export const isRightNext = () => rightNext;
export const isLongHeld = () => longHeld;
export function setRightNext(on) {
  if (on) setDrawing(false);
  rightNext = !!on;
  hooks.renderTools();
}
function rightClick(p) { clickAt(2, p.x, p.y); if (rightNext) setRightNext(false); }
/** The Cancel button of the notice on the picture. */
export function cancelPending() { clearMods(); setDrawing(false); setRightNext(false); }

const recentTouch = () => now() - lastTouchAt < 800;
const inCanvas = (e) => {
  const r = canvas.getBoundingClientRect();
  return e.clientX >= r.left && e.clientX <= r.right && e.clientY >= r.top && e.clientY <= r.bottom;
};

// On the window: a drag goes on beside the picture, up to its edge.
window.addEventListener('mousemove', (e) => {
  if (recentTouch() || !heldButtons.size && !stroke && !(stage.contains(e.target) && inCanvas(e))) return;
  pointer.byMouse = true;
  const p = toNorm(e.clientX, e.clientY);
  if (drawing) { if (stroke) addPoint(p); return; }
  moveTo(p.x, p.y);
});
let pressedAt = null;
stage.addEventListener('mousedown', (e) => {
  if (recentTouch()) return;
  if (kbdFocused()) e.preventDefault(); else stage.focus({ preventScroll: true });      // the text field stays open while one clicks where to write
  if (!inCanvas(e)) return;
  e.preventDefault();
  let p = toNorm(e.clientX, e.clientY);
  if (drawing) { if (e.button === 0) startStroke(p); return; }
  // the second press of a double-click lands where the first did: in a smaller picture a tiny slip is a big one there
  if ((e.detail === 2 || e.detail === 3) && pressedAt) p = pressedAt;
  pressedAt = p;
  syncMods(e);
  moveNow(p.x, p.y);
  if (e.button > 2 && !sideButtons) { combo(['Alt', e.button === 3 ? 'ArrowLeft' : 'ArrowRight']); return; }
  buttonDown(e.button, e.detail < 2);
});
window.addEventListener('mouseup', (e) => {
  if (recentTouch()) return;
  if (stroke) endStroke();
  if (e.button > 2 && (stage.contains(e.target) || heldButtons.has(e.button))) e.preventDefault();   // or the browser goes back a page itself
  if (heldButtons.has(e.button)) { flush(); buttonUp(e.button); }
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
stage.addEventListener('blur', () => { releaseKeys(); syncKeyCapture(); });   // their release goes elsewhere
/** Ctrl or Shift that was pressed before the picture had the keyboard. */
function syncMods(e) {
  if (isViewOnly()) return;
  for (const [k, on] of [['Control', e.ctrlKey], ['Shift', e.shiftKey]]) if (on && !heldKeys.has(k)) { heldKeys.add(k); sendInput({ t: 'kd', k }); }
}
stage.addEventListener('keydown', (e) => {
  if (e.key === 'Unidentified' || e.key === 'Dead' || e.key === 'Process') return;
  const k = norm(e.key);
  const chord = (e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey;
  if (chord && k === 'v' && !isViewOnly()) {            // the browser hands out this device's clipboard in "paste"
    if (!e.repeat) { clearTimeout(pasteTimer); pasteTimer = setTimeout(() => paste(null), 120); }
    return;
  }
  if (isViewOnly() && e.key === 'Tab') return;            // nothing is sent: Tab goes to the tools
  e.preventDefault();
  if (isViewOnly()) return;
  if (chord && (k === 'c' || k === 'x') && !e.repeat) hooks.copied();
  if (!MOD_ORDER.includes(k)) syncMods(e);
  heldKeys.add(k);
  // ch: the typed character itself (keeps Caps Lock case for hosts that type text, e.g. Android)
  sendInput([...e.key].length === 1 && e.key !== k ? { t: 'kd', k, ch: e.key } : { t: 'kd', k });
});
// Ctrl+V: first bring the remote clipboard up to date, then paste there. Sent as one combination,
// because Ctrl may be up again by the time a file has arrived. data: the paste event's; a Ctrl+V button has none.
let pasteTimer = 0;
async function paste(data) {
  clearTimeout(pasteTimer);
  pasteTimer = 0;
  const my = gen;
  if (await hooks.beforePaste(data) === false || my !== gen) return;
  sendInput({ t: 'combo', k: ['Control', 'v'] });
  for (const m of ['Control', 'Meta']) if (heldKeys.has(m)) sendInput({ t: 'kd', k: m });   // still held here
}
document.addEventListener('paste', (e) => {
  if (!pasteTimer || (document.activeElement !== stage && !kbdFocused())) return;
  e.preventDefault();
  paste(e.clipboardData);
});
stage.addEventListener('keyup', (e) => {
  if (e.key === 'Unidentified' || e.key === 'Dead' || e.key === 'Process') return;
  e.preventDefault();
  const k = norm(e.key);
  if (isViewOnly() && !heldKeys.has(k)) return;
  if (k === 'PrintScreen' && !heldKeys.has(k)) { sendInput({ t: 'key', k }); return; }   // Windows' browsers only report its release
  heldKeys.delete(k);
  sender({ t: 'ku', k });
});

// ---------------------------------------------------------------- soft keyboard
// Many phone keyboards hand out a word again and again while it is being typed, and may correct it at its end. It is typed
// there as it grows: each time what is no longer right is taken back and the rest typed.
let composing = false;
const comp = { sent: '', fixed: 0 };   // the word as it stands there, and how many of its characters must not be taken back
/** What to press and type to turn sent into now: { back: Backspaces, text }. Counted in characters, as Backspace does. */
export function typedDiff(sent, now, fixed = 0) {
  const a = [...sent], b = [...now];
  const same = (i) => { while (i < a.length && i < b.length && a[i] === b[i]) i++; return i; };
  let i = same(0);
  if (i < b.length && i < fixed) i = same(Math.min(fixed, a.length));   // else characters were only deleted, by the user: do the same there
  return { back: a.length - i, text: b.slice(i).join('') };
}
function sendComposed(now) {
  const { back, text } = typedDiff(comp.sent, now, comp.fixed), chord = mods.size > 0, n = [...now].length;
  const fixed = chord ? n : Math.min(comp.fixed, n);     // Ctrl+C is no text that could be taken back
  for (let i = 0; i < back; i++) sendInput({ t: 'key', k: 'Backspace' });
  typeText(text);
  comp.sent = now; comp.fixed = fixed;
}
export function toggleKeyboard() {
  if (document.activeElement === kbd) { kbd.blur(); return false; }
  kbd.value = '';
  kbd.focus({ preventScroll: true });
  return true;
}
kbd.addEventListener('compositionstart', () => { composing = true; comp.sent = ''; comp.fixed = 0; });
kbd.addEventListener('compositionupdate', (e) => { if (composing) sendComposed(e.data || ''); });
kbd.addEventListener('compositionend', (e) => {
  composing = false;
  const s = e.data || kbd.value;
  if (s) sendComposed(s);                                // else it was all deleted, and an update said so
  comp.sent = ''; comp.fixed = 0;
  kbd.value = '';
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
  if (e.key.length === 1 && e.getModifierState?.('AltGraph')) return;         // "@" or "é" with AltGr is text
  const held = [['Control', e.ctrlKey], ['Alt', e.altKey], ['Shift', e.shiftKey], ['Meta', e.metaKey]].filter((m) => m[1]).map((m) => m[0]);
  const k = KBD_KEYS[e.key] || (/^F\d+$/.test(e.key) ? norm(e.key) : '');    // F5 is meant for the other device, not for this page
  if (k) { e.preventDefault(); if (held.length) combo(held.concat([k])); else pressKey(k); return; }
  if (norm(e.key) === 'v' && /^(Control|Meta)$/.test(held.join())) {        // as on the picture: the clipboard comes with "paste"
    if (!e.repeat) { clearTimeout(pasteTimer); pasteTimer = setTimeout(() => paste(null), 120); }
    return;
  }
  if ((e.ctrlKey || e.altKey || e.metaKey) && e.key.length === 1) {
    e.preventDefault();
    combo(held.concat([norm(e.key)]));
  }
});
kbd.addEventListener('blur', () => { composing = false; hooks.keyboard(false); hooks.renderTools(); });
kbd.addEventListener('focus', () => { hooks.keyboard(true); hooks.renderTools(); });

// ---------------------------------------------------------------- quality / monitors
/** A list to pick one from; the current one is marked. items: [key, label, description]. */
export function choiceList(box, items, cur, pick) {
  box.textContent = '';
  for (const [key, label, desc] of items) {
    const text = el('span', { text: label });
    if (desc) text.appendChild(el('small', { text: desc }));
    const b = el('button', { type: 'button', class: 'choice', 'aria-pressed': String(key === cur) }, [text]);
    b.addEventListener('click', () => pick(key));
    box.appendChild(b);
  }
}
export function renderQuality() {
  choiceList($('qualityRow'), Object.keys(QUALITY).map((k) => [k, QUALITY[k].label, QUALITY[k].desc]), ease ? qualityName : presetOf(cfgState), (k) => {
    qualityName = k;
    fullQuality();
    remember('quality', k);
    sendQuality();
    sendFine();
    renderQuality();
  });
  $('fineRow').hidden = !hostFine;
  $('easeNote').hidden = !ease;
}
$('easeUndo').addEventListener('click', () => { fullQuality(); sendQuality(); renderQuality(); hooks.renderTools(); });
export function renderMonitors() {
  choiceList($('monitorRow'), monitors.map((m) => [m.i, 'Monitor ' + (m.i + 1), m.w + ' × ' + m.h + (m.primary ? ', main screen' : '')]), curMonitor,
    showMonitor);
}
function showMonitor(i) { remember('monitor', i); send({ t: 'mon', i }); resetView(); }
/** The next or previous one (d: 1 or -1), round and round. Its number, or 0 when there is only one. */
export function stepMonitor(d) {
  const n = monitors.length, at = (monitors.findIndex((m) => m.i === curMonitor) + d + n) % n;
  if (n < 2) return 0;
  showMonitor(monitors[at].i);
  return at + 1;
}
/** The session's own shortcuts: 'arrowleft', 's', 'f11'... with Ctrl+Alt+Shift held, else ''. */
export const shortcutOf = (e) => (!e.ctrlKey || !e.altKey || !e.shiftKey ? '' : (/^[a-z]$/i.test(e.key) ? e.key : String(e.code || e.key).replace(/^Key/, '')).toLowerCase());
export function requestRefresh() { send({ t: 'refresh' }); }

setInterval(async () => {
  stats.fps = stats.frames;
  const vb = videoOn ? await videoKbs() : 0;
  stats.kbs = Math.round((stats.bytes + vb) / 1024);
  stats.frames = 0; stats.bytes = 0;
  if (presetFor !== null && !document.hidden) hooks.link({ fps: stats.fps, kbs: stats.kbs, w: streamW, h: streamH, ...(linkStats ? await measureLink() : { rtt: 0, loss: -1, behind: false }) });
  hooks.onStatus();
}, 1000);

// ---------------------------------------------------------------- keys panel
function repeatBtn(label, key) {
  const b = keyBtn(label, key, () => !repeated);        // a tap presses on release: a finger that scrolls the keys must not
  let delay = 0, iv = 0, repeated = false;
  const stop = () => { clearTimeout(delay); clearInterval(iv); };
  b.addEventListener('pointerdown', () => {
    stop();
    repeated = false;
    delay = setTimeout(() => { repeated = true; pressKey(key); iv = setInterval(() => pressKey(key), 70); }, 400);
  });
  for (const ev of ['pointerup', 'pointercancel', 'pointerleave']) b.addEventListener(ev, stop);
  b.addEventListener('contextmenu', (e) => e.preventDefault());
  return b;
}
function keyBtn(label, key, when = () => true) {
  const b = el('button', { type: 'button', class: 'btn', text: label });
  b.addEventListener('click', () => { if (when()) pressKey(key); });
  return b;
}
function comboBtn(label, keys) {
  const b = el('button', { type: 'button', class: 'btn', text: label });
  b.addEventListener('click', () => {
    clearMods();
    combo(keys);
  });
  return b;
}
function actionBtn(label, a) {
  const b = el('button', { type: 'button', class: 'btn', text: label });
  b.addEventListener('click', () => sendInput({ t: 'action', a }));
  return b;
}

/** A phone has its own keys, and none of a PC's. */
function renderKeys() {
  $('phoneRow').hidden = !hostPhone;
  for (const id of ['modRow', 'keyRow1', 'keyRow2', 'fnLine', 'shortRow']) $(id).hidden = hostPhone;
  if (hostPhone) { $('fnRow').hidden = true; $('fnToggle').setAttribute('aria-expanded', 'false'); clearMods(); }
}
export function buildKeys() {
  const pr = $('phoneRow');
  for (const [l, k] of [['Back', 'Back'], ['Home', 'Home'], ['Recent apps', 'Recents'], ['Notifications', 'Notifications'], ['Quick settings', 'QuickSettings'], ['Power menu', 'PowerDialog'], ['Enter', 'Enter']]) pr.appendChild(keyBtn(l, k));
  for (const [l, k] of [['Bksp', 'Backspace'], ['←', 'ArrowLeft'], ['→', 'ArrowRight']]) pr.appendChild(repeatBtn(l, k));
  const modRow = $('modRow');
  for (const [label, key] of [['Ctrl', 'Control'], ['Alt', 'Alt'], ['Shift', 'Shift'], ['Win', 'Meta']]) {
    const b = el('button', { type: 'button', class: 'btn', 'aria-pressed': 'false', text: label });
    b.addEventListener('click', () => { if (!mods.delete(key)) mods.add(key); renderMods(); });
    modButtons[key] = b;
    modRow.appendChild(b);
  }
  const r1 = $('keyRow1');
  r1.appendChild(keyBtn('Esc', 'Escape'));
  r1.appendChild(keyBtn('Tab', 'Tab'));
  r1.appendChild(keyBtn('Start', 'Meta'));      // the Win key pressed and let go; "Win" above is held for the next key
  r1.appendChild(keyBtn('Enter', 'Enter'));
  r1.appendChild(repeatBtn('Bksp', 'Backspace'));
  r1.appendChild(repeatBtn('Del', 'Delete'));
  const r2 = $('keyRow2');
  for (const [l, k] of [['←', 'ArrowLeft'], ['↑', 'ArrowUp'], ['↓', 'ArrowDown'], ['→', 'ArrowRight']]) r2.appendChild(repeatBtn(l, k));
  for (const [l, k] of [['Home', 'Home'], ['End', 'End'], ['PgUp', 'PageUp'], ['PgDn', 'PageDown']]) r2.appendChild(keyBtn(l, k));
  const fn = $('fnRow');
  for (let i = 1; i <= 12; i++) fn.appendChild(keyBtn('F' + i, 'F' + i));
  $('fnToggle').addEventListener('click', () => { fn.hidden = !fn.hidden; $('fnToggle').setAttribute('aria-expanded', String(!fn.hidden)); });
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
