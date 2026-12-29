// MyDesk web client (serverless P2P): home screen, connect flow, auth, session orchestration, chat, recording.
// Security: remote/broker-provided strings are only ever written with textContent (see util.el).
import {
  mdpPasswordProof, mdpDecodeJSON, mdpFingerprint,
  KeyChangedError, INNER_JSON, INNER_FRAME, INNER_CHUNK,
} from './mdp.js';
import { connectP2P } from './p2p.js';
import { createPresence } from './presence.js';
import { $, el, LS, clamp, toast, fmtId, timeAgo, saveBlob, setSaver } from './util.js';
import * as book from './book.js';
import * as devicekey from './devicekey.js';
import * as viewer from './viewer.js';
import * as info from './info.js';
import * as files from './files.js';
import * as clip from './clipsync.js';
import { wake } from './wake.js';
import { icon } from './icons.js';
import { detectBridge, visibleTabs, supportCodeOf, permOf } from './hostbridge.js';
import { initHost } from './host.js';

const hasCrypto = !!(globalThis.crypto && globalThis.crypto.subtle);
const SCREENS = ['home', 'connecting', 'auth', 'keywarn', 'app'];
let currentScreen = '';
function show(name) {
  currentScreen = name;
  for (const s of SCREENS) $(s).hidden = s !== name;
  if (name === 'home') { renderHome(); startPresence(); } else presence.stop();
  if (name === 'app') viewer.layout();
}

// ---------------------------------------------------------------- connection state
/** @type {null | {id:string, abort:AbortController|null, channel:any, hello:any, th:Uint8Array, fp:string,
 *   phase:string, perm:{input:boolean,clipboard:boolean,files:boolean}, host:string, ending:boolean}} */
let conn = null;
let attempt = 0;               // bumped to invalidate in-flight connect attempts
let lastId = '';

function clientName() {
  const n = LS.get('name', '').trim() || (host && host.self().name) || '';
  return (n || 'MyDesk web client').slice(0, 64);
}

/** Auth message plus this device's own ID when it has one (desktop/Android app), so the
 *  other side can list us under "Connected to this device". Sent only inside the encrypted channel. */
function authMsg(fields) {
  const me = host ? host.self().id : '';
  return /^[1-9]\d{9}$/.test(me) ? Object.assign({ t: 'auth' }, fields, { from: me }) : Object.assign({ t: 'auth' }, fields);
}

function dropConnection() {
  const c = conn;
  conn = null;
  if (!c) return;
  c.ending = true;
  clearTimeout(c.resumeTimer);
  clearTimeout(c.resumeDeadlineTimer);
  if (c.channel) { c.channel.onclose = () => {}; c.channel.onmessage = () => {}; c.channel.close(); }
  if (c.abort) { try { c.abort.abort(); } catch { /* ignore */ } }
}

function goHome(msg, reconnectId) {
  keyBridge?.setSession?.(false).catch(() => {});
  if (host) host.setImmersive(false);           // also from the sign-in screen after a session that was lost
  if (rotation !== 'auto') setRotation('auto');
  setAppFull(false);
  stopRecording();
  viewer.setVideo(null);                        // an ended stream still counts as playing: the phone's screen would stay on
  attachSound(null);
  adminHide();
  dropConnection();
  awake?.release();
  if (history.state?.session) history.back();   // the entry that kept Back in the session
  viewer.reset();
  files.reset();
  clip.reset();
  closeSheet();
  setBanner('');
  showLine();
  showReconnecting('');
  show('home');
  setHomeMsg(msg || '', reconnectId || '');
}

function setHomeMsg(msg, reconnectId) {
  $('homeMsg').hidden = !msg;
  $('homeMsgTxt').textContent = msg || '';
  const b = $('homeReconnect');
  b.hidden = !reconnectId;
  b.dataset.id = reconnectId || '';
}

function showConnecting(text) {
  $('connectingTxt').textContent = text;
  if (currentScreen !== 'connecting') show('connecting');
}

/**
 * @param {string} id
 * @param {{noTrust?:boolean, notice?:string, ask?:boolean}} [opts] ask: send the request to accept at once; noTrust: skip the trusted-device sign-in (used for the
 *   one automatic retry after not_trusted); notice: message shown above the sign-in form.
 */
async function connectTo(id, opts = {}) {
  if (!hasCrypto) { setHomeMsg('MyDesk needs HTTPS (or localhost).', ''); return; }
  dropConnection();
  const my = ++attempt;
  lastId = id;
  setHomeMsg('', '');
  showConnecting('Finding device…');

  const abort = new AbortController();
  const c = { id, abort, channel: null, hello: null, th: null, fp: '', phase: 'connecting', perm: permOf(null), host: 'the remote device', ending: false, authMode: '', sentDevice: false, deviceId: '', noTrust: !!opts.noTrust };
  conn = c;
  const entry = book.findEntry(id);
  // Bound "Finding device…": short when presence already says offline, else a little under the handshake's own 25 s.
  const wasOffline = online[id] === false;
  let notFound = false;
  const findTimer = setTimeout(() => { notFound = true; abort.abort(); }, wasOffline ? 6000 : 15000);
  try {
    const hs = await connectP2P(id, {
      name: clientName(),
      pinnedPub: entry && entry.pub ? entry.pub : null,
      brokers: book.getBrokers(),
      iceServers: book.getIceServers(),
      signal: abort.signal,
      onStatus: (t) => { if (t !== 'Finding device…') clearTimeout(findTimer); if (my === attempt) showConnecting(t); },
    });
    clearTimeout(findTimer);
    if (my !== attempt) { hs.close(); return; }
    c.abort = null;
    c.channel = hs.channel;
    c.hello = hs.hello;
    c.th = hs.th;
    c.fp = hs.fingerprint;
    c.host = (hs.hello && typeof hs.hello.name === 'string' && hs.hello.name) || c.host;
    c.phase = 'auth';
    viewer.setVideo(hs.video, hs.videoRx, hs.stats); attachSound(hs.audio);
    hs.channel.onmessage = onInner;
    hs.channel.onclose = onChannelClose;
  } catch (e) {
    clearTimeout(findTimer);
    if (my !== attempt) return;
    dropConnection();
    if (e instanceof KeyChangedError) { showKeyWarning(id, e.fingerprint); return; }
    const notFoundMsg = (wasOffline ? fmtId(id) + ' is offline. ' : 'Device not found: ') + 'It may be offline or the ID is wrong.';
    goHome(notFound || (e && e.message === 'Handshake timed out') ? notFoundMsg : e && e.message ? e.message : 'Connection failed.', id);
    return;
  }
  // Trusted device (PROTOCOL_V2 B3b): no form, no Accept. A trusted entry always has a pinned key,
  // and connectP2P already checked the host key against it.
  const au = c.hello.auth || {};
  if (entry && entry.trustedUntil !== null && !book.trustActive(entry.trustedUntil)) book.setTrusted(id, null);   // expired
  else if (!c.noTrust && au.device === true && entry && entry.pub && book.trustActive(entry.trustedUntil)) { trustedAuth(c); return; }
  showAuth(opts.notice || '');
  if (opts.support && au.support) { $('authPw').value = opts.support; $('authForm').requestSubmit(); }
  else if (opts.ask && au.interactive) $('authReq').click();
}

async function trustedAuth(c) {
  c.phase = 'authwait';
  c.authMode = 'device';
  fillAuthHeader(c);
  showConnecting('Connecting as a trusted device…');
  const dp = await devicekey.proof(c.id, c.th, false);     // never create a key here: a new key can't be trusted
  if (conn !== c || c.phase !== 'authwait') return;
  if (!dp) {
    // The key is gone (browser data cleared, or no storage): the host can no longer recognise this device.
    book.setTrusted(c.id, null);
    c.phase = 'auth';
    c.authMode = '';
    showAuth('This device lost its trusted-device key. Sign in again.');
    return;
  }
  c.sentDevice = true;
  c.deviceId = dp.deviceId;
  c.channel.sendJSON(authMsg({ mode: 'device', dpub: dp.dpub, dsig: dp.dsig })).catch(() => { /* reported by onclose */ });
}

/** dpub/dsig for a password or interactive auth when the host accepts device proofs, else {}. */
async function deviceFields(c) {
  const au = c.hello && c.hello.auth || {};
  if (au.device !== true) return {};
  const dp = await devicekey.proof(c.id, c.th, true);
  if (!dp) return {};
  c.sentDevice = true;
  c.deviceId = dp.deviceId;
  return { dpub: dp.dpub, dsig: dp.dsig };
}

$('connectingCancel').addEventListener('click', () => { attempt++; goHome(''); });

// ---------------------------------------------------------------- key changed warning
function showKeyWarning(id, newFp) {
  const entry = book.findEntry(id);
  $('kwNew').textContent = newFp;
  $('kwOld').textContent = '…';
  $('kwOldRow').hidden = !(entry && entry.pub);
  if (entry && entry.pub) mdpFingerprint(entry.pub).then((f) => { $('kwOld').textContent = f; }).catch(() => { $('kwOld').textContent = entry.fp || '?'; });
  $('kwTrust').dataset.id = id;
  show('keywarn');
}
$('kwBack').addEventListener('click', () => goHome(''));
$('kwTrust').addEventListener('click', () => {
  const id = $('kwTrust').dataset.id;
  const ok = confirm(
    'Only trust the new key if you KNOW the device was reinstalled or reset.\n\n' +
    'If you are not sure, someone on the network could be pretending to be this device and could see everything on your screen and everything you type.\n\n' +
    'Compare the new fingerprint with the one shown on the PC. Trust the new key?');
  if (!ok) return;
  book.clearPin(id);                       // also drops the trusted flag: trust belonged to the old key
  devicekey.forget(id);
  connectTo(id);
});

// ---------------------------------------------------------------- authentication
const AUTH_FAIL = {
  wrong_password: 'Wrong password.',
  wrong_code: 'Wrong support code. Ask for the code shown there now.',
  code_required: 'This device now also asks for a two-step code. Try again.',
  rejected: 'The person at the PC declined the request.',
  unavailable: 'The remote device cannot accept connections right now.',
};

/** "for good" / "until 12 Dec 2026, 18:40" for a trustedUntil value (0 = no expiry). */
function fmtTrust(until) {
  if (until === 0) return 'for good';
  try { return 'until ' + new Date(until * 1000).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' }); } catch { return 'until ' + new Date(until * 1000).toLocaleString(); }
}

function authView(state, text) {
  const form = state === 'form';
  const au = conn && conn.hello && conn.hello.auth || {};
  $('authForm').hidden = !form;
  $('pwBox').hidden = !(form && (au.password || au.support));
  const pwName = !au.support ? 'Password' : au.password ? 'Password or support code' : 'Support code';
  $('authPwLbl').textContent = pwName;
  showCodeField();
  $('authReq').hidden = !(form && au.interactive);
  $('orSep').hidden = !(form && (au.password || au.support) && au.interactive);
  // "Remember this device" only when the host allows it and this browser can keep a device key
  const canRemember = !!(form && au.password && au.device === true && au.remember === true && devicekey.available());
  $('rememberRow').hidden = !canRemember;
  $('rememberNote').hidden = !canRemember;
  $('authWait').hidden = state !== 'wait';
  $('authRetry').hidden = state !== 'fail';
  $('authErr').textContent = state === 'fail' || (form && text) ? text : '';
  if (state === 'wait') $('authWaitTxt').textContent = text;
  // the host user sees this device's ID in the request: let the viewer read it out to them
  const devId = state === 'wait' && conn && conn.authMode === 'interactive' ? conn.deviceId : '';
  $('authDev').hidden = !devId;
  $('authDev').textContent = devId ? 'This device appears there as ' + fmtId(devId) : '';
}

/** The two-step code goes with a password; a support code needs none. */
function showCodeField() {
  const au = conn && conn.hello && conn.hello.auth || {};
  $('authCodeLbl').hidden = $('authCode').hidden = !(au.password && au.totp === true) || !!(au.support && supportCodeOf($('authPw').value));
}
$('authPw').addEventListener('input', showCodeField);

/** Fill the auth screen's header (also before a trusted-device sign-in, whose failure lands there). */
function fillAuthHeader(c) {
  $('authHost').textContent = c.hello.name || c.host || 'Remote device';
  $('authId').textContent = 'ID ' + fmtId(c.id);
  $('authFp').textContent = c.fp;
}

function showAuth(notice) {
  const c = conn;
  fillAuthHeader(c);
  $('authPw').value = $('authCode').value = '';
  $('authRemember').checked = false;               // remembering is never the default
  const au = c.hello.auth || {};
  if (!au.password && !au.interactive && !au.support) authView('fail', (notice ? notice + ' ' : '') + 'This device does not accept any sign-in method.');
  else authView('form', notice || '');
  show('auth');
  if (au.password || au.support) setTimeout(() => { try { $('authPw').focus(); } catch { /* ignore */ } }, 50);
}

$('authForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  const c = conn;
  if (!c || c.phase !== 'auth' || $('pwBox').hidden) return;
  const pw = $('authPw').value;
  const au = c.hello.auth;
  const support = au.support ? supportCodeOf(pw) : '';
  if (!pw || (!support && !au.password)) { authView('form', au.password ? 'Enter the password.' : 'Enter the 8-character support code shown on the other device.'); return; }
  const code = $('authCode').hidden ? '' : $('authCode').value.trim();
  if (!code && !$('authCode').hidden) { authView('form', 'Enter the code from your authenticator app.'); $('authCode').focus(); return; }
  const { salt, iter: it } = support ? au.support : au;
  const iter = Number(it);
  // A low iteration count would let an impostor crack the proof offline.
  if (!(iter >= 100000 && iter <= 2000000)) { authView('fail', 'The device sent unsafe password settings. Not sending your password.'); return; }
  if (!confirmFirstContact(c)) return;
  const wantRemember = !support && !$('rememberRow').hidden && $('authRemember').checked;
  c.phase = 'authwait';
  c.authMode = support ? 'support' : 'password';
  authView('wait', 'Verifying…');
  try {
    const proof = await mdpPasswordProof(support || pw, salt, iter, c.th);
    const dev = await deviceFields(c);
    if (conn !== c) return;
    // remember is only meaningful with a device proof (the host stores that key)
    const extra = wantRemember && dev.dpub && au.remember === true ? { remember: true } : {};
    c.channel.sendJSON(authMsg(Object.assign({ mode: c.authMode, proof }, code ? { code } : {}, dev, extra)));
  } catch {
    if (conn === c) { c.phase = 'auth'; authView('form', 'Could not verify the password.'); }
  }
  $('authPw').value = $('authCode').value = '';        // never kept
});

// On the first connection to a device nothing proves the key is genuine yet
// (it came from the network), so the user must compare the fingerprint.
function confirmFirstContact(c) {
  const entry = book.findEntry(c.id);
  if (entry && entry.pub) return true;
  return confirm('First connection to this device.\n\nCheck that MyDesk on the other device shows this fingerprint:\n\n    ' +
    c.fp + '\n\nContinue only if it matches.');
}

$('authReq').addEventListener('click', async () => {
  const c = conn;
  if (!c || c.phase !== 'auth') return;
  if (!confirmFirstContact(c)) return;
  c.phase = 'authwait';
  c.authMode = 'interactive';
  const waitTxt = 'Waiting for someone at ' + (c.hello.name || 'the PC') + ' to accept…';
  authView('wait', waitTxt);
  const dev = await deviceFields(c);
  if (conn !== c || c.phase !== 'authwait') return;
  authView('wait', waitTxt);                       // now with this device's ID
  c.channel.sendJSON(authMsg(Object.assign({ mode: 'interactive' }, dev))).catch(() => { /* reported by onclose */ });
});
$('authCancel').addEventListener('click', () => { attempt++; disconnect(''); });
$('authRetry').addEventListener('click', () => { if (lastId) connectTo(lastId); });

function onAuthMessage(m) {
  const c = conn;
  if (c.phase === 'resumewait') { onResumeAuth(c, m); return; }
  if (m.t === 'auth_ok') {
    c.ticket = ticketOf(m);
    c.perm = permOf(m.perm);
    if (typeof m.host === 'string' && m.host) c.host = m.host; else c.host = c.hello.name || c.host;
    const trusted = trustedOf(m);
    const old = book.findEntry(c.id);
    const patch = {
      alias: old && old.alias ? old.alias : c.host,
      pub: c.hello.pub, fp: c.fp, lastConnected: Date.now(),
    };
    // With a device proof the host tells us whether this key is trusted now (absent = not trusted).
    if (c.sentDevice) patch.trustedUntil = trusted;
    book.upsert(c.id, patch);
    startSession();
    const granted = ['input', 'clipboard', 'files', 'admin'].filter((k) => c.perm[k]).map((k) => ({ input: 'control', clipboard: 'clipboard', files: 'files', admin: 'administrator access' }[k]));
    if (c.authMode === 'device') toast('Connected as a trusted device. ' + (c.perm.input ? 'Allowed: ' + granted.join(', ') : 'View only.'), true);
    else if (trusted !== null && c.sentDevice) toast('Connected. ' + c.host + ' now trusts this device ' + fmtTrust(trusted) + '.', true);
    else toast(c.perm.input ? 'Connected. Allowed: ' + granted.join(', ') : 'Connected in view-only mode', true);
  } else if (m.t === 'auth_fail') {
    const r = m.reason;
    if (r === 'not_trusted') { onNotTrusted(c); return; }
    c.phase = 'authfail';
    let msg = r === 'rejected' ? 'Nobody accepted on ' + (c.host || 'the remote device') + '. The request was declined or not answered in time.' : AUTH_FAIL[r] || 'Authentication failed.';
    if (r === 'wrong_password' && c.hello.auth && c.hello.auth.totp === true) msg = 'Wrong password or code. Each code works only once.';
    if (r === 'locked') {
      const s = Number(m.retry_after) || 0;
      msg = 'Too many failed attempts. Try again' + (s > 0 ? ' in ' + (s >= 120 ? Math.ceil(s / 60) + ' min' : Math.ceil(s) + ' s') : ' later') + '.';
    }
    if (r === 'bad_device') {
      msg = (c.host || 'The remote device') + " rejected this device's identity key. If this keeps happening, remove it from the address book and connect again.";
    }
    authView('fail', msg);
    if (currentScreen !== 'auth') show('auth');
  }
}

/** auth_ok.trusted -> unix s (0 = no expiry) or null. */
function trustedOf(m) {
  return m.trusted && typeof m.trusted === 'object' ? book.parseTrustedUntil(m.trusted.until) : null;
}

// The host no longer trusts this device's key (expired, removed, or trusted devices switched off).
// Forget the flag and reconnect once, straight into the normal sign-in form.
function onNotTrusted(c) {
  book.setTrusted(c.id, null);
  const msg = (c.host || 'The remote device') + ' no longer trusts this device. Sign in again.';
  if (c.authMode === 'device' && !c.noTrust) {
    c.ending = true;                                   // the host closes next; not a drop
    connectTo(c.id, { noTrust: true, notice: msg });
    return;
  }
  c.phase = 'authfail';
  authView('fail', msg);
  if (currentScreen !== 'auth') show('auth');
}

/** In-session {"t":"trusted","until":N}: trust granted (>= 0) or removed (-1) by the host user. */
function onTrustedMessage(m) {
  const c = conn;
  if (m.until === -1) {
    book.setTrusted(c.id, null);
    toast((c.host || 'The remote device') + ' no longer trusts this device', true);
    return;
  }
  const until = book.parseTrustedUntil(m.until);
  if (until === null) return;
  book.setTrusted(c.id, until);
  toast((c.host || 'The remote device') + ' now trusts this device ' + fmtTrust(until), true);
}

// ---------------------------------------------------------------- channel dispatch
function onInner(inner, p) {
  const c = conn;
  if (!c) return;
  if (inner === INNER_JSON) {
    let m;
    try { m = mdpDecodeJSON(p); } catch { return; }
    if (!m || typeof m !== 'object') return;
    if (c.phase === 'session') onSessionMessage(m);
    else if (c.phase === 'authwait' || c.phase === 'auth' || c.phase === 'resumewait') onAuthMessage(m);
  } else if (c.phase !== 'session') {
    return;
  } else if (inner === INNER_FRAME) viewer.handleFrame(p);
  else if (inner === INNER_CHUNK) files.onChunk(p);
}

function onChannelClose(err) {
  const c = conn;
  if (!c || c.ending) return;
  if (c.phase === 'authfail') { c.channel = null; return; }   // keep the failure message on screen
  if (c.phase === 'session') {
    const msg = 'Connection to ' + (c.host || 'the remote device') + ' was lost' + (err && err.message && err.message !== 'Channel closed' ? ' (' + err.message + ')' : '') + '.';
    if (c.restarting) startReconnect(c, msg, true);
    else if (canResume(c)) startReconnect(c, msg);
    else goHome(msg, c.id);
  } else if (c.phase === 'resumewait') {
    // the new connection died before the host answered (or right after resume_failed won the race)
    c.channel = null;
    c.phase = 'reconnecting';
    if (++c.resumeCloses >= 3) giveUpResume(c, '');
    else scheduleResume(c, nextResumeDelay(c));
  } else if (c.phase === 'authwait') {
    // the host closes right after auth_fail; the close can win the race against the sealed auth_fail record
    c.phase = 'authfail';
    c.channel = null;
    authView('fail', c.authMode === 'interactive' ? 'The request was declined or timed out.'
      : c.authMode === 'device' ? 'Could not connect as a trusted device: the device closed the connection.'
        : 'Wrong password, or the device closed the connection.');
    if (currentScreen !== 'auth') show('auth');
  } else if (currentScreen === 'auth' || currentScreen === 'connecting') {
    goHome('The remote device closed the connection.', c.id);
  }
}

// ---------------------------------------------------------------- auto-reconnect (PROTOCOL_V2 B3a)
// After an unexpected drop the session is resumed on a new connection with the
// single-use ticket from the last auth_ok: no password or Accept again. The
// ticket only lives in memory, and the host key must still match the pinned one.
const RESUME_TOTAL_MS = 90000;
const RESUME_DELAYS = [1000, 2000, 4000, 8000];
// A restart (PROTOCOL_P2P "restart"): the host is gone for a few minutes and its resume tickets with it,
// so once it answers again we sign in afresh: a trusted device with its key, others with the form.
const RESTART_TOTAL_MS = 5 * 60000;
const RESTART_FIRST_MS = 20000;   // past the 5 s notice and the shutdown, so we don't reach the old process

function ticketOf(m) {
  return typeof m.resume === 'string' && /^[A-Za-z0-9+/=]{40,64}$/.test(m.resume) ? m.resume : '';
}
function canResume(c) {
  return !!(c.ticket && c.hello && c.hello.auth && c.hello.auth.resume === true);
}
function nextResumeDelay(c) {
  return RESUME_DELAYS[Math.min(c.resumeTry++, RESUME_DELAYS.length - 1)];
}
function showReconnecting(text) {
  $('reconn').hidden = !text;
  if (text) $('reconnTxt').textContent = text;
}

function startReconnect(c, lostMsg, restart = false) {
  c.phase = 'reconnecting';
  c.channel = null;
  adminHide(); renderTools();
  const admin = c.restarting === 'admin';
  c.lostMsg = admin ? (c.host || 'The remote device') + ' did not come back as a service.' : restart ? (c.host || 'The remote device') + ' did not come back after the restart.' : lostMsg;
  c.resumeTry = 0;
  c.resumeCloses = 0;
  if (!restart) { c.lostMsg += info.cause() && ' ' + info.cause(); info.note('lost'); }
  viewer.suspend();
  files.reset();
  showReconnecting(admin ? 'MyDesk on ' + (c.host || 'the remote device') + ' starts again as a service. Reconnecting…' : restart ? (c.host || 'The remote device') + ' is restarting. MyDesk reconnects when it is back; this can take a few minutes.'
    : 'Connection to ' + (c.host || 'the remote device') + ' lost. Reconnecting…');
  armDeadline(c);
  scheduleResume(c, admin ? 6000 : restart ? RESTART_FIRST_MS : 0);
}
function armDeadline(c) {
  clearTimeout(c.resumeDeadlineTimer);
  c.parked = false;
  c.resumeDeadlineTimer = setTimeout(() => {
    if (conn !== c || c.phase === 'session') return;
    if (document.hidden) c.parked = true; else giveUpResume(c, '');   // nobody is looking: rest, and go on when someone does
  }, c.restarting ? RESTART_TOTAL_MS : RESUME_TOTAL_MS);
}

function scheduleResume(c, delay) {
  clearTimeout(c.resumeTimer);
  if (c.parked) return;
  c.resumeTimer = setTimeout(() => { resumeAttempt(c); }, delay);
}

async function resumeAttempt(c) {
  if (conn !== c || c.phase !== 'reconnecting' || c.abort) return;
  const abort = new AbortController();
  c.abort = abort;
  const entry = book.findEntry(c.id);
  let hs;
  try {
    hs = await connectP2P(c.id, {
      name: clientName(),
      pinnedPub: entry && entry.pub ? entry.pub : c.hello.pub, // never accept a different host key
      brokers: book.getBrokers(),
      iceServers: book.getIceServers(),
      signal: abort.signal,
    });
  } catch (e) {
    if (c.abort === abort) c.abort = null;
    if (conn !== c || c.phase !== 'reconnecting') return;
    if (e instanceof KeyChangedError) { goHome(''); showKeyWarning(c.id, e.fingerprint); return; }
    scheduleResume(c, nextResumeDelay(c));
    return;
  }
  if (c.abort === abort) c.abort = null;
  if (conn !== c || c.phase !== 'reconnecting') { hs.close(); return; }
  if (c.restarting) { hs.close(); signInAgain(c); return; }   // back after the restart: no ticket survives it
  if (!(hs.hello && hs.hello.auth && hs.hello.auth.resume === true)) { hs.close(); giveUpResume(c, ''); return; }
  c.channel = hs.channel;
  c.hello = hs.hello;
  c.th = hs.th;
  c.fp = hs.fingerprint;
  c.phase = 'resumewait';
  viewer.setVideo(hs.video, hs.videoRx, hs.stats); attachSound(hs.audio);
  hs.channel.onmessage = onInner;
  hs.channel.onclose = onChannelClose;
  hs.channel.sendJSON(authMsg({ mode: 'resume', ticket: c.ticket })).catch(() => { /* reported by onclose */ });
}

function onResumeAuth(c, m) {
  if (m.t === 'auth_ok') {
    c.ticket = ticketOf(m);
    if (typeof m.host === 'string' && m.host) c.host = m.host;
    const tr = trustedOf(m);
    if (tr !== null) book.setTrusted(c.id, tr);        // a resumed trusted session keeps its device identity
    const p = m.perm && typeof m.perm === 'object' ? m.perm : {};
    resumeSession(p);
  } else if (m.t === 'auth_fail') {
    c.ending = true; // the host closes next; don't treat that as another drop
    const entry = book.findEntry(c.id);
    // The host restarted (its tickets are gone): a trusted device signs in again with its key, no password.
    if (m.reason === 'resume_failed' && entry && entry.pub && book.trustActive(entry.trustedUntil)) { signInAgain(c); return; }
    giveUpResume(c, m.reason === 'resume_failed' ? 'The device needs you to sign in again.' : '');
  }
}

function resumeSession(perm) {
  const c = conn;
  c.phase = 'session';
  c.resumeTry = 0;
  c.resumeCloses = 0;
  clearTimeout(c.resumeTimer);
  clearTimeout(c.resumeDeadlineTimer);
  showReconnecting('');
  viewer.resumed();
  info.resumed();
  clip.resumed();
  bindFiles(c);
  setBanner('');                                 // the host says it again if it still holds
  applyPerm(perm, false);
  if (c.privacy && perm.input) { c.privacy = false; sendJSON({ t: 'privacy', on: true }); }   // the old session took it down with it
  renderStatus();
  toast('Reconnected to ' + (c.host || 'the remote device'), true);
}

// signInAgain replaces a lost session with a fresh connection (trusted device: no form).
// After a switch to service mode nobody is trusted there any more: ask again.
function signInAgain(c) {
  clearTimeout(c.resumeTimer);
  clearTimeout(c.resumeDeadlineTimer);
  showReconnecting('');
  viewer.reset();
  connectTo(c.id, c.restarting === 'admin' ? { noTrust: true, ask: true } : {});
}

function giveUpResume(c, why) {
  if (conn !== c) return;
  goHome(c.lostMsg + ' ' + (why || 'Could not reconnect.'), c.id);
}

$('reconnCancel').addEventListener('click', () => {
  const c = conn;
  if (c && (c.phase === 'reconnecting' || c.phase === 'resumewait')) goHome(c.lostMsg, c.id);
});
window.addEventListener('online', () => {
  const c = conn;
  if (c && c.phase === 'reconnecting' && !c.abort) { c.resumeTry = 0; scheduleResume(c, 0); }
});
// Back from another app or a phone call: try at once, with the full time again. An attempt from before is stuck: phones freeze hidden pages.
let hiddenAt = 0;
document.addEventListener('visibilitychange', () => {
  const c = conn;
  if (document.hidden) { hiddenAt = Date.now(); return; }
  if (!c || (c.phase !== 'reconnecting' && c.phase !== 'resumewait')) return;
  const first = c.restarting && !c.resumeTry && !c.parked;   // still shutting down
  armDeadline(c);
  if (c.phase !== 'reconnecting' || first) return;
  c.resumeTry = 0;
  if (!c.abort) scheduleResume(c, 0); else if (Date.now() - hiddenAt > 5000) c.abort.abort();
});

function sendJSON(o) {
  const c = conn;
  if (!c || !c.channel || c.channel.closed) return false;
  c.channel.sendJSON(o).catch(() => { /* channel failure reported by onclose */ });
  return true;
}

async function disconnect(msg) {
  const c = conn;
  if (c && c.phase === 'session' && c.channel && !c.channel.closed) {
    c.ending = true;
    try { await Promise.race([c.channel.sendJSON({ t: 'bye', reason: 'user' }), new Promise((r) => setTimeout(r, 600))]); } catch { /* ignore */ }
  }
  goHome(msg);
}

// ---------------------------------------------------------------- session
const stageSheet = $('sheet'), fab = $('fab'), statusEl = $('status');
let openPanel = '';
const panelIds = ['input', 'rotate', 'quality', 'monitor', 'keys', 'clip', 'chat', 'files', 'draw', 'power', 'system', 'info'];
let unread = 0;

function startSession() {
  const c = conn;
  c.phase = 'session';
  viewer.reset();
  viewer.setDevice(c.id);
  soundOn = viewer.remembered('sound', LS.get('sound', '1') === '1');
  info.reset();
  clip.reset();
  bindFiles(c);
  $('chatLog').textContent = '';
  unread = 0;
  showPanel('');
  $('clipOut').value = ''; $('clipIn').value = '';
  setBanner('');
  show('app');
  closeSheet();
  applyPerm(c.perm, true);
  renderStatus();
  viewer.focusStage();
  immersive = true;
  if (host) host.setImmersive(true);
  keyBridge?.setSession?.(true, conn.host).catch(() => {});
  keepAwake();
  if (!keyBridge && !history.state?.session) history.pushState({ session: true }, '');   // never in the apps: theirs asks __mydeskBack
}

// The screen of this device stays on during a session (the Android app does that itself).
let awake = null;
async function keepAwake() {
  if (awake || document.hidden || currentScreen !== 'app') return;
  try {
    const l = awake = await navigator.wakeLock.request('screen');
    l.addEventListener('release', () => { if (awake === l) awake = null; });   // the browser takes it back when the page is hidden
    if (currentScreen !== 'app') l.release();
  } catch { /* not here, or the battery is low */ }
}
document.addEventListener('visibilitychange', keepAwake);

// A browser's Back is the toolbar's, as in the Android app. It skips an entry made without a tap since the last one: then it asks.
window.addEventListener('popstate', () => {
  if (keyBridge || currentScreen !== 'app') return;
  history.pushState({ session: true }, '');
  window.__mydeskBack();
});
window.addEventListener('beforeunload', (e) => { if (!keyBridge && currentScreen === 'app' && viewer.coarse()) { e.preventDefault(); e.returnValue = true; } });

function bindFiles(c) {
  files.reset();
  files.bind({
    sendJSON: (o) => sendJSON(o),
    sendChunk: (payload) => { if (c.channel && !c.channel.closed) c.channel.send(INNER_CHUNK, payload).catch(() => {}); },
  });
}

function applyPerm(perm, initial) {
  const c = conn;
  const prev = c.perm;
  c.perm = permOf(perm);
  if (c.perm.admin || !c.perm.input) adminHide();
  viewer.setPermInput(c.perm.input);
  if ((prev.files && !c.perm.files) || (prev.clipboard && !c.perm.clipboard && c.caps?.clipfiles)) files.stopAll('Access was switched off there');   // the host has dropped them all, without a word
  renderBadge();
  if (!c.perm.clipboard && openPanel === 'clip') togglePanel('clip');
  if (!c.perm.files && openPanel === 'files') togglePanel('files');
  if (!initial && c.perm.admin && !prev.admin) toast('You have administrator access now', true);
  else if (!initial && (prev.admin !== c.perm.admin || prev.input !== c.perm.input || prev.clipboard !== c.perm.clipboard || prev.files !== c.perm.files)) {
    toast('Permissions changed by the PC', true);
  }
  renderTools();
}

/** The corner says so when nothing can be controlled, and once what would change that. */
const NO_INPUT = {
  off: 'You can only watch: control is switched off on that phone. It is switched on there under Settings, Accessibility, MyDesk.',
  none: 'You can only watch: that phone has the MyDesk app without phone control.',
};
/** Why nothing can be controlled right now, or ''. */
const whyNot = () => (!conn.perm.input ? (conn.host || 'The other device') + ' lets you watch only.' : NO_INPUT[viewer.getNoInput()]
  || (viewer.isUserViewOnly() ? 'You switched on “View only”. Switch it off to control that device.' : ''));
function toggleViewOnly() {
  if (!conn.perm.input) { toast(whyNot()); return; }
  viewer.setUserViewOnly(!viewer.isUserViewOnly());
  renderBadge();
  renderTools();
}
function renderBadge() {
  const no = conn.perm.input ? viewer.getNoInput() : '';
  $('viewBadge').hidden = !viewer.isViewOnly();
  if (no && no !== conn.noInput) toast(NO_INPUT[no], true);
  conn.noInput = no;
}

// ---------------------------------------------------------------- administrator access
// The host refused something that needs it, or answers our wish for it: its words, and the way to ask.
let adminTimer = 0;
const adminOffered = () => !!(conn?.caps?.admin && conn.perm.input && !conn.perm.admin);
function adminNotice(text, waiting = false) {
  clearTimeout(adminTimer);
  $('adminTxt').textContent = text;
  $('adminAsk').hidden = waiting || !adminOffered();
  $('adminBar').hidden = false;
  if (!waiting) adminTimer = setTimeout(adminHide, 10000);
}
function adminHide() { clearTimeout(adminTimer); $('adminBar').hidden = true; }
function askAdmin() {
  if (!adminOffered()) return;
  if (conn.caps.elevate && !confirm('Ask for administrator access?\n\nMyDesk on ' + conn.host + ' has to become a Windows service for that. The person there says yes to MyDesk and then to Windows. ' +
    'This session then ends, MyDesk connects again by itself, and they accept you once more.')) { viewer.focusStage(); return; }
  if (sendJSON({ t: 'askadmin' })) adminNotice('Waiting for the person at that PC. If a Windows prompt is open there, they have to answer it first.', true);
  viewer.focusStage();   // the button goes: the keyboard belongs to the picture again
}
$('adminAsk').addEventListener('click', askAdmin);
$('adminKey').addEventListener('click', askAdmin);

let lastError = { text: '', at: 0 };
/** The other device's error, not again for every key and mouse move that causes it. */
function hostError(text) {
  if (text === lastError.text && Date.now() - lastError.at < 30000) return;
  lastError = { text, at: Date.now() };
  toast(text);
}

function onSessionMessage(m) {
  switch (m.t) {
    case 'hello': onHello(m); break;
    case 'cur': viewer.handleCursor(m); break;
    case 'curpos': viewer.handleCursorPos(m); break;
    case 'stat': info.onStat(m); break;
    case 'fine': viewer.handleFine(m); break;
    case 'res': viewer.handleMatch(m); break;
    case 'clip': clip.onClip(m); break;
    case 'clipnew': clip.changedThere(m.hidden === true); break;
    case 'sysinfo': renderSystem(m.items); break;
    case 'status': setBanner(typeof m.msg === 'string' ? m.msg : ''); break;
    case 'error':
      if (m.admin === true && typeof m.msg === 'string') { adminNotice(m.msg); break; }
      conn.restarting = false; hostError(typeof m.msg === 'string' ? m.msg : 'Error'); break;   // e.g. the restart failed
    case 'chat': if (typeof m.text === 'string') addChat(m.text.slice(0, 4000), false); break;
    case 'elevating': conn.restarting = 'admin'; adminHide(); break;   // MyDesk there comes back as a service
    case 'perm': if (m.perm && typeof m.perm === 'object') applyPerm(m.perm, false); break;
    case 'privacy':
      if (!!m.on !== !!conn.privacy) toast(m.on ? 'Privacy mode on: the PC\'s screen is black and its keyboard and mouse are blocked' : 'Privacy mode off', true);
      conn.privacy = !!m.on;
      renderTools();
      break;
    case 'trusted': onTrustedMessage(m); break;
    case 'bye': {
      if (conn.restarting) break;   // the host is going down for the restart we asked for
      const why = typeof m.reason === 'string' && m.reason ? ' (' + m.reason.slice(0, 100) + ')' : '';
      const id = conn.id, host = conn.host;
      conn.ending = true;
      goHome((host || 'The remote device') + ' ended the session' + why + '.', id);
      break;
    }
    default: files.onJSON(m); break;
  }
}

function onHello(m) {
  const c = conn;
  c.caps = {
    clipfiles: m.clipfiles === true,   // a Windows PC: without the clipboard right it drops every transfer
    admin: m.admin === true || m.elevate === true, elevate: m.elevate === true, privacy: m.privacy === true, draw: m.draw === true, sysinfo: m.sysinfo === true, switch: m.switch === true, res: m.res === true,
    power: Array.isArray(m.power) ? m.power.filter((k) => k in POWER) : m.restart === true ? ['restart'] : [],
  };
  if (typeof m.host === 'string' && m.host) c.host = m.host;
  clip.setCaps(m);
  onSoundCap(m.audio === true);
  if (Array.isArray(m.macs) && m.macs.length) book.upsert(c.id, { macs: m.macs });   // to wake it later
  viewer.handleHello(m);                 // renders the tools
  if (openPanel === 'power') renderPower();
  renderBadge();
  if (viewer.coarse() && viewer.getMode() === 'trackpad' && !viewer.isViewOnly() && !LS.get('padhint', '')) {
    LS.set('padhint', '1');
    toast('Slide your finger anywhere to move the pointer, tap to click. You can switch to Touch under Input.', true);
  }
  renderStatus();
}

let hostSays = '', noPicture = false;
function setBanner(msg) { hostSays = msg; showBanner(); }
function showBanner() {
  const b = $('banner');
  b.textContent = hostSays || (noPicture ? 'Waiting for the picture…' : '');
  b.hidden = !b.textContent;
}

// ---------------------------------------------------------------- status line
function renderStatus() {
  if (!conn || conn.phase !== 'session') return;
  const s = viewer.getStats();
  if (!openPanel) $('sheetTitle').textContent = conn.host;
  statusEl.textContent = '';
  for (const t of ['ID ' + fmtId(conn.id), s.w + ' × ' + s.h, s.fps + ' fps', s.kbs + ' kB/s', s.video ? 'H.264 video' : 'JPEG frames']) statusEl.appendChild(el('span', { text: t }));
  statusEl.appendChild(el('span', { class: 'enc', text: 'Encrypted end to end, connected directly' }));
}
let keyBridge = null, keyCap = Promise.resolve();   // in order: a late "on" must not win over "off"
viewer.setHooks({
  renderTools: () => { if (conn && conn.phase === 'session') renderTools(); },
  onStatus: () => { if (!stageSheet.hidden) { renderStatus(); renderTools(); } },   // zoom and sound change on their own
  keyCapture: (on) => { keyCap = keyCap.then(() => keyBridge?.setKeyCapture?.(on)).catch(() => {}); },
  beforePaste: (dt) => clip.beforePaste(dt),
  copied: () => clip.copiedThere(),
  waiting: (on) => { noPicture = on; showBanner(); },
  recording: () => !!recorder,
  link: (s) => {
    if (conn?.phase !== 'session') return;
    info.sample(s);
    if (openPanel === 'info') info.render();
    showLine();
  },
});
// The numbers on the picture, for who wants to watch them.
let lineOn = LS.get('infoline', '') === '1';
function showLine() { if (lineOn && conn?.phase === 'session') { info.renderLine($('infoLine')); placeLine(); } else $('infoLine').hidden = true; }
$('fineOn').checked = viewer.isFine();
$('fineOn').addEventListener('change', () => viewer.setFine($('fineOn').checked));
$('infoOn').checked = lineOn;
$('infoOn').addEventListener('change', () => { lineOn = $('infoOn').checked; LS.set('infoline', lineOn ? '1' : ''); showLine(); });
viewer.setSender((o) => conn?.phase === 'session' && sendJSON(o), () => (conn && conn.channel ? conn.channel.bufferedAmount : 0));
clip.bind({ send: (o) => sendJSON(o), perm: () => (conn && conn.phase === 'session' ? conn.perm : {}), host: () => (conn && conn.host) || 'the remote device' });
$('xfers').addEventListener('click', () => { if (document.activeElement === document.body) viewer.focusStage(); });   // its button may be gone, and the keyboard with it
clip.initDrop($('app'), () => { openSheet(); if (openPanel !== 'files') togglePanel('files'); });
$('clipAuto').checked = clip.enabled();
$('clipAuto').addEventListener('change', () => { clip.setEnabled($('clipAuto').checked); renderTools(); });

// ---------------------------------------------------------------- toolbar / sheet
function openSheet() { stageSheet.hidden = false; fab.hidden = true; renderStatus(); renderTools(); viewer.layout(); }
function closeSheet() {
  stageSheet.hidden = true; fab.hidden = false;
  viewer.layout();
  wakeFab();
  if (conn?.phase !== 'session') return;
  renderArmed();
  if (!viewer.kbdFocused()) viewer.focusStage();                // a keyboard that is plugged in types there again
}
// Left alone the round button steps back: it lies over the picture.
let fabTimer = 0;
function wakeFab() {
  fab.classList.remove('idle');
  clearTimeout(fabTimer);
  fabTimer = setTimeout(() => { if (!unread) fab.classList.add('idle'); }, 8000);
}
for (const ev of ['pointerdown', 'keydown']) $('app').addEventListener(ev, wakeFab, true);
$('armedOff').addEventListener('click', () => { viewer.cancelPending(); if (openPanel === 'draw') togglePanel('draw'); });
$('sheetClose').addEventListener('click', closeSheet);
$('sheetClose').appendChild(icon('close'));
$('panelBack').addEventListener('click', () => { if (openPanel) togglePanel(openPanel); });
$('panelBack').appendChild(icon('back'));
$('disconnectBtn').addEventListener('click', () => { if (conn && confirm('Disconnect from ' + conn.host + '?')) disconnect(''); });
stageSheet.addEventListener('mousedown', (e) => {
  const t = e.target;
  if (t.tagName === 'TEXTAREA' || t.tagName === 'INPUT' || t.tagName === 'SELECT') return;
  e.preventDefault();               // keep focus (and the soft keyboard) where it is
});

const PANEL_TITLES = {
  input: 'Input', rotate: 'Rotation', quality: 'Quality', monitor: 'Monitors', keys: 'Keys', clip: 'Clipboard', chat: 'Chat', files: 'Files', draw: 'Draw on their screen', power: 'Power', system: 'System', info: 'Connection',
};
function showPanel(name) {
  openPanel = name;
  for (const p of panelIds) $('p-' + p).hidden = p !== openPanel;
  stageSheet.classList.toggle('has-panel', !!openPanel);
  stageSheet.scrollTop = 0;
  $('sheetTitle').textContent = PANEL_TITLES[openPanel] || (conn && conn.host) || '';
  viewer.layout();
}
function togglePanel(name) {
  showPanel(openPanel === name ? '' : name);
  if (openPanel === 'files' && !files.isLoaded()) files.load('');
  if (openPanel === 'chat') { unread = 0; updateUnread(); scrollChat(); }
  if (openPanel === 'input') renderInput();
  if (openPanel === 'rotate') renderRotation();
  if (openPanel === 'power') renderPower();
  if (openPanel === 'info') info.render();
  if (openPanel === 'system') { renderSystem(null); sendJSON({ t: 'sysinfo' }); }
  renderTools();
}

let immersive = true;            // Android: system bars hidden while a session is open
function fullscreenSupported() {
  const d = document.documentElement;
  return !!(d.requestFullscreen || d.webkitRequestFullscreen);
}
// The Windows app's window fills the screen itself: no frame, no taskbar, and Esc stays with the remote PC.
let appFull = false;
const appWindow = () => !!keyBridge?.setFullscreen;
async function setAppFull(on) {
  if (!appWindow() || on === appFull) return;
  try { await keyBridge.setFullscreen(on); appFull = on; } catch { toast('Fullscreen not available'); }
  if (appFull && conn?.phase !== 'session') { setAppFull(false); return; }   // it ended meanwhile
  if (appFull) toast('Full screen. To leave it: the round button, or Ctrl+Alt+Shift+F11', true);
  renderTools();
}
const isFullscreen = () => appFull || !!(document.fullscreenElement || document.webkitFullscreenElement);
// With Ctrl+Alt+Shift, listed in the Keys panel. Neither the press nor the release goes to the other device.
const step = (d) => { const n = viewer.stepMonitor(d); toast(n ? 'Monitor ' + n : 'That device has only one monitor.', true); };
const SHORTCUTS = {
  f11: toggleFullscreen, i: toggleViewOnly, p: takePicture,
  s: () => { if (!conn.audioCap) toast('That device sends no sound.'); else { toggleSound(); toast(soundOn ? 'Sound on' : 'Sound off', true); } },
  arrowright: () => step(1), arrowdown: () => step(1), arrowleft: () => step(-1), arrowup: () => step(-1),
};
const keptKeys = new Set();
document.addEventListener('keydown', (e) => {
  const run = conn?.phase === 'session' && SHORTCUTS[viewer.shortcutOf(e)];
  if (!run) { keptKeys.delete(e.code); return; }          // its release may have gone to another window
  e.preventDefault(); e.stopPropagation();
  keptKeys.add(e.code);
  if (!e.repeat) run();
}, true);
document.addEventListener('keyup', (e) => { if (keptKeys.delete(e.code)) { e.preventDefault(); e.stopPropagation(); } }, true);
function toggleFullscreen() {
  if (appWindow()) { setAppFull(!appFull); return; }
  const d = document.documentElement;
  const isFs = document.fullscreenElement || document.webkitFullscreenElement;
  try {
    if (isFs) (document.exitFullscreen || document.webkitExitFullscreen).call(document);
    else { (d.requestFullscreen || d.webkitRequestFullscreen).call(d); navigator.keyboard?.lock?.().catch(() => {}); }   // browsers: Win, Alt+Tab go to the remote PC in fullscreen
  } catch { toast('Fullscreen not available'); }
}

const hasTouch = navigator.maxTouchPoints > 0;
const INPUT_MODES = [
  ['touch', 'Touch', 'Tap where you want to click. Hold and lift: right-click. Hold and move: drag.'],
  ['trackpad', 'Trackpad', 'Slide to move the pointer, tap to click. Tap, then slide at once: drag.'],
];
const PHONE_TOUCH = 'Tap and swipe as if you held that phone. Hold and lift: long press.';
function renderInput() { viewer.choiceList($('inputRow'), INPUT_MODES.map((m) => (viewer.isPhone() && m[0] === 'touch' ? [m[0], m[1], PHONE_TOUCH] : m)), viewer.getMode(), (m) => { viewer.setMode(m); renderInput(); renderTools(); }); }

// Rotation of this phone's screen, whatever its own auto-rotate setting says. The Android app does it natively;
// a mobile browser only in fullscreen, and some not at all.
const ROTATIONS = [
  ['auto', 'Automatic', 'As this phone is set up'],
  ['landscape', 'Landscape', 'Always wide'],
  ['portrait', 'Portrait', 'Always upright'],
];
let rotation = 'auto', browserLock = hasTouch && matchMedia('(pointer: coarse)').matches && typeof screen.orientation?.lock === 'function' && fullscreenSupported();
const canRotate = () => !!keyBridge?.setOrientation || browserLock;
async function setRotation(mode) {
  rotation = mode;
  try {
    if (keyBridge?.setOrientation) await keyBridge.setOrientation(mode);
    else if (mode === 'auto') screen.orientation.unlock();
    else {
      const d = document.documentElement;
      if (!(document.fullscreenElement || document.webkitFullscreenElement)) await (d.requestFullscreen || d.webkitRequestFullscreen).call(d);
      await screen.orientation.lock(mode);
    }
  } catch {
    rotation = 'auto';
    browserLock = false;                              // hides the control
    if (document.fullscreenElement) document.exitFullscreen();
    toast('This browser can’t turn the picture. Use the phone’s own rotation setting.');
  }
  renderTools();
}
function renderRotation() { viewer.choiceList($('rotateRow'), ROTATIONS, rotation, (m) => { togglePanel('rotate'); closeSheet(); setRotation(m); }); }

/** What the next tap or key will do, when it isn't the usual thing: shown on the picture. */
function renderArmed() {
  const mods = viewer.heldMods(), long = viewer.isLongHeld(), right = viewer.isPhone() ? 'long press' : 'right-click';
  const draws = viewer.isDrawing() && (stageSheet.hidden || openPanel !== 'draw');   // the open panel says it too
  const text = long ? 'Lift: ' + right + (viewer.isPhone() ? '' : '. Move: drag') : draws ? 'Drawing on their screen' : viewer.isRightNext() ? 'Next tap: ' + right : mods ? mods + ' + your next key or tap' : '';
  $('armed').hidden = !text;
  $('armedOff').hidden = long;
  $('armedOff').textContent = draws ? 'Stop' : 'Cancel';
  if ($('armedTxt').textContent !== text) $('armedTxt').textContent = text;
}

function renderTools() {
  if (!conn || conn.phase !== 'session') { $('armed').hidden = true; return; }
  renderArmed();
  $('adminRow').hidden = !adminOffered();
  const toolsEl = el('div');
  const perm = conn.perm, caps = conn.caps || {};
  let box = null;
  const group = (title) => { box = el('div', { class: 'tgroup', role: 'group', 'aria-label': title }, [el('h3', { text: title })]); toolsEl.appendChild(box); };
  // on: true/false for something that is switched on or off, null for a button that just does something.
  // The second line (sub) is always the current state, never what a tap would change it to.
  // off(): why it can't be used now, or ''. Shown grey, and a tap says why.
  const add = (pic, label, on, fn, { sub = on === null ? '' : on ? 'On' : 'Off', badge = 0, warn = false, off = () => '', offSub = 'Not allowed' } = {}) => {
    const no = !!off();
    if (no) { on = null; sub = offSub; }
    const text = el('span', { text: label });
    if (sub) text.appendChild(el('small', { text: sub }));
    const b = el('button', { type: 'button', class: 'tool' + (warn ? ' warn' : ''), 'data-tool': pic }, [icon(pic), text]);
    if (on !== null) b.setAttribute('aria-pressed', String(!!on));
    if (badge) b.appendChild(el('span', { class: 'bdg', text: String(badge) }));
    if (no) b.setAttribute('aria-disabled', 'true');
    b.addEventListener('click', () => { const why = off(); if (why) toast(why, true); else fn(); });
    box.appendChild(b);
  };
  const panel = (pic, label, name, opts) => add(pic, label, null, () => togglePanel(name), opts);

  const control = { off: whyNot, offSub: perm.input ? viewer.isUserViewOnly() ? 'View only' : 'Not possible' : 'Not allowed' };
  group('Control');
  add('keyboard', 'Keyboard', viewer.kbdFocused(), () => { if (viewer.toggleKeyboard()) closeSheet(); else renderTools(); }, control);
  if (perm.input) {
    panel('keys', 'Keys', 'keys', { sub: viewer.heldMods() && viewer.heldMods() + ' held', ...control });
    if (hasTouch) {
      const touch = viewer.getMode() === 'touch', right = viewer.isRightNext();
      panel(touch ? 'touch' : 'trackpad', 'Input', 'input', { sub: touch ? 'Touch' : 'Trackpad' });
      add('rightclick', viewer.isPhone() ? 'Long press' : 'Right-click', right, () => { viewer.setRightNext(!viewer.isRightNext()); if (viewer.isRightNext()) closeSheet(); }, { sub: right ? 'Next tap' : 'Off', ...control });
    }
    if (caps.draw) add('draw', 'Draw', viewer.isDrawing(), toggleDrawing, { off: () => (viewer.isUserViewOnly() ? whyNot() : ''), offSub: 'View only' });   // a phone that can't be controlled still shows it
  }

  group('Picture');
  if (canRotate()) panel('rotate', 'Rotation', 'rotate', { sub: ROTATIONS.find(([k]) => k === rotation)[1] });
  const mon = viewer.getMonitors();
  if (mon.list.length > 1) panel('monitor', 'Monitor', 'monitor', { sub: (mon.list.findIndex((m) => m.i === mon.cur) + 1) + ' of ' + mon.list.length });
  panel('quality', 'Quality', 'quality', { sub: viewer.qualityLabel() });
  add('zoom', 'Reset zoom', null, () => { viewer.resetView(); renderTools(); }, { sub: 'Now ' + viewer.zoomPercent() + '%' });
  add('refresh', 'Refresh', null, () => { viewer.requestRefresh(); toast('Refreshing', true); });
  if (host && host.hasImmersive()) add('fullscreen', 'Fullscreen', immersive, () => { immersive = !immersive; host.setImmersive(immersive); renderTools(); });
  else if (appWindow() || fullscreenSupported()) add('fullscreen', 'Fullscreen', isFullscreen(), toggleFullscreen);
  if (caps.res && perm.input && (!viewer.coarse() || viewer.isMatched())) add('match', 'Match my window', viewer.isMatched(), () => { viewer.setMatch(!viewer.isMatched()); renderTools(); });   // no PC has a screen of a phone's shape
  if (viewer.isStretched() || viewer.hasBorders()) add('stretch', 'Fill screen', viewer.isStretched(), () => { viewer.setStretch(!viewer.isStretched()); renderTools(); });
  if (perm.input) add('eye', 'View only', viewer.isUserViewOnly(), toggleViewOnly, { warn: true });

  group('Share');
  const refused = (what, ok) => ({ off: () => (conn.perm[ok] ? '' : (conn.host || 'The other device') + ' does not share its ' + what + ' in this session.') });
  panel('clip', 'Clipboard', 'clip', { sub: clip.enabled() ? 'Shared' : 'By hand', ...refused('clipboard', 'clipboard') });
  panel('files', 'Files', 'files', refused('files', 'files'));
  panel('chat', 'Chat', 'chat', { badge: unread });
  if (conn.audioCap) add('sound', 'Sound', soundOn, toggleSound, { sub: soundState() });
  if (recSupported()) add('record', 'Record', !!recorder, toggleRecording, { warn: true });

  group('That device');
  panel('info', 'Connection', 'info', { sub: info.label() });
  if (caps.sysinfo) panel('system', 'System', 'system');
  panel('power', 'Power', 'power', control);
  if (perm.input && caps.privacy) add('privacy', 'Black screen', !!conn.privacy, () => sendJSON({ t: 'privacy', on: !conn.privacy }), { warn: true });
  if (caps.switch && host) add('swap', 'Switch sides', null, switchSides);

  // Replaced only when something changed: a button swapped under a finger or a mouse button loses its click.
  const live = $('tools');
  if (live.innerHTML === toolsEl.innerHTML) return;
  const had = live.contains(document.activeElement) ? document.activeElement.dataset.tool : '';   // keep the keyboard's place
  live.replaceChildren(...toolsEl.childNodes);
  if (had) live.querySelector('[data-tool="' + had + '"]')?.focus();
}
document.addEventListener('fullscreenchange', () => {
  if (!document.fullscreenElement && !keyBridge?.setOrientation) rotation = 'auto';   // the browser drops the lock with it
  renderTools();
});

// ---------------------------------------------------------------- drawing, power, system, switching sides
function toggleDrawing() {
  const on = !viewer.isDrawing();
  viewer.setDrawing(on);
  if (on !== (openPanel === 'draw')) togglePanel('draw'); else renderTools();
}
viewer.DRAW_COLORS.forEach((name, i) => {
  const b = el('button', { type: 'button', class: 'btn swatch c' + i, 'aria-pressed': String(i === 0) }, [el('span', { class: 'sw', 'aria-hidden': 'true' })]);
  b.append(name);
  b.addEventListener('click', () => {
    viewer.setDrawColor(i);
    [...$('drawRow').children].forEach((x, k) => x.setAttribute('aria-pressed', String(k === i)));
  });
  $('drawRow').appendChild(b);
});
$('drawClear').addEventListener('click', () => viewer.clearDrawing());
$('drawDone').addEventListener('click', () => { viewer.setDrawing(false); togglePanel('draw'); });

const POWER = {
  lock: { label: 'Lock', ask: (h) => 'Lock ' + h + '?' },
  signout: { label: 'Sign out', ask: (h) => 'Sign out on ' + h + '? Apps there are closed, so unsaved work is lost.' },
  restart: { label: 'Restart', ask: (h) => 'Restart ' + h + '? Apps there are closed, so unsaved work is lost. MyDesk reconnects when it is back.' },
  shutdown: { label: 'Shut down', ask: (h) => 'Shut down ' + h + '? Unsaved work is lost, and you can’t connect again until someone switches it on or wakes it.' },
};
function renderPower() {
  const row = $('powerRow');
  row.textContent = '';
  for (const kind of ['lock', 'signout', 'restart', 'shutdown']) {
    if (kind !== 'lock' && !conn.caps?.power.includes(kind)) continue;
    const b = el('button', { type: 'button', class: 'btn' + (kind === 'shutdown' ? ' danger' : ''), text: POWER[kind].label });
    b.addEventListener('click', () => {
      const c = conn;
      if (viewer.isViewOnly()) { toast('You are in view-only mode'); return; }
      if (!confirm(POWER[kind].ask(c.host)) || !sendJSON({ t: 'action', a: kind })) return;
      if (kind === 'restart') {                          // the drop that follows is expected
        c.restarting = true;
        setTimeout(() => { if (c.phase === 'session') c.restarting = false; }, 120000);   // it never came
        toast('Restarting ' + c.host + '…', true);
      }
    });
    row.appendChild(b);
  }
  $('powerNote').hidden = conn.caps?.power.length > 0 || viewer.isPhone();
}

function renderSystem(items) {
  const box = $('sysList');
  box.textContent = '';
  const rows = (Array.isArray(items) ? items : [['Reading…', '']]).filter((r) => Array.isArray(r)).slice(0, 40);
  for (const [k, v] of rows) box.appendChild(el('div', null, [el('dt', { text: String(k) }), el('dd', { text: String(v) })]));
}

async function switchSides() {
  const c = conn;
  const off = !host.sharing();
  if (!confirm('Show your own screen to the person at ' + c.host + '?\n\n' + (off ? '“Share this phone” is off, so nobody can see it now. It is turned on when you continue.\n\n' : '') +
    'They can then see and control this device until you end the session. This session closes when they accept.')) return;
  let asked = false;
  try {
    if (off) await host.startSharing();
    const code = await host.supportCode();
    asked = conn === c && sendJSON({ t: 'switch', id: host.self().id, code });
    if (!asked) return;
    sendJSON({ t: 'chat', text: 'I want to show you my screen. Open MyDesk, go to Sessions and choose “See their screen”.' });
    toast(c.host + ' was asked to open your screen', true);
  } catch (e) { toast(e.message); } finally {
    if (off && !asked) host.stopSharing();                      // as it was
  }
}

// ---------------------------------------------------------------- clipboard panel
async function copyToDevice(text) {
  try {
    if (navigator.clipboard && navigator.clipboard.writeText) { await navigator.clipboard.writeText(text); return true; }
  } catch { /* fall through */ }
  const ta = $('clipOut');
  try { ta.focus(); ta.select(); ta.setSelectionRange(0, text.length); return document.execCommand('copy'); } catch { return false; }
}
$('clipGet').addEventListener('click', () => { if (!conn || !conn.perm.clipboard || !clip.ask(true)) toast('Not connected'); });
$('clipCopy').addEventListener('click', async () => {
  const ok = await copyToDevice($('clipOut').value);
  toast(ok ? 'Copied' : 'Copy failed - select the text manually', ok);
});
$('clipSend').addEventListener('click', () => {
  if (!conn || !conn.perm.clipboard) { toast('Clipboard is not permitted'); return; }
  if (sendJSON({ t: 'clipset', text: $('clipIn').value })) toast('Sent to the other clipboard', true); else toast('Not connected');
});
$('clipPaste').addEventListener('click', async () => {
  try { $('clipIn').value = await clip.localText(); } catch { toast('Paste blocked - long-press the box to paste'); }
});

// ---------------------------------------------------------------- chat
function addChat(text, mine) {
  const log = $('chatLog');
  log.appendChild(el('div', { class: 'msg' + (mine ? ' me' : ''), text }));
  while (log.children.length > 200) log.firstChild.remove();
  scrollChat();
  if (!mine && (openPanel !== 'chat' || stageSheet.hidden)) {
    unread++;
    updateUnread();
    toast((conn ? conn.host : 'PC') + ': ' + (text.length > 120 ? text.slice(0, 120) + '…' : text), true);
  }
}
function scrollChat() { const l = $('chatLog'); l.scrollTop = l.scrollHeight; if (openPanel === 'chat') stageSheet.scrollTop = stageSheet.scrollHeight; }
function updateUnread() { $('fabDot').hidden = unread === 0; if (unread) wakeFab(); renderTools(); }
$('chatForm').addEventListener('submit', (e) => {
  e.preventDefault();
  const inp = $('chatIn');
  const text = inp.value.trim().slice(0, 4000);
  if (!text) return;
  if (sendJSON({ t: 'chat', text })) { addChat(text, true); inp.value = ''; } else toast('Not connected');
});

// ---------------------------------------------------------------- sound of the remote device
let soundOn = LS.get('sound', '1') === '1';
const soundEl = $('remoteSound');
function attachSound(track) {
  soundEl.srcObject = track ? new MediaStream([track]) : null;
  if (conn) conn.audioCap = false;                   // a new connection: the host starts silent
}
function onSoundCap(can) {                           // hello comes again after every change of the picture
  const had = conn.audioCap;
  conn.audioCap = can && !!soundEl.srcObject;
  if (conn.audioCap && !had && soundOn) applySound();
}
function applySound() {
  sendJSON({ t: 'audio', on: soundOn });
  if (soundOn) playSound(); else soundEl.pause();
}
function playSound() { soundEl.play().then(renderTools, renderTools); }   // refused: soundState() says so
const soundStuck = () => !!(conn && conn.audioCap) && soundOn && soundEl.paused;
/** What is really heard, not just what is switched on. */
function soundState() {
  if (!soundOn) return 'Off';
  if (soundEl.paused) return 'Tap to start';
  return soundEl.srcObject.getAudioTracks()[0].muted ? 'On, silent' : 'On';   // muted: nothing has arrived yet
}
function toggleSound() {
  if (soundStuck()) { playSound(); return; }
  soundOn = !soundOn;
  viewer.remember('sound', soundOn);
  applySound();
  renderTools();
}
// Browsers want a tap before they play, and a phone call or another app can pause the sound: any tap on the
// picture, or coming back to the app, starts it again.
document.addEventListener('pointerup', (e) => { if (soundStuck() && !stageSheet.contains(e.target)) playSound(); }, true);
document.addEventListener('visibilitychange', () => { if (!document.hidden && soundStuck()) playSound(); });
soundEl.addEventListener('pause', renderTools);

// ---------------------------------------------------------------- recording
let recorder = null, recChunks = [], recMime = '';
function recSupported() { return typeof MediaRecorder !== 'undefined' && typeof viewer.canvas.captureStream === 'function'; }
function pickMime(sound) {   // VP8 first: a phone encodes VP9 so slowly that a recording with sound came out empty
  for (const m of sound ? ['video/webm;codecs=vp8,opus', 'video/webm;codecs=vp9,opus', 'video/webm', 'video/mp4'] : ['video/webm;codecs=vp8', 'video/webm;codecs=vp9', 'video/webm', 'video/mp4']) {
    try { if (MediaRecorder.isTypeSupported(m)) return m; } catch { /* ignore */ }
  }
  return '';
}
function fileName(id, ext) {
  const d = new Date(), p2 = (n) => String(n).padStart(2, '0');
  return 'MyDesk-' + id + '-' + d.getFullYear() + p2(d.getMonth() + 1) + p2(d.getDate()) + '-' + p2(d.getHours()) + p2(d.getMinutes()) + p2(d.getSeconds()) + '.' + ext;
}
function takePicture() {
  const name = fileName(conn.id, 'png');
  viewer.paintVideo();
  viewer.canvas.toBlob((b) => { if (!b) toast('Couldn’t save the picture'); else if (!saveBlob(b, name)) toast('Picture of that screen saved', true); });
}
function toggleRecording() { if (recorder) stopRecording(); else startRecording(); }
function startRecording() {
  if (!conn) return;
  try {
    viewer.paintVideo();
    const stream = viewer.canvas.captureStream(15);
    const sound = conn.audioCap && soundOn ? soundEl.srcObject.getAudioTracks()[0] : null;
    if (sound) stream.addTrack(sound.clone());
    recMime = pickMime(!!sound);
    const rec = new MediaRecorder(stream, recMime ? { mimeType: recMime, videoBitsPerSecond: 4000000 } : { videoBitsPerSecond: 4000000 });
    const id = conn.id;
    const chunks = [];
    rec.ondataavailable = (ev) => { if (ev.data && ev.data.size) chunks.push(ev.data); };
    rec.onstop = () => {
      stream.getTracks().forEach((t) => t.stop());
      if (!chunks.length) { toast('Nothing was recorded'); return; }
      const type = rec.mimeType || recMime || 'video/webm';
      const ext = type.startsWith('video/mp4') ? 'mp4' : 'webm';
      if (!saveBlob(new Blob(chunks, { type }), fileName(id, ext))) toast('Recording saved', true);
    };
    rec.start(1000);
    recorder = rec;
    $('recBadge').hidden = false;
    toast('Recording started', true);
  } catch {
    recorder = null;
    toast('Recording is not supported in this browser');
  }
  renderTools();
}
function stopRecording() {
  const r = recorder;
  recorder = null;
  $('recBadge').hidden = true;
  if (r && r.state !== 'inactive') { try { r.stop(); } catch { /* ignore */ } }
  if (conn && conn.phase === 'session') renderTools();
}

// ---------------------------------------------------------------- draggable floating button
/** Lets the user drag node over the picture; its place is remembered under key. m(): the least distance to the edges.
 *  Returns the function that puts it there again after its own size changed. */
function movable(node, key, pos, m, onClick) {   // pos: 0..1 of the room it can move in, so it keeps its place when the phone turns or the keyboard opens
  try { const p = JSON.parse(LS.get(key, 'null')); if (p && p.x >= 0 && p.x <= 1 && p.y >= 0 && p.y <= 1) pos = p; } catch { /* ignore */ }
  const room = () => {
    const a = $('app');
    return { w: Math.max(1, (a.clientWidth || window.innerWidth) - (node.offsetWidth || 48) - 2 * m()), h: Math.max(1, (a.clientHeight || window.innerHeight) - (node.offsetHeight || 48) - 2 * m()) };
  };
  const place = () => {
    const r = room();
    node.style.left = m() + pos.x * r.w + 'px';
    node.style.top = m() + pos.y * r.h + 'px';
  };
  let sx = 0, sy = 0, from = pos, dragging = false, pid = -1;
  node.addEventListener('pointerdown', (e) => {
    pid = e.pointerId; dragging = false;
    sx = e.clientX; sy = e.clientY; from = pos;
    try { node.setPointerCapture(pid); } catch { /* ignore */ }
    e.preventDefault();
  });
  node.addEventListener('pointermove', (e) => {
    if (e.pointerId !== pid) return;
    const dx = e.clientX - sx, dy = e.clientY - sy, r = room();
    if (!dragging && Math.hypot(dx, dy) > 6) dragging = true;
    if (dragging) { pos = { x: clamp(from.x + dx / r.w, 0, 1), y: clamp(from.y + dy / r.h, 0, 1) }; place(); }
  });
  const up = (e) => {
    if (e.pointerId !== pid) return;
    pid = -1;
    if (dragging) LS.set(key, JSON.stringify(pos));
  };
  node.addEventListener('pointerup', up);
  node.addEventListener('pointercancel', up);
  // On click, not on pointerup: the click that follows would land on whatever tool the opened toolbar puts under
  // the finger, and switch it (right-click, view only, sound...) without the user knowing.
  node.addEventListener('click', () => { if (!dragging) onClick?.(); dragging = false; });
  window.addEventListener('resize', place);
  window.visualViewport?.addEventListener('resize', place);
  place();
  return place;
}
movable(fab, 'fab', { x: 1, y: 0.45 }, () => 28, openSheet);   // 28: out of the edge-swipe (back gesture) zone on phones
const placeLine = movable($('infoLine'), 'infopos', { x: 0, y: 1 }, () => 8 + viewer.getCorner());

// ---------------------------------------------------------------- home screen
const idInput = $('remoteId');
let online = {};

function parseId(v) { return String(v).replace(/\D/g, '').slice(0, 10); }
idInput.addEventListener('input', () => { idInput.value = fmtId(parseId(idInput.value)); $('homeErr').textContent = ''; });

$('connectForm').addEventListener('submit', (e) => {
  e.preventDefault();
  const id = parseId(idInput.value);
  if (!/^[1-9]\d{9}$/.test(id)) { $('homeErr').textContent = 'Enter the 10-digit device ID.'; return; }
  connectTo(id);
});
$('homeReconnect').addEventListener('click', () => { const id = $('homeReconnect').dataset.id; if (id) connectTo(id); });

function renderHome() {
  // groups first, by name; devices without one at the end
  const entries = book.getBook().sort((a, b) => !a.group - !b.group || a.group.localeCompare(b.group) || (a.alias || a.id).localeCompare(b.alias || b.id));
  const grouped = entries.some((e) => e.group);
  let group = null;
  $('bookExport').hidden = entries.length === 0;
  const list = $('bookList');
  list.textContent = '';
  $('bookEmpty').hidden = entries.length > 0;
  for (const e of entries) {
    if (grouped && e.group !== group) { group = e.group; list.appendChild(el('h3', { class: 'bgroup', text: group || 'No group' })); }
    const main = deviceButton(e);
    const ren = el('button', { type: 'button', class: 'bact', text: 'Edit', 'aria-label': 'Edit ' + (e.alias || fmtId(e.id)) });
    ren.addEventListener('click', () => editDevice(e));
    const del = el('button', { type: 'button', class: 'bact del', text: 'Remove' });
    del.addEventListener('click', () => {
      if (confirm('Remove ' + (e.alias || fmtId(e.id)) + ' from the address book? Its saved key and this device\'s trusted-device key for it are forgotten too.')) {
        book.removeEntry(e.id);
        devicekey.forget(e.id);
        viewer.forgetDevice(e.id);
        renderHome();
      }
    });
    const row = [main, ...wakeButton(e), ren, del];
    list.appendChild(el('div', { class: 'brow' }, row));
  }
  // home: what is online first, then the last used
  const rec = book.recent(100).sort((a, b) => !!online[b.id] - !!online[a.id]).slice(0, 8);
  $('recentEmpty').hidden = rec.length > 0;
  const row = $('recentRow');
  row.textContent = '';
  for (const e of rec) row.appendChild(el('div', { class: 'brow' }, [deviceButton(e), ...wakeButton(e)]));
}

/** One line of the device register: name, ID, last use, and whether it answers now. */
function deviceButton(e) {
  const trusted = book.trustActive(e.trustedUntil);
  const nameLine = el('span', { class: 'bline' }, [el('span', { class: 'bname', text: e.alias || fmtId(e.id) })]);
  if (trusted) nameLine.appendChild(el('span', { class: 'tbadge', text: 'Trusted', title: 'Connects without approval ' + fmtTrust(e.trustedUntil) }));
  const sub = el('span', { class: 'bsub' }, [el('span', { text: fmtId(e.id) }), el('span', { text: e.lastConnected ? 'Used ' + timeAgo(e.lastConnected) : 'Never connected' })]);
  const on = online[e.id];
  const state = el('span', { class: 'bstate' + (on ? ' on' : ''), text: on ? 'Online' : on === false ? 'Offline' : '' });
  const main = el('button', { type: 'button', class: 'bmain' }, [el('span', { class: 'bmeta' }, [nameLine, sub]), state]);
  main.addEventListener('click', () => connectTo(e.id));
  return main;
}

/** The Wake button of an offline device whose network address is known, else nothing. */
function wakeButton(e) {
  if (online[e.id] || !e.macs.length) return [];
  const w = el('button', { type: 'button', class: 'bact', text: waking.has(e.id) ? 'Waking…' : 'Wake', 'aria-label': 'Wake ' + (e.alias || fmtId(e.id)) });
  w.disabled = waking.has(e.id);
  w.addEventListener('click', () => wakeDevice(e));
  return [w];
}

const waking = new Set();
async function wakeDevice(e) {
  const name = e.alias || fmtId(e.id);
  waking.add(e.id);
  renderHome();
  try {
    const by = await wake(e, { online, local: host && host.wake, name: clientName() });
    toast(by.length ? 'Wake-up signal sent to ' + name + ' by ' + by.join(', ') + '. It can take a minute to come online.' : 'No device could send the wake-up signal to ' + name + '.', by.length > 0);
  } catch (err) { toast(err.message); }
  waking.delete(e.id);
  if (currentScreen === 'home') renderHome();
}

function editDevice(e) {
  const d = $('devEdit');
  d.dataset.id = e.id;
  $('devName').value = e.alias;
  $('devGroup').value = e.group;
  $('devGroups').textContent = '';
  for (const g of new Set(book.getBook().map((x) => x.group).filter(Boolean))) $('devGroups').appendChild(el('option', { value: g }));
  d.showModal();
}
$('devEditCancel').addEventListener('click', () => $('devEdit').close());
$('devEditForm').addEventListener('submit', (ev) => {
  ev.preventDefault();
  book.upsert($('devEdit').dataset.id, { alias: $('devName').value.trim().slice(0, 64), group: book.cleanGroup($('devGroup').value) });
  $('devEdit').close();
  renderHome();
});
$('bookExport').addEventListener('click', () => saveBlob(new Blob([book.exportBook()], { type: 'application/json' }), 'MyDesk address book.json'));
$('bookImport').addEventListener('click', () => $('bookFile').click());
$('bookFile').addEventListener('change', async () => {
  const f = $('bookFile').files[0];
  $('bookFile').value = '';
  if (!f) return;
  try {
    if (f.size > 2 << 20) throw new Error('This file is too large for an address book.');
    const n = book.importBook(await f.text());
    renderHome();
    startPresence();
    toast(n === 0 ? 'Every device in that file was already here' : n + (n === 1 ? ' device' : ' devices') + ' added', true);
  } catch (e) { toast(e.message); }
});

function renderIncoming() {
  const hist = host ? host.history() : [];
  $('inSec').hidden = hist.length === 0;
  const list = $('inList');
  list.textContent = '';
  for (const h of hist) {
    const sub = [h.id ? fmtId(h.id) : 'Web browser', h.ts ? timeAgo(h.ts * 1000) : '', h.viewOnly ? 'View only' : '', h.mode === 'trusted' ? 'Trusted device' : ''].filter(Boolean);
    const meta = el('span', { class: 'bmeta' }, [el('span', { class: 'bname', text: h.name }), el('span', { class: 'bsub' }, sub.map((t) => el('span', { text: t })))]);
    const main = el('button', { type: 'button', class: 'bmain', title: h.id ? 'Connect to ' + h.name : 'Browsers have no ID to connect back to' }, [meta]);
    if (h.id) main.addEventListener('click', () => { setTab('home'); connectTo(h.id); });
    else main.disabled = true;
    const row = [main];
    if (h.id && !book.findEntry(h.id)) {
      const save = el('button', { type: 'button', class: 'bact', text: 'Save' });
      save.addEventListener('click', () => { book.upsert(h.id, { alias: h.name }); renderHome(); toast('Saved to the address book', true); });
      row.push(save);
    }
    list.appendChild(el('div', { class: 'brow' }, row));
  }
}
$('inClear').addEventListener('click', () => {
  if (host && confirm('Clear the list of devices that connected to this device?')) host.clearHistory();
});
let incomingSig = '';

const presence = createPresence({
  getBrokers: () => book.getBrokers(),
  onUpdate: (o) => { online = o; if (currentScreen === 'home') renderHome(); },
});
function startPresence() { presence.start(book.getBook().map((e) => e.id)); }
document.addEventListener('visibilitychange', () => {
  if (document.hidden) presence.stop();
  else if (currentScreen === 'home') startPresence();
});

// ---------------------------------------------------------------- navigation (sidebar / bottom tabs)
let host = null;                 // host controller when a HostBridge exists
let currentTab = 'home';
const TAB_IDS = ['home', 'sessions', 'book', 'settings'];

function setTab(name) {
  if (!visibleTabs(!!host).includes(name)) name = 'home';
  if (name !== currentTab) setHomeMsg('', '');            // an old "session ended" notice is stale once you move on
  currentTab = name;
  for (const t of TAB_IDS) $('v-' + t).hidden = t !== name;
  for (const b of document.querySelectorAll('.tab')) {
    if (b.dataset.tab === name) b.setAttribute('aria-current', 'page'); else b.removeAttribute('aria-current');
  }
  if (name === 'settings') loadSettings();
  if (name === 'book') { renderHome(); renderIncoming(); }
  if (host) host.setTab(name);
  const main = document.querySelector('.main');
  if (main) main.scrollTop = 0;
}
for (const b of document.querySelectorAll('.tab')) b.addEventListener('click', () => setTab(b.dataset.tab));

// ---------------------------------------------------------------- settings (app-level: name, brokers, STUN, TURN)
function loadSettings() {
  $('setName').value = LS.get('name', '');
  $('setBrokers').value = book.getBrokersText();
  $('setStun').value = book.getStunText();
  $('setTurn').value = book.getTurnText();
  $('setErr').textContent = '';
}
$('setReset').addEventListener('click', () => {
  book.resetNetwork();
  $('setBrokers').value = book.getBrokersText();
  $('setStun').value = book.getStunText();
  $('setTurn').value = '';
  $('setErr').textContent = '';
});
$('setSave').addEventListener('click', () => {
  const err = book.saveNetwork({ brokersText: $('setBrokers').value, stunText: $('setStun').value, turnText: $('setTurn').value });
  if (err) { $('setErr').textContent = err; return; }
  const n = $('setName').value.trim().slice(0, 64);
  if (n) LS.set('name', n); else LS.del('name');
  online = {};
  presence.stop();
  if (currentScreen === 'home') startPresence();
  toast('Settings saved', true);
});

// ---------------------------------------------------------------- deep link + init
function handleHash() {
  const m = /(?:^#|&)connect=([1-9]\d{9})(?:&|$)/.exec(location.hash);
  if (!m) return;
  try { history.replaceState(null, '', location.pathname + location.search); } catch { /* ignore */ }
  idInput.value = fmtId(m[1]);
  if (currentScreen === 'home') { setTab('home'); connectTo(m[1]); }
}

/** Called by the Android shell on Back. Returns true when the app handled it (so it must not go to the background). */
window.__mydeskBack = () => {
  const modal = document.querySelector('#reqModal:not([hidden])');
  if (modal) return true;                                     // request prompt: answer it explicitly
  const dialog = document.querySelector('dialog[open]');
  if (dialog) { dialog.close(); return true; }
  if (currentScreen === 'app') {
    if (openPanel) { togglePanel(openPanel); return true; }
    if (!stageSheet.hidden) { closeSheet(); return true; }
    if (viewer.kbdFocused()) { viewer.toggleKeyboard(); return true; }
    openSheet();                                              // Back during a session opens the toolbar (Disconnect is there)
    return true;
  }
  if (currentScreen === 'connecting' || currentScreen === 'auth') { attempt++; disconnect(''); return true; }
  if (currentScreen === 'keywarn') { goHome(''); return true; }
  if (currentTab !== 'home') { setTab('home'); return true; }
  return false;
};

files.initUI();
viewer.buildKeys();
if (!hasCrypto) {
  $('cryptoWarn').hidden = false;
  $('connectBtn').disabled = true;
}
show('home');
setTab('home');
handleHash();
window.addEventListener('hashchange', handleHash);

// Host panels only exist when the page runs inside the Windows/Android app (HostBridge present).
detectBridge().then((bridge) => {
  if (!bridge) { $('v-home').classList.add('solo'); return; }
  keyBridge = bridge;
  clip.setNative(bridge.clip);
  setSaver(bridge.saveFile, bridge.openFile);
  if (bridge.corners) viewer.setCorners(bridge.corners);
  const sessionsTab = document.querySelector('.tab[data-tab="sessions"]');
  host = initHost(bridge, {
    onUnread: () => {},
    onSwitch: (id, code) => connectTo(id, { support: code }),
    isSessionsTabOpen: () => currentTab === 'sessions' && currentScreen === 'home',
    onState: (vm) => {
      const sig = vm.history.map((h) => h.id + '~' + h.name + '~' + h.ts).join('|');
      if (sig !== incomingSig) { incomingSig = sig; if (currentTab === 'book') renderIncoming(); }
    },
  });
  sessionsTab.hidden = false;
  $('v-home').classList.remove('solo');
  setTab(currentTab);
}).catch(() => { $('v-home').classList.add('solo'); });

if ('serviceWorker' in navigator) {
  window.addEventListener('load', () => { navigator.serviceWorker.register('sw.js').catch(() => { /* ignore */ }); });
}
