// MyDesk web client (serverless P2P): home screen, connect flow, auth, session orchestration, chat, recording.
// Security: remote/broker-provided strings are only ever written with textContent (see util.el).
import {
  mdpPasswordProof, mdpDecodeJSON, mdpFingerprint,
  KeyChangedError, INNER_JSON, INNER_FRAME, INNER_CHUNK,
} from './mdp.js';
import { connectP2P, ERR_DIRECT } from './p2p.js';
import { createPresence } from './presence.js';
import { $, el, LS, clamp, toast, clearToasts, ask, closeAsk, copyText, glide, slideMark, arrive, calm, fmtId, timeAgo, saveBlob, setSaver, whole } from './util.js';
import * as book from './book.js';
import * as devicekey from './devicekey.js';
import * as viewer from './viewer.js';
import * as info from './info.js';
import * as files from './files.js';
import * as clip from './clipsync.js';
import { wake } from './wake.js';
import { icon } from './icons.js';
import { scene, words, traits } from './place.js';
import * as stage from './stage.js';
import { detectBridge, visibleTabs, supportCodeOf, permOf } from './hostbridge.js';
import { initHost } from './host.js';

const hasCrypto = !!(globalThis.crypto && globalThis.crypto.subtle);
const SCREENS = { home: 'home', connecting: 'auth', auth: 'auth', keywarn: 'keywarn', app: 'app' };   // finding a device and signing in are one card
let currentScreen = '';
const page = document.querySelector('meta[name=viewport]'), pageView = page.content;
function show(name) {
  currentScreen = name;
  page.content = pageView + (name === 'app' ? ', maximum-scale=1, user-scalable=no' : '');      // two fingers zoom the page, in a session the remote picture
  for (const id of ['auth', 'keywarn', 'app']) $(id).hidden = id !== SCREENS[name];
  const home = $('home');
  home.inert = name !== 'home';
  if (name === 'home') { home.hidden = false; moveMark(); enterHome(); return; }
  presence.stop();
  if (name === 'keywarn' || name === 'app') home.hidden = true;     // else it goes when the view of the device stands over it
  if (name === 'app') viewer.layout();
}

// ---------------------------------------------------------------- connection state
/** @type {null | {id:string, abort:AbortController|null, channel:any, hello:any, th:Uint8Array, fp:string,
 *   phase:string, perm:{input:boolean,clipboard:boolean,files:boolean}, host:string, ending:boolean}} */
let conn = null;
let attempt = 0;               // bumped to invalidate in-flight connect attempts
let lastId = '';

function clientName() {
  const n = (host ? host.self().name : LS.get('name', '').trim()) || '';       // an app has one name, for both directions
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

/** msg: "What happened\n\nWhat to do". */
function goHome(msg, reconnectId) {
  keyBridge?.setSession?.(false).catch(() => {});
  if (host) host.setImmersive(false);           // also from the sign-in screen after a session that was lost
  if (rotation !== 'auto') setRotation('auto');
  setAppFull(false);
  stopRecording();
  viewer.setVideo(null);                        // an ended stream still counts as playing: the phone's screen would stay on
  attachSound(null);
  const left = conn ? conn.id : lastId, ran = currentScreen === 'app' && !msg;
  adminHide();
  dropConnection();
  awake?.release();
  if (history.state?.session) history.back();   // the entry that kept Back in the session
  clearTimeout(liftTimer);
  clearToasts();
  closeAsk();
  viewer.reset();
  files.reset();
  clip.reset();
  closeSheet();
  setBanner('');
  showLine();
  showReconnecting('');
  setHomeMsg(msg || '', reconnectId || '');
  show('home');
  stage.back(viewOf(left), ran && book.findEntry(left)?.fp);
}

function setHomeMsg(msg, reconnectId) {
  const [title, ...more] = (msg || '').split('\n\n');
  $('homeMsg').hidden = !msg;
  $('homeMsgTitle').textContent = title;
  $('homeMsgTxt').textContent = more.join(' ');
  const b = $('homeReconnect');
  b.hidden = !reconnectId;
  b.dataset.id = reconnectId || '';
}
$('homeMsgClose').addEventListener('click', () => setHomeMsg('', ''));

/** The name the user knows a device by. */
const nameOf = (id) => book.findEntry(id)?.alias || fmtId(id);
const STEPS = { 'Finding device…': (n) => 'Looking for ' + n, 'Connecting directly…': () => 'Connecting', 'Securing…': () => 'Connecting' };
const STEP_AT = { 'Finding device…': 0, 'Connecting directly…': 1, 'Securing…': 2 };
/** The sun travels from this device to the other one, a stretch for each step that is done. */
let way = 0;
function travel(n, bad = false) {
  way = n;
  $('route').style.setProperty('--at', n);
  $('route').classList.toggle('bad', bad);
  [...$('steps').children].forEach((li, i) => { li.className = i < n ? 'done' : i > n ? '' : bad ? 'bad' : 'now'; });
}
function routePics(fp, opts) {
  const mine = host && host.self().fp;
  if (mine) $('routeMe').innerHTML = scene(mine, 64, 64); else $('routeMe').replaceChildren(icon('monitor'));
  $('routeThem').innerHTML = scene(fp, 64, 64, opts);
}
function showConnecting(text) {
  travel(STEP_AT[text] ?? 3);
  authView('work', STEPS[text] ? STEPS[text](book.findEntry(lastId)?.alias || 'this device') : text);
  if (currentScreen !== 'connecting') show('connecting');
}

/**
 * @param {string} id
 * @param {{noTrust?:boolean, notice?:string, ask?:boolean}} [opts] ask: send the request to accept at once; noTrust: skip the
 *   trusted-device sign-in (used for the one automatic retry after not_trusted); notice: message shown at the sign-in form.
 */
async function connectTo(id, opts = {}) {
  if (!hasCrypto) return;                       // the page says why
  dropConnection();
  const my = ++attempt;
  lastId = id;
  setHomeMsg('', '');
  const entry = book.findEntry(id);
  $('authHost').textContent = nameOf(id);
  $('authId').textContent = entry?.alias ? fmtId(id) : '';
  $('authSame').hidden = true;
  showConnecting('Finding device…');
  routePics(entry?.fp, { night: stateOf(id) !== 'on', moon: stateOf(id) === 'off' });
  if (!stage.isUp()) stage.open(entry?.fp, stateOf(id) !== 'on', viewOf(id), () => { if (currentScreen !== 'home') $('home').hidden = true; });

  const abort = new AbortController();
  const c = { id, abort, channel: null, hello: null, th: null, fp: '', phase: 'connecting', perm: permOf(null), host: 'the other device', ending: false, authMode: '', sentDevice: false, deviceId: '', noTrust: !!opts.noTrust };
  conn = c;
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
    stage.reveal(c.fp);
    routePics(c.fp);
    viewer.setVideo(hs.video, hs.videoRx, hs.stats); attachSound(hs.audio);
    hs.channel.onmessage = onInner;
    hs.channel.onclose = onChannelClose;
  } catch (e) {
    clearTimeout(findTimer);
    if (my !== attempt) return;
    dropConnection();
    if (e instanceof KeyChangedError) { showKeyWarning(id, e.fingerprint); return; }
    goHome(notFound || (e && e.message === 'Handshake timed out') ? notFoundMsg(id, wasOffline) : whyNot(id, e), id);
    return;
  }
  // Trusted device (PROTOCOL_V2 B3b): no form, no Accept. A trusted entry always has a pinned key,
  // and connectP2P already checked the host key against it.
  const au = c.hello.auth || {};
  if (entry && entry.trustedUntil !== null && !book.trustActive(entry.trustedUntil)) book.setTrusted(id, null);   // expired
  else if (!c.noTrust && au.device === true && entry && entry.pub && book.trustActive(entry.trustedUntil)) { trustedAuth(c); return; }
  c.support = opts.support && au.support ? opts.support : '';
  c.ask = !!opts.ask && !!au.interactive;
  showAuth(opts.notice || '');
}

const notFoundMsg = (id, off) => nameOf(id) + (off ? ' is offline' : ' did not answer') + '\n\n' + (book.findEntry(id) ? (off ? 'It is switched off, asleep or without internet. Someone there can check that MyDesk is open.' : 'It did not answer in time. Try again, or ask someone there to close MyDesk and open it again.')
  : 'It may be switched off, asleep or without internet. Compare the ID with the one on its screen: ' + fmtId(id) + '.');
function whyNot(id, e) {
  const m = e?.message || '';
  if (m === ERR_DIRECT) return nameOf(id) + ' can’t be reached from this network\n\nThe two networks don’t let the devices talk to each other directly. Try another one, for example your phone’s hotspot. If you have a TURN server, enter it in Settings: Connecting to others, Network servers.';
  return 'No connection to ' + nameOf(id) + '\n\n' + (m || 'Try again in a moment.');
}

async function trustedAuth(c) {
  c.phase = 'authwait';
  c.authMode = 'device';
  fillAuthHeader(c);
  showConnecting('Signing in');
  const dp = await devicekey.proof(c.id, c.th, false);     // never create a key here: a new key can't be trusted
  if (conn !== c || c.phase !== 'authwait') return;
  if (!dp) {
    // The key is gone (browser data cleared, or no storage): the host can no longer recognise this device.
    book.setTrusted(c.id, null);
    c.phase = 'auth';
    c.authMode = '';
    showAuth('This device has lost its key for getting in without the password. Sign in once more.');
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

// ---------------------------------------------------------------- key changed warning
function showKeyWarning(id, newFp) {
  const entry = book.findEntry(id);
  const side = (at, fp) => { $('kw' + at).textContent = fp; $('kw' + at + 'Words').textContent = sentence(words(fp)); $('kw' + at + 'Pic').innerHTML = scene(fp, 320, 200); };
  const both = (old) => { side('Old', old); $('kwAlike').hidden = !old || JSON.stringify(traits(old)) !== JSON.stringify(traits(newFp)); };
  $('kwTitle').textContent = 'This is not the ' + nameOf(id) + ' you know';
  side('New', newFp);
  both(entry?.fp || '');
  $('kwOldRow').hidden = !(entry && entry.pub);
  if (entry && entry.pub) mdpFingerprint(entry.pub).then(both).catch(() => { /* the stored one stays */ });
  $('kwTrust').dataset.id = id;
  stage.clear();
  show('keywarn');
  $('kwBack').focus();
}
const sentence = (t) => t && t[0].toUpperCase() + t.slice(1) + '.';
$('kwBack').addEventListener('click', () => goHome(''));
$('kwTrust').addEventListener('click', async () => {
  const id = $('kwTrust').dataset.id;
  const ok = await ask('Trust the new key?\n\n' +
    'Do this only if you know that MyDesk was installed anew there. If you are not sure, someone could be answering in its place, and would see everything you do and type.\n\n' +
    'Ask the person there to press Fingerprint on their MyDesk Home screen and read it to you. It must be: ' + $('kwNew').textContent, 'Trust the new key', true);
  if (!ok || currentScreen !== 'keywarn') return;
  book.clearPin(id);                       // also drops the trusted flag: trust belonged to the old key
  devicekey.forget(id);
  connectTo(id);
});

// ---------------------------------------------------------------- authentication
const AUTH_FAIL = {
  wrong_password: 'That is not the password.',
  wrong_code: 'That is not the support code. Ask for the one shown there now.',
  code_required: 'This device now also asks for a two-step code.',
  unavailable: 'It can’t let anyone in right now.',
};

/** "for good" / "until 12 Dec 2026, 18:40" for a trustedUntil value (0 = no expiry). */
function fmtTrust(until) {
  if (until === 0) return 'for good';
  try { return 'until ' + new Date(until * 1000).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' }); } catch { return 'until ' + new Date(until * 1000).toLocaleString(); }
}

/** The card has one thing to do at a time. work: finding it, first: compare the fingerprint, form, wait: for the other side, fail. */
function authView(state, text) {
  const form = state === 'form';
  const au = conn && conn.hello && conn.hello.auth || {};
  $('connectingTxt').textContent = state === 'work' ? text : '';
  $('steps').hidden = state !== 'work' && state !== 'fail';
  if (state !== 'work') travel(state === 'fail' ? way : state === 'first' ? 2 : 3, state === 'fail');
  $('firstBox').hidden = state !== 'first';
  $('authForm').hidden = !form;
  $('pwBox').hidden = !(form && (au.password || au.support));
  $('authPwLbl').textContent = !au.support ? 'Password' : au.password ? 'Password or support code' : 'Support code';
  showCodeField();
  $('authReq').hidden = !(form && au.interactive);
  // "Remember this device" only when the host allows it and this browser can keep a device key
  const canRemember = !!(form && au.password && au.device === true && au.remember === true && devicekey.available());
  $('rememberRow').hidden = !canRemember;
  $('rememberNote').hidden = !canRemember;
  $('authWait').hidden = state !== 'wait';
  $('authFail').hidden = state !== 'fail';
  $('authFailTxt').textContent = state === 'fail' ? text : '';
  $('authErr').textContent = form ? text : '';
  $('authPw').classList.toggle('wrong', form && !!text);
  if (state === 'wait') $('authWaitTxt').textContent = text;
  if (state === 'fail') stage.rest();
  // the host user sees this device's ID in the request: let the viewer read it out to them
  const devId = state === 'wait' && conn && conn.authMode === 'interactive' ? conn.deviceId : '';
  $('authDev').hidden = !devId;
  $('authDev').textContent = devId ? 'They see you as ' + clientName() + ', ' + whole('ID ' + fmtId(devId)) + '.' : '';
  // the button that was pressed is gone: the keyboard goes on from here (Cancel stays one step away, a second Enter must not press it)
  if (state !== 'first' && !document.activeElement?.offsetParent) $({ wait: 'authWait', fail: 'authRetry', form: 'authReq' }[state])?.focus({ preventScroll: true });
}

/** The two-step code goes with a password; a support code needs none. */
function showCodeField() {
  const au = conn && conn.hello && conn.hello.auth || {};
  $('authCodeLbl').hidden = $('authCode').hidden = !(au.password && au.totp === true) || !!(au.support && supportCodeOf($('authPw').value));
}
$('authPw').addEventListener('input', showCodeField);

/** Fill the card's header (also before a trusted-device sign-in, whose failure lands there). */
function fillAuthHeader(c) {
  const entry = book.findEntry(c.id);
  $('authHost').textContent = entry?.alias || c.hello.name || c.host;
  $('authId').textContent = fmtId(c.id);
  $('authSame').hidden = !isMatched(c);
  $('authSame').textContent = known(entry) ? 'Same device as last time.' : 'New device. You compared its fingerprint.';
  $('authFp').textContent = c.fp;
  $('authWords').textContent = 'Their view should be ' + words(c.fp) + '. The view alone is not enough: the fingerprint must be the same. An older MyDesk shows only the fingerprint.';
}

function showAuth(notice) {
  const c = conn;
  fillAuthHeader(c);
  $('authPw').value = $('authCode').value = '';
  $('authRemember').checked = false;               // remembering is never the default
  show('auth');
  if (!isMatched(c)) { authView('first'); $('authFp').focus({ preventScroll: true }); return; }   // not the button: an Enter too many must not say "It matches"
  showForm(notice);
}
function showForm(notice) {
  const c = conn, au = c.hello.auth || {};
  if (!au.password && !au.interactive && !au.support) { authView('fail', (notice ? notice + ' ' : '') + 'This device lets nobody in: it takes neither requests nor a password.'); return; }
  authView('form', notice || '');
  if (c.ask) { c.ask = false; $('authReq').click(); return; }
  if (c.support) { $('authPw').value = c.support; c.support = ''; $('authForm').requestSubmit(); return; }
  if (au.password || au.support) { try { $('authPw').focus({ preventScroll: true }); } catch { /* ignore */ } }
}
// On the first connection to a device nothing proves the key is genuine yet (it came from the network),
// so the user must compare the fingerprint before anything is sent.
let matched = '';
/** This device has been in there with this key. A key out of an address book file was compared by nobody here. */
const known = (e) => !!e?.pub && e.lastConnected > 0;
const isMatched = (c) => known(book.findEntry(c.id)) || matched === c.id + c.fp;
$('firstOk').addEventListener('click', () => { const c = conn; if (!c || c.phase !== 'auth') return; matched = c.id + c.fp; showForm(''); });

$('authForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  const c = conn;
  if (!c || c.phase !== 'auth' || $('pwBox').hidden || !isMatched(c)) return;
  const pw = $('authPw').value;
  const au = c.hello.auth;
  const support = au.support ? supportCodeOf(pw) : '';
  if (!pw || (!support && !au.password)) { authView('form', au.password ? 'Enter the password.' : 'Enter the 8-character support code shown on the other device.'); return; }
  const code = $('authCode').hidden ? '' : $('authCode').value.trim();
  if (!code && !$('authCode').hidden) { authView('form', 'Enter the code from your authenticator app.'); $('authCode').focus(); return; }
  const { salt, iter: it } = support ? au.support : au;
  const iter = Number(it);
  // A low iteration count would let an impostor crack the proof offline.
  if (!(iter >= 100000 && iter <= 2000000)) { authView('fail', 'This device asks for the password in an unsafe way, so MyDesk did not send it.'); return; }
  const wantRemember = !support && !$('rememberRow').hidden && $('authRemember').checked;
  c.phase = 'authwait';
  c.authMode = support ? 'support' : 'password';
  authView('wait', 'Checking');
  try {
    const proof = await mdpPasswordProof(support || pw, salt, iter, c.th);
    const dev = await deviceFields(c);
    if (conn !== c || c.phase !== 'authwait') return;            // the connection ended meanwhile, the card says so
    // remember is only meaningful with a device proof (the host stores that key)
    const extra = wantRemember && dev.dpub && au.remember === true ? { remember: true } : {};
    c.channel.sendJSON(authMsg(Object.assign({ mode: c.authMode, proof }, code ? { code } : {}, dev, extra)));
  } catch {
    if (conn === c && c.phase === 'authwait') { c.phase = 'auth'; authView('form', 'The password could not be checked. Try again.'); }
  } finally {
    $('authPw').value = $('authCode').value = '';      // never kept
  }
});

$('authReq').addEventListener('click', async () => {
  const c = conn;
  if (!c || c.phase !== 'auth' || !isMatched(c)) return;
  c.phase = 'authwait';
  c.authMode = 'interactive';
  const waitTxt = 'Waiting for someone at ' + (c.hello.name || 'the other device') + ' to accept';
  authView('wait', waitTxt);
  const dev = await deviceFields(c);
  if (conn !== c || c.phase !== 'authwait') return;
  authView('wait', waitTxt);                       // now with this device's ID
  c.channel.sendJSON(authMsg(Object.assign({ mode: 'interactive' }, dev))).catch(() => { /* reported by onclose */ });
});
$('authCancel').addEventListener('click', () => { attempt++; disconnect(''); });
$('authRetry').addEventListener('click', () => { if (lastId) connectTo(lastId); });

let renamed = null;            // a device whose name in the address book may be out of date: asked once, after the session
async function askRenamed() {
  const r = renamed;
  renamed = null;
  if (r && await ask(r.was + ' calls itself ' + r.name + ' now\n\nUse the new name in your address book too?', 'Use new name')) { book.upsert(r.id, { alias: r.name }); renderHome(); }
}

function onAuthMessage(m) {
  const c = conn;
  if (c.phase === 'resumewait') { onResumeAuth(c, m); return; }
  if (m.t === 'auth_ok') {
    if (c.phase !== 'authwait' || !isMatched(c)) return;       // nobody asked: a device must not let us in past the comparison
    c.ticket = ticketOf(m);
    c.perm = permOf(m.perm);
    if (typeof m.host === 'string' && m.host) c.host = m.host; else c.host = c.hello.name || c.host;
    const trusted = trustedOf(m);
    const old = book.findEntry(c.id);
    const patch = {
      alias: book.aliasFor(old, c.host), host: c.host,
      pub: c.hello.pub, fp: c.fp, lastConnected: Date.now(),
    };
    // With a device proof the host tells us whether this key is trusted now (absent = not trusted).
    if (c.sentDevice) patch.trustedUntil = trusted;
    if (book.unsureName(old, c.host)) renamed = { id: c.id, was: old.alias, name: c.host };
    book.upsert(c.id, patch);
    startSession();
    const granted = ['input', 'clipboard', 'files', 'admin'].filter((k) => c.perm[k]).map((k) => ({ input: 'control', clipboard: 'clipboard', files: 'files', admin: 'administrator access' }[k]));
    if (c.authMode !== 'device' && trusted !== null && c.sentDevice) toast(c.host + ' lets this device in without asking, ' + fmtTrust(trusted), true);
    else if (!['input', 'clipboard', 'files'].every((k) => c.perm[k])) toast(c.perm.input ? 'You may use: ' + granted.join(', ') : 'You can watch, not control', true);
  } else if (m.t === 'auth_fail') {
    const r = m.reason;
    if (r === 'not_trusted') { onNotTrusted(c); return; }
    let msg = r === 'rejected' ? 'Nobody accepted at ' + (c.host || 'the other device') + '. They said no, or did not answer in time.' : AUTH_FAIL[r] || 'Signing in did not work.';
    if (r === 'wrong_password' && c.hello.auth && c.hello.auth.totp === true) msg = 'The password or the code is not right. Each code works only once.';
    if (r === 'wrong_password' || r === 'wrong_code' || r === 'code_required') {   // the host hangs up now: knock again, so that the form is ready for the next try
      c.ending = true;
      connectTo(c.id, { noTrust: c.noTrust, notice: msg });
      return;
    }
    c.phase = 'authfail';
    if (r === 'locked') {
      const s = Number(m.retry_after) || 0;
      msg = 'Too many wrong tries. This device can sign in again' + (s > 0 ? ' in ' + (s >= 120 ? Math.ceil(s / 60) + ' min' : Math.ceil(s) + ' s') : ' later') + '.';
    }
    if (r === 'bad_device') {
      msg = (c.host || 'The other device') + ' does not accept the key of this device. If it happens again, remove it from the address book and connect anew.';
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
  const msg = (c.host || 'The other device') + ' no longer trusts this device. Sign in again.';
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
    toast((c.host || 'The other device') + ' no longer trusts this device', true);
    return;
  }
  const until = book.parseTrustedUntil(m.until);
  if (until === null) return;
  book.setTrusted(c.id, until);
  toast((c.host || 'The other device') + ' now trusts this device ' + fmtTrust(until), true);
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
    const msg = 'The connection to ' + (c.host || 'the other device') + ' was lost\n\n' + (err && err.message && err.message !== 'Channel closed' ? err.message + '.' : '');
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
    authView('fail', c.authMode === 'interactive' ? 'They said no, or did not answer in time.'
      : c.authMode === 'device' ? 'It hung up instead of letting this device in.'
        : 'The password is not right, or the other device hung up.');
    if (currentScreen !== 'auth') show('auth');
  } else if (currentScreen === 'auth' || currentScreen === 'connecting') {
    goHome(nameOf(c.id) + ' hung up\n\nTry again, or ask someone there to look at MyDesk.', c.id);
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
  $('padHint').classList.toggle('away', !!text);      // nothing to steer now
  $('reconn').hidden = !text;
  if (text) $('reconnTxt').textContent = text;
}

function startReconnect(c, lostMsg, restart = false) {
  c.phase = 'reconnecting';
  c.channel = null;
  adminHide(); renderTools();
  const admin = c.restarting === 'admin', name = (c.host || 'The other device');
  c.lostMsg = admin ? name + ' did not come back as a service\n\n' : restart ? name + ' did not come back after the restart\n\n' : lostMsg;
  c.resumeTry = 0;
  c.resumeCloses = 0;
  if (!restart) { c.lostMsg += info.cause() && ' ' + info.cause(); info.note('lost'); }
  viewer.suspend();
  files.reset();
  showReconnecting(admin ? 'MyDesk on ' + name + ' starts again as a service. This session comes back by itself.'
    : restart ? name + ' is restarting. MyDesk connects again when it is back. That can take a few minutes.'
      : 'The connection to ' + name + ' is lost. Trying again');
  renderWho();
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
  renderWho();
  toast('Connected to ' + (c.host || 'the other device') + ' again', true);
}

// signInAgain replaces a lost session with a fresh connection (trusted device: no form).
// After a switch to service mode nobody is trusted there any more: ask again.
function signInAgain(c) {
  clearTimeout(c.resumeTimer);
  clearTimeout(c.resumeDeadlineTimer);
  closeAsk();                                    // a question about the old session
  showReconnecting('');
  viewer.reset();
  connectTo(c.id, c.restarting === 'admin' ? { noTrust: true, ask: true } : {});
}

function giveUpResume(c, why) {
  if (conn !== c) return;
  goHome(c.lostMsg + ' ' + (why || 'MyDesk tried for a while without success.'), c.id);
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
let unread = 0, liftTimer = 0;

function startSession() {
  const c = conn;
  c.phase = 'session';
  c.since = Date.now();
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
  liftTimer = setTimeout(stage.lift, 1200);      // the picture may take longer: the session is usable before
  closeSheet();
  renderWho();
  applyPerm(c.perm, true);
  renderStatus();
  viewer.focusStage();
  welcome(c);
  immersive = true;
  if (host) host.setImmersive(true, true);
  keyBridge?.setSession?.(true, conn.host).catch(() => {});
  keepAwake();
  if (!keyBridge && !history.state?.session) history.pushState({ session: true }, '');   // never in the apps: theirs asks __mydeskBack
}

/** It worked: said once, large, and then it goes into the status in the bar. */
let helloTimer = 0;
function welcome(c) {
  const box = $('hello');
  $('helloWho').textContent = 'Connected to ' + nameOf(c.id);
  $('helloHow').textContent = (viewer.isViewOnly() ? 'You can watch. ' : 'You see and control it. ') + 'Encrypted from end to end.';
  box.hidden = false;
  clearTimeout(helloTimer);
  helloTimer = setTimeout(() => {
    const a = box.getBoundingClientRect(), b = $('barWho').getBoundingClientRect();
    if (calm() || !box.animate || !b.width) { box.hidden = true; return; }
    box.animate({ transform: ['translateX(-50%)', `translate(calc(-50% + ${b.left + b.width / 2 - a.left - a.width / 2}px), ${b.top + b.height / 2 - a.top - a.height / 2}px) scale(.4)`], opacity: [1, 0] }, { duration: 340, easing: 'cubic-bezier(.32,.72,0,1)' }).onfinish = () => { box.hidden = true; };
  }, 2800);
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
    toast('What you may use there has changed', true);
  }
  renderTools();
}

/** The bar says so when nothing can be controlled, and once what would change that. */
const NO_INPUT = {
  off: 'You can only watch: control is switched off on that phone. It is switched on there under Settings, Accessibility, MyDesk.',
  none: 'You can only watch: that phone has the MyDesk app without phone control.',
};
/** Why nothing can be controlled right now, or ''. */
const noControl = () => (!conn.perm.input ? (conn.host || 'The other device') + ' lets you watch only.' : NO_INPUT[viewer.getNoInput()]
  || (viewer.isUserViewOnly() ? 'You switched on “View only”. Switch it off to control that device.' : ''));
function toggleViewOnly() {
  if (!conn.perm.input) { toast(noControl()); return; }
  viewer.setUserViewOnly(!viewer.isUserViewOnly());
  renderBadge();
  viewer.layout();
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
async function askAdmin() {
  if (!adminOffered()) return;
  if (conn.caps.elevate && !await ask('Ask for administrator access?\n\nMyDesk on ' + conn.host + ' has to become a Windows service for that. The person there says yes to MyDesk and then to Windows. ' +
    'This session then ends, MyDesk connects again by itself, and they accept you once more.', 'Ask them')) { viewer.focusStage(); return; }
  if (adminOffered() && sendJSON({ t: 'askadmin' })) adminNotice('Waiting for the person at that PC. If a Windows prompt is open there, they have to answer it first.', true);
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
      if (!!m.on !== !!conn.privacy) toast(m.on ? 'Their screen is black now, and their keyboard and mouse are blocked' : 'Their screen, keyboard and mouse work again', true);
      conn.privacy = !!m.on;
      renderTools();
      break;
    case 'trusted': onTrustedMessage(m); break;
    case 'bye': {
      if (conn.restarting) break;   // the host is going down for the restart we asked for
      const why = typeof m.reason === 'string' && m.reason ? ' (' + m.reason.slice(0, 100) + ')' : '';
      const id = conn.id, host = conn.host;
      conn.ending = true;
      goHome((host || 'The other device') + ' ended the session' + why, id);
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
  if (viewer.coarse() && !c.hinted) {              // how the pad works, in the first three sessions
    c.hinted = true;
    const n = Number(LS.get('padhint', '')) || 0;
    $('padHint').hidden = n >= 3;
    if (n < 3) LS.set('padhint', n + 1);
  }
  renderWho();
  renderStatus();
}

let hostSays = '', noPicture = false;
function setBanner(msg) { hostSays = msg; showBanner(); }
function showBanner() {
  const b = $('banner');
  b.textContent = hostSays || (noPicture ? 'Waiting for the picture' : '');
  b.hidden = !b.textContent;
}

// ---------------------------------------------------------------- status line
function renderStatus() {
  if (!conn || conn.phase !== 'session') return;
  const s = viewer.getStats();
  statusEl.textContent = [whole('ID ' + fmtId(conn.id)), s.w + ' × ' + s.h, s.fps + ' fps', s.kbs + ' kB/s', s.video ? 'H.264 video' : 'JPEG frames'].join(', ') + '. Encrypted end to end, connected directly.' + (conn.noInput ? ' ' + NO_INPUT[conn.noInput] : '');
}
/** Who this is and how the connection does. */
function renderWho() {
  if (!conn) return;
  const up = conn.phase === 'session', name = nameOf(conn.id), word = up ? info.label() : 'Connection lost';
  $('barName').textContent = name;
  $('barWord').textContent = $('connWord').textContent = word;
  const s = Math.max(0, Math.round((Date.now() - (conn.since || Date.now())) / 1000)), two = (n) => String(n).padStart(2, '0'), ms = up ? info.delay() : '';
  const time = (s >= 3600 ? Math.floor(s / 3600) + ':' + two(Math.floor(s / 60) % 60) : Math.floor(s / 60)) + ':' + two(s % 60);
  $('barMs').textContent = ms;
  $('barTime').textContent = time;
  $('connName').textContent = name;
  $('connMore').textContent = [ms && ms + ' delay', time, 'encrypted'].filter(Boolean).join(', ');
  $('barSig').className = $('connSig').className = 'sig l' + (up ? info.level() : -1);
  if ($('connPic').dataset.fp !== conn.fp) { $('connPic').dataset.fp = conn.fp; $('connPic').innerHTML = scene(conn.fp, 88, 72); }
  $('barMark').className = 'mark ' + (up ? 'on' : 'ask');
  $('barWho').title = 'Show the connection';
  $('dock').inert = $('barWho').inert = !up;
}
let keyBridge = null, keyCap = Promise.resolve();   // in order: a late "on" must not win over "off"
viewer.setHooks({
  renderTools: () => { if (conn && conn.phase === 'session') renderTools(); },
  onStatus: () => { if (!stageSheet.hidden) { renderStatus(); renderTools(); } },   // zoom and sound change on their own
  keyCapture: (on) => { keyCap = keyCap.then(() => keyBridge?.setKeyCapture?.(on)).catch(() => {}); },
  beforePaste: (dt) => clip.beforePaste(dt),
  copied: () => clip.copiedThere(),
  waiting: (on) => { noPicture = on; showBanner(); },
  picture: () => { clearTimeout(liftTimer); stage.lift(); },
  keyboard: (on) => keysWithKeyboard(on),
  full: () => isFullscreen(),
  recording: () => !!recorder,
  link: (s) => {
    if (conn?.phase !== 'session') return;
    info.sample(s);
    if (openPanel === 'info') info.render();
    renderWho();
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
clip.initDrop($('app'), () => showTool('files'));
$('clipAuto').checked = clip.enabled();
$('clipAuto').addEventListener('change', () => { clip.setEnabled($('clipAuto').checked); renderTools(); });

// ---------------------------------------------------------------- toolbar / sheet
function openSheet() { if (stageSheet.hidden && !openPanel) cascade(); stageSheet.hidden = false; $('app').classList.add('sheeted'); entered(); renderStatus(); viewer.layout(); }
function closeSheet() {
  const had = stageSheet.contains(document.activeElement);
  autoKeys = false; stageSheet.hidden = true; $('app').classList.remove('sheeted');
  if (had && conn?.phase === 'session') viewer.focusStage();       // what is typed next goes there again
  viewer.layout(); renderTools();
}
/** What is in the menu comes one after the other, from the side it lies on. */
function cascade(x = 0) {
  if (calm() || !stageSheet.animate) return;
  requestAnimationFrame(() => [...stageSheet.querySelectorAll(openPanel ? '#p-' + openPanel + ' > *' : '#connCard, .tgroup')].filter((n) => n.offsetParent).slice(0, 10).forEach((n, i) => n.animate([{ opacity: 0, transform: `translate(${x}px, ${x ? 0 : 14}px)` }, { opacity: 1, transform: 'none' }],
    { duration: 280, delay: x ? 0 : 40 + 35 * i, easing: 'cubic-bezier(.33,1,.68,1)', fill: 'backwards' })));
}
/** Opens one tool; the same button again closes it. */
function pressTool(name) { if (!stageSheet.hidden && openPanel === name) closeSheet(); else showTool(name); }
function showTool(name) { const inside = !stageSheet.hidden && openPanel !== name; if (openPanel !== name) showPanel(name); openSheet(); if (inside) cascade(32); }
fab.addEventListener('click', () => { if (!stageSheet.hidden && !openPanel) closeSheet(); else { showPanel(''); openSheet(); } });
fab.prepend(el('span', { class: 'burger', 'aria-hidden': 'true' }, [el('i'), el('i'), el('i')]));      // three lines, and a cross while the menu is open
$('connCard').append(icon('next'));
$('connCard').addEventListener('click', () => pressTool('info'));
$('barWho').addEventListener('click', () => pressTool('info'));
// On a phone the keys a keyboard lacks (Ctrl, Esc, arrows) come with the keyboard and go with it.
let autoKeys = false;
function keysWithKeyboard(on) {
  if (conn?.phase !== 'session' || viewer.isDesk()) return;
  if (on && (stageSheet.hidden || openPanel !== 'keys')) { showTool('keys'); autoKeys = true; }
  else if (!on && autoKeys) closeSheet();
}
// The picture fills the screen: the bar waits behind a small button.
const shell = $('app');
let barTimer = 0;
function openBar(on) { clearTimeout(barTimer); shell.classList.toggle('open', on); }
const barSoon = (on, ms) => { clearTimeout(barTimer); barTimer = setTimeout(() => { if (on || (stageSheet.hidden && !$('bar').contains(document.activeElement))) openBar(on); }, ms); };
$('mark').addEventListener('pointerenter', (e) => { if (e.pointerType === 'mouse') barSoon(true, 250); });
$('mark').addEventListener('pointerleave', () => clearTimeout(barTimer));
$('bar').addEventListener('pointerenter', () => clearTimeout(barTimer));
$('bar').addEventListener('pointerleave', (e) => { if (e.pointerType === 'mouse' && shell.classList.contains('open')) barSoon(false, 600); });
$('stage').addEventListener('focus', () => { if (stageSheet.hidden) openBar(false); });      // the keyboard is back at the picture
$('stage').addEventListener('pointerdown', () => { if (shell.classList.contains('open') && stageSheet.hidden) openBar(false); }, true);
$('armedOff').addEventListener('click', () => { viewer.cancelPending(); if (openPanel === 'draw') togglePanel('draw'); });
$('sheetClose').addEventListener('click', () => { if (autoKeys && viewer.kbdFocused()) viewer.toggleKeyboard(); else closeSheet(); });
$('sheetClose').appendChild(icon('close'));
$('panelBack').addEventListener('click', () => { if (openPanel) togglePanel(openPanel); });
$('panelBack').appendChild(icon('back'));
$('disconnectBtn').prepend(icon('close'));
$('disconnectBtn').addEventListener('click', async () => { const c = conn; if (c && await ask('Leave the session with ' + nameOf(c.id) + '?', 'Leave') && conn === c) disconnect(''); });
for (const n of ['bar', 'mark']) $(n).addEventListener('mousedown', (e) => e.preventDefault());   // the soft keyboard stays
stageSheet.addEventListener('mousedown', (e) => {
  const t = e.target;
  if (t.tagName === 'TEXTAREA' || t.tagName === 'INPUT' || t.tagName === 'SELECT') return;
  e.preventDefault();               // keep focus (and the soft keyboard) where it is
});

const PANEL_TITLES = {
  input: 'Input', rotate: 'Rotation', quality: 'Quality', monitor: 'Monitors', keys: 'Keys', clip: 'Clipboard', chat: 'Chat', files: 'Files', draw: 'Draw on their screen', power: 'Power', system: 'System', info: 'Connection',
};
function showPanel(name) {
  if (name !== 'keys') autoKeys = false;
  openPanel = name;
  for (const p of panelIds) $('p-' + p).hidden = p !== openPanel;
  stageSheet.classList.toggle('has-panel', !!openPanel);
  stageSheet.scrollTop = 0;
  $('sheetTitle').textContent = PANEL_TITLES[openPanel] || 'Menu';
  viewer.layout();
}
function togglePanel(name) {
  showPanel(openPanel === name ? '' : name);
  entered();
  cascade(openPanel ? 32 : -32);
}
/** What a panel needs when it comes into sight. */
function entered() {
  if (openPanel === 'files' && !files.isLoaded()) files.load('');
  if (openPanel === 'chat' && unread) { unread = 0; updateUnread(); clearToasts(); }     // the messages announced there are in sight now
  if (openPanel === 'chat') scrollChat();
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
  try { await keyBridge.setFullscreen(on); appFull = on; } catch { toast('Full screen does not work here'); }
  if (appFull && conn?.phase !== 'session') { setAppFull(false); return; }   // it ended meanwhile
  if (appFull) toast('Full screen. The bar is behind the small button at the top. Ctrl+Alt+Shift+F11 leaves.', true);
  viewer.layout();
  renderTools();
}
const isFullscreen = () => appFull || !!(document.fullscreenElement || document.webkitFullscreenElement);
// With Ctrl+Alt+Shift, listed in the Keys panel. Neither the press nor the release goes to the other device.
const step = (d) => { const n = viewer.stepMonitor(d); toast(n ? 'Monitor ' + n : 'That device has only one monitor.', true); };
const SHORTCUTS = {
  f11: toggleFullscreen,
  f12: () => { viewer.releaseHeld(); openBar(shell.classList.contains('float')); fab.focus(); },       // the way from the picture to the tools without a mouse
  i: toggleViewOnly, p: takePicture,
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
  } catch { toast('Full screen does not work here'); }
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
function renderRotation() { viewer.choiceList($('rotateRow'), ROTATIONS, rotation, (m) => { closeSheet(); setRotation(m); }); }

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

// The tools beside the picture, as many as there is room for; the rest is in the menu.
const QUICK = { control: ['clip', 'keys', 'keyboard', 'rightclick'], watch: ['clip', 'files', 'chat'], desk: ['files', 'chat', 'clip', 'keys', 'monitor', 'fullscreen', 'keyboard', 'rightclick'] };
function quickTools(all) {
  if (!viewer.isDesk()) return QUICK[viewer.isViewOnly() ? 'watch' : 'control'].filter((k) => all.has(k));
  let left = shell.clientWidth - (shell.clientWidth < 1000 ? 440 : 560) - $('barTags').offsetWidth;              // who, Menu and Leave
  return QUICK.desk.filter((k) => { const t = all.get(k); if (!t || (k === 'keyboard' && !hasTouch)) return false; left -= 48 + t.label.length * 7.5; return left > 0; });
}
/** New buttons only when something changed: one swapped under a finger or a mouse button loses its click. */
function swap(live, nodes) {
  const box = el('div', null, nodes);
  if (live.innerHTML === box.innerHTML) return;
  const had = live.contains(document.activeElement) ? document.activeElement.dataset.tool : '';   // keep the keyboard's place
  live.replaceChildren(...nodes);
  if (had) live.querySelector('[data-tool="' + had + '"]')?.focus();
}

function renderTools() {
  if (!conn || conn.phase !== 'session') { $('armed').hidden = true; return; }
  renderArmed();
  $('adminRow').hidden = !adminOffered();
  const perm = conn.perm, caps = conn.caps || {}, all = new Map();
  let group = '';
  // on: true/false for something that is switched on or off, null for a button that just does something.
  // sub: the current state, never what a tap would change it to. off(): why it can't be used now, or '': shown grey, and a tap says why.
  const add = (pic, label, on, fn, { sub = on === null ? '' : on ? 'On' : 'Off', badge = 0, off = () => '', offSub = 'Not allowed' } = {}) => {
    const no = !!off();
    all.set(pic, { pic, label, on: no ? null : on, no, fn: () => { const why = off(); if (why) toast(why, true); else fn(); }, sub: no ? offSub : sub, badge, group });
  };
  const panel = (pic, label, name, opts) => { add(pic, label, null, () => pressTool(name), opts); all.get(pic).panel = name; };

  group = 'Do together';
  const control = { off: noControl, offSub: perm.input ? viewer.isUserViewOnly() ? 'View only' : 'Not possible' : 'Not allowed' };
  const refused = (what, ok) => ({ off: () => (conn.perm[ok] ? '' : (conn.host || 'The other device') + ' does not share its ' + what + ' in this session.') });
  panel('files', 'Files', 'files', refused('files', 'files'));
  panel('chat', 'Chat', 'chat', { badge: unread });
  if (perm.clipboard) panel('clip', 'Clipboard', 'clip', { sub: clip.enabled() ? 'Shared' : 'By hand' });
  if (perm.input && caps.draw) add('draw', 'Draw', viewer.isDrawing(), toggleDrawing);
  if (conn.audioCap) add('sound', 'Sound', soundOn, toggleSound, { sub: soundOn ? soundState() : 'Off' });
  if (recSupported()) add('record', 'Record', !!recorder, toggleRecording);

  group = 'Picture';
  panel('quality', 'Quality', 'quality', { sub: viewer.qualityLabel() });
  const mon = viewer.getMonitors();
  if (mon.list.length > 1) panel('monitor', 'Monitor', 'monitor', { sub: (mon.list.findIndex((m) => m.i === mon.cur) + 1) + ' of ' + mon.list.length });
  if (host && host.hasImmersive()) add('fullscreen', 'Full screen', immersive, () => { immersive = !immersive; host.setImmersive(immersive, true); renderTools(); });
  else if (appWindow() || fullscreenSupported()) add('fullscreen', 'Full screen', isFullscreen(), toggleFullscreen);
  if (canRotate()) panel('rotate', 'Rotation', 'rotate', { sub: ROTATIONS.find(([k]) => k === rotation)[1] });
  if (viewer.isStretched() || viewer.hasBorders()) add('stretch', 'Fill screen', viewer.isStretched(), () => { viewer.setStretch(!viewer.isStretched()); renderTools(); });
  if (caps.res && perm.input && (!viewer.coarse() || viewer.isMatched())) add('match', 'Match my window', viewer.isMatched(), () => { viewer.setMatch(!viewer.isMatched()); renderTools(); });   // no PC has a screen of a phone's shape
  if (viewer.zoomPercent() !== 100) add('zoom', 'Reset zoom', null, () => { viewer.resetView(); renderTools(); }, { sub: 'Now ' + viewer.zoomPercent() + '%' });
  add('refresh', 'Refresh', null, () => { viewer.requestRefresh(); toast('Refreshing', true); });

  group = 'That device';
  panel('info', 'Connection', 'info', { sub: info.label() });
  if (caps.sysinfo) panel('system', 'System', 'system');
  panel('power', 'Power', 'power', control);
  if (perm.input && caps.privacy) add('privacy', 'Black screen', !!conn.privacy, () => sendJSON({ t: 'privacy', on: !conn.privacy }));
  if (caps.switch && host) add('swap', 'Switch sides', null, switchSides);

  if (perm.input) {
    group = 'How I control';
    panel('keys', 'Keys', 'keys', { sub: viewer.heldMods() && viewer.heldMods() + ' held' });
    // without a touch screen too: accents and Asian input methods only get through its text field
    add('keyboard', 'Keyboard', viewer.kbdFocused(), () => { if (viewer.toggleKeyboard() && !autoKeys) closeSheet(); else renderTools(); });
    if (hasTouch) {
      const touch = viewer.getMode() === 'touch', right = viewer.isRightNext();
      add('rightclick', 'Right-click', right, () => { viewer.setRightNext(!viewer.isRightNext()); if (viewer.isRightNext()) closeSheet(); }, { sub: right ? 'Next tap' : '' });
      panel(touch ? 'touch' : 'trackpad', 'Input', 'input', { sub: touch ? 'Touch' : 'Trackpad' });
    }
    add('eye', 'View only', viewer.isUserViewOnly(), toggleViewOnly);
  }

  const shown = !stageSheet.hidden;
  const button = (t, listed) => {
    const text = el('span', { text: t.label });
    if (t.sub) text.appendChild(el('small', { text: t.sub }));
    const b = el('button', { type: 'button', class: 'tool', 'data-tool': t.pic }, [icon(t.pic), text]);
    if (t.no) b.setAttribute('aria-disabled', 'true');
    if (t.on !== null) b.setAttribute('aria-pressed', String(!!t.on));
    if (t.panel) b.setAttribute('aria-expanded', String(shown && openPanel === t.panel));
    if (t.badge) b.appendChild(el('i', { class: 'bdg', text: String(t.badge) }));
    if (listed && t.panel) b.appendChild(icon('next'));
    b.addEventListener('click', t.fn);
    return b;
  };
  const quick = quickTools(all);
  swap($('quick'), quick.map((k) => button(all.get(k))));
  for (const k of quick) all.delete(k);
  all.delete('info');                                   // the card above them
  const boxes = [];
  let last = null;
  for (const t of all.values()) {
    if (last?.title !== t.group) boxes.push(last = { title: t.group, rows: [], tiles: [] });
    (t.panel ? last.rows : last.tiles).push(button(t, true));
  }
  swap($('tools'), boxes.map((g) => el('div', { class: 'tgroup', role: 'group', 'aria-label': g.title }, [el('h3', { text: g.title }), ...(g.rows.length ? [el('div', { class: 'trows' }, g.rows)] : []), ...(g.tiles.length ? [el('div', { class: 'tiles' }, g.tiles)] : [])])));
  fab.setAttribute('aria-expanded', String(shown && !openPanel));
  $('fabDot').hidden = $('markDot').hidden = !unread;
  $('fabDot').textContent = $('markDot').textContent = unread || '';
  if (quick.includes('chat')) $('fabDot').hidden = true;
}
document.addEventListener('fullscreenchange', () => {
  if (document.fullscreenElement) toast('Full screen. The bar is behind the small button at the top.', true);
  if (!document.fullscreenElement && !keyBridge?.setOrientation) rotation = 'auto';   // the browser drops the lock with it
  renderTools();
});

// ---------------------------------------------------------------- drawing, power, system, switching sides
function toggleDrawing() {
  const on = !viewer.isDrawing();
  viewer.setDrawing(on);
  if (on) showTool('draw');
  else if (openPanel === 'draw') { showPanel(''); closeSheet(); } else renderTools();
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
  signout: { label: 'Sign out', ask: (h) => 'Sign out on ' + h + '?\n\nApps there are closed, so unsaved work is lost.' },
  restart: { label: 'Restart', ask: (h) => 'Restart ' + h + '?\n\nApps there are closed, so unsaved work is lost. MyDesk connects again when it is back.' },
  shutdown: { label: 'Shut down', ask: (h) => 'Shut down ' + h + '?\n\nUnsaved work is lost, and you can’t connect again until someone switches it on or wakes it.' },
};
function renderPower() {
  const row = $('powerRow');
  row.textContent = '';
  for (const kind of ['lock', 'signout', 'restart', 'shutdown']) {
    if (kind !== 'lock' && !conn.caps?.power.includes(kind)) continue;
    const b = el('button', { type: 'button', class: 'btn' + (kind === 'shutdown' ? ' danger' : ''), text: POWER[kind].label });
    b.addEventListener('click', async () => {
      const c = conn;
      if (viewer.isViewOnly()) { toast('You are only watching now. Switch “View only” off first.'); return; }
      if (!await ask(POWER[kind].ask(c.host), POWER[kind].label, kind !== 'lock') || conn !== c || !sendJSON({ t: 'action', a: kind })) return;
      if (kind === 'restart') {                          // the drop that follows is expected
        c.restarting = true;
        setTimeout(() => { if (c.phase === 'session') c.restarting = false; }, 120000);   // it never came
        toast(c.host + ' restarts', true);
      }
    });
    row.appendChild(b);
  }
  $('powerNote').hidden = conn.caps?.power.length > 0 || viewer.isPhone();
}

function renderSystem(items) {
  const box = $('sysList');
  box.textContent = '';
  const rows = (Array.isArray(items) ? items : [['Reading', '']]).filter((r) => Array.isArray(r)).slice(0, 40);
  for (const [k, v] of rows) box.appendChild(el('div', null, [el('dt', { text: String(k) }), el('dd', { text: String(v) })]));
}

async function switchSides() {
  const c = conn;
  const off = !host.sharing();
  if (!await ask('Show your own screen to the person at ' + c.host + '?\n\n' + (off ? '“Share this phone” is off, so nobody can see it now. It is turned on when you continue.\n\n' : '') +
    'They can then see and control this device until you end the session. This session closes when they accept.', 'Show my screen') || conn !== c) return;
  let sent = false;
  try {
    if (off) await host.startSharing();
    const code = await host.supportCode();
    sent = conn === c && sendJSON({ t: 'switch', id: host.self().id, code });
    if (!sent) return;
    sendJSON({ t: 'chat', text: 'I want to show you my screen. Open MyDesk, go to Sessions and choose “See their screen”.' });
    toast(c.host + ' was asked to open your screen', true);
  } catch (e) { toast(e.message); } finally {
    if (off && !sent) host.stopSharing();                      // as it was
  }
}

// ---------------------------------------------------------------- clipboard panel
$('clipGet').addEventListener('click', () => { if (!conn || !conn.perm.clipboard || !clip.ask(true)) toast('Not connected'); });
$('clipCopy').addEventListener('click', async () => {
  const ok = await copyText($('clipOut').value);
  toast(ok ? 'Copied' : 'It could not be copied. Select the text and copy it yourself.', ok);
});
$('clipSend').addEventListener('click', () => {
  if (!conn || !conn.perm.clipboard) { toast('They have not allowed the clipboard'); return; }
  if (sendJSON({ t: 'clipset', text: $('clipIn').value })) toast('Sent to the other clipboard', true); else toast('Not connected');
});
$('clipPaste').addEventListener('click', async () => {
  try { $('clipIn').value = await clip.localText(); } catch { toast('Hold a finger on the box to paste there yourself'); }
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
function updateUnread() { renderTools(); }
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
    toast('This browser can’t record');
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

// ---------------------------------------------------------------- buttons on the picture that can be moved
/** Lets the user drag node over the picture; its place is remembered under key. m(): the least distance to the edges.
 *  Returns the function that puts it there again after its own size changed. */
function movable(node, key, pos, m, onClick) {   // pos: 0..1 of the room it can move in, so it keeps its place when the phone turns or the keyboard opens
  try { const p = JSON.parse(LS.get(key, 'null')); if (p && p.x >= 0 && p.x <= 1 && p.y >= 0 && p.y <= 1) pos = p; } catch { /* ignore */ }
  const room = () => {
    const a = $('stage');                          // the picture's part: not under the bars
    return { w: Math.max(1, (a.clientWidth || window.innerWidth) - (node.offsetWidth || 48) - 2 * m()), h: Math.max(1, (a.clientHeight || window.innerHeight) - (node.offsetHeight || 48) - 2 * m()) };
  };
  const place = () => {
    const r = room();
    node.style.left = $('stage').offsetLeft + m() + pos.x * r.w + 'px';
    node.style.top = $('stage').offsetTop + m() + pos.y * r.h + 'px';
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
  node.addEventListener('click', (e) => { if (!dragging) onClick?.(e); dragging = false; });
  window.addEventListener('resize', place);
  window.visualViewport?.addEventListener('resize', place);
  if (window.ResizeObserver) new ResizeObserver(place).observe($('stage'));      // the bar came or went without a new window size
  place();
  return place;
}
movable($('mark'), 'mark', { x: 0.5, y: 0 }, () => 8, (e) => { openBar(true); if (!e.detail) fab.focus(); });       // pressed with the keyboard: it goes on in the bar
const placeLine = movable($('infoLine'), 'infopos', { x: 0, y: 1 }, () => 8 + viewer.getCorner());

// ---------------------------------------------------------------- home screen
const idInput = $('remoteId');
let online = {};                    // what is known of each device: true, false, or nothing yet

function parseId(v) { return String(v).replace(/\D/g, '').slice(0, 10); }
idInput.addEventListener('input', () => { idInput.value = fmtId(parseId(idInput.value)); $('homeErr').textContent = ''; });

$('connectForm').addEventListener('submit', (e) => {
  e.preventDefault();
  const id = parseId(idInput.value);
  if (!/^[1-9]\d{9}$/.test(id)) { $('homeErr').textContent = 'An ID has 10 digits, for example 1 234 567 890.'; return; }
  connectTo(id);
});
$('homeReconnect').addEventListener('click', () => { const id = $('homeReconnect').dataset.id; if (id) connectTo(id); });

/** on, wake (it was called), off, ask (being looked up) or dunno. */
function stateOf(id) {
  if (online[id]) return 'on';
  if (waking.has(id)) return 'wake';
  if (navigator.onLine === false) return 'dunno';
  return online[id] === false ? 'off' : Date.now() - askedAt < ASK_MS ? 'ask' : 'dunno';
}
const MARKS = { on: 'on', off: 'off', wake: 'off', ask: 'ask', dunno: 'ask' };
const WORDS = { on: 'Online', off: 'Offline', wake: '', ask: 'Checking', dunno: 'Not known' };
const small = matchMedia('(max-width: 699px)');
small.addEventListener?.('change', () => renderHome());
const ROWS_FROM = 10;                               // so many devices are rows, not pictures
const cards = { recentRow: new Map(), bookList: new Map() };   // device ID -> its card: they stay the same nodes, so nothing jumps

/** One device: its view, name, state and last use; a press connects. The same node is brought up to date every time. */
function deviceCard(list, e) {
  let c = cards[list].get(e.id);
  if (!c) {
    const pic = el('span', { class: 'pic', 'aria-hidden': 'true' }), name = el('span', { class: 'bname' }), mark = el('span'), word = el('span'), ago = el('span', { class: 'ago' });
    const main = el('button', { type: 'button', class: 'bmain' }, [pic, el('span', { class: 'bmeta' }, [name, el('span', { class: 'bsub' }, [el('span', { class: 'state' }, [mark, word]), ago]), el('span', { class: 'bid', text: fmtId(e.id) })])]);
    const more = el('button', { type: 'button', class: 'bact btn more' }, [icon('more')]);
    const wakeBtn = el('button', { type: 'button', class: 'bact btn wake', text: 'Wake' });
    const node = el('div', { class: 'dev', 'data-id': e.id }, [main, more, wakeBtn]);
    c = { node, pic, name, mark, word, ago, main, more, wakeBtn, seen: '' };
    main.addEventListener('click', () => connectTo(e.id));
    more.addEventListener('click', () => deviceMenu(e.id));
    node.addEventListener('contextmenu', (ev) => { ev.preventDefault(); deviceMenu(e.id); });    // a right-click, or a finger held on it
    wakeBtn.addEventListener('click', () => { const now = book.findEntry(e.id); if (now) wakeDevice(now); });
    cards[list].set(e.id, c);
  }
  const s = stateOf(e.id), name = e.alias || fmtId(e.id), trusted = book.trustActive(e.trustedUntil), call = waking.get(e.id);
  const canWake = (s === 'off' || s === 'dunno') && e.macs.length > 0;
  c.name.textContent = name;
  c.mark.className = 'mark ' + MARKS[s];
  c.word.textContent = WORDS[s];
  c.ago.textContent = s === 'wake' ? (call.sent ? 'Waking, can take a minute' : 'Sending the wake-up signal') : silent.has(e.id) && s === 'off' ? 'Did not answer'
    : !e.lastConnected ? 'Not connected yet' : trusted ? 'No password needed' : 'Used ' + timeAgo(e.lastConnected);
  c.main.title = (trusted ? 'It lets this device in without the password, ' + fmtTrust(e.trustedUntil) + '. ' : '') + (e.lastConnected ? 'Used ' + timeAgo(e.lastConnected) : '');
  c.more.setAttribute('aria-label', 'More for ' + name);
  c.wakeBtn.setAttribute('aria-label', 'Wake ' + name);
  c.wakeBtn.hidden = !canWake;
  c.node.classList.toggle('has-wake', canWake);
  c.node.classList.toggle('left', !!traits(e.fp)?.flip);        // where the landmark is: Wake stands on the other side
  c.node.classList.toggle('bare', !e.alias || s === 'wake');     // no second number under a number, and room for the longer words
  c.node.classList.toggle('asked', !!call?.sent);
  const size = small.matches ? [96, 64] : list === 'bookList' || $('recentRow').classList.contains('rows') ? [76, 56] : [284, 112];
  const look = [e.fp, size[0], s !== 'ask' && s !== 'dunno'].join('|'), night = s !== 'on';
  if (c.look !== look || c.night !== night) {
    const draw = () => scene(e.fp, size[0], size[1], { night, moon: s === 'off' || s === 'wake' });
    if (c.look && c.look.split('|')[0] === e.fp && c.night !== night && c.node.offsetParent && !document.hidden) {
      const old = c.pic.lastElementChild;
      while (c.pic.children.length > 1) c.pic.firstElementChild.remove();        // one that was still fading
      old.insertAdjacentHTML('afterend', draw());
      const fresh = old.nextElementSibling;
      if (!night) stage.sunrise(fresh, () => old.remove());
      else if (fresh.animate) fresh.animate([{ opacity: 0 }, { opacity: 1 }], calm() ? 120 : 600).onfinish = () => old.remove();
      else old.remove();
    } else c.pic.innerHTML = draw();                 // our own drawing, made of numbers from the fingerprint
    c.look = look; c.night = night;
  }
  return c.node;
}
/** The picture of a device on the page that is open now. */
const viewOf = (id) => (currentTab === 'home' || currentTab === 'book') && cards[currentTab === 'home' ? 'recentRow' : 'bookList'].get(id)?.node.querySelector('.pic') || null;

/** Puts the nodes into the list, only if it is another list than before. moving: they glide to their new places. */
function setList(list, nodes, moving) {
  if (list.children.length === nodes.length && nodes.every((n, i) => n === list.children[i])) return;
  const had = document.activeElement, put = () => list.replaceChildren(...nodes);
  if (moving) glide(list, put); else put();
  if (list.contains(had)) had.focus({ preventScroll: true });
}
const matches = (e, q) => !q || [e.alias, e.group, e.id, fmtId(e.id)].some((t) => t.toLowerCase().includes(q));

// The order on Home: what is online first, then the last used. It is made when Home is entered and then stands still, so
// that nothing moves away under a finger. Only right after the start, while the answers come in, it still sorts itself.
let order = [], sortUntil = 0;
function sortHome() {
  order = book.getBook().sort((a, b) => !!online[b.id] - !!online[a.id] || b.lastConnected - a.lastConnected || (a.alias || a.id).localeCompare(b.alias || b.id)).map((e) => e.id);
}
function enterHome() {
  if (currentTab === 'home') sortHome();
  startPresence();
  renderHome(false);
  askRenamed();
}
function renderHome(moving = true) {
  if (currentScreen !== 'home') return;
  const all = book.getBook(), byId = new Map(all.map((e) => [e.id, e]));
  for (const m of Object.values(cards)) for (const id of m.keys()) if (!byId.has(id)) m.delete(id);
  if (Date.now() < sortUntil) sortHome();
  for (const e of all) if (!order.includes(e.id)) order.push(e.id);
  order = order.filter((id) => byId.has(id));

  const rows = all.length >= ROWS_FROM, home = $('recentRow'), on = all.filter((e) => online[e.id]).length;
  home.className = rows ? 'rows' : 'places';
  $('recentFind').hidden = !rows;
  const q = rows ? $('recentFind').value.trim().toLowerCase() : '';
  const shown = order.map((id) => byId.get(id)).filter((e) => matches(e, q));
  setList(home, shown.map((e) => deviceCard('recentRow', e)), moving);
  $('recentCount').textContent = !all.length ? '' : navigator.onLine === false ? 'No internet' : on ? on + ' online, ' + all.length + ' in all' : all.length + ' in all';
  $('recentEmpty').hidden = all.length > 0;
  $('recentNone').hidden = !all.length || shown.length > 0;

  // the address book: by group, then by name; devices without a group at the end
  const bq = $('bookFind').value.trim().toLowerCase(), list = all.filter((e) => matches(e, bq))
    .sort((a, b) => !a.group - !b.group || a.group.localeCompare(b.group) || (a.alias || a.id).localeCompare(b.alias || b.id));
  const grouped = list.some((e) => e.group), nodes = [];
  let group = null;
  for (const e of list) {
    if (grouped && e.group !== group) {
      group = e.group;
      if (!heads.has(group)) heads.set(group, el('h2', { class: 'bgroup', text: group || 'No group' }));
      nodes.push(heads.get(group));
    }
    nodes.push(deviceCard('bookList', e));
  }
  setList($('bookList'), nodes, moving);
  $('bookExport').hidden = $('bookFind').hidden = !all.length;
  $('bookEmpty').hidden = all.length > 0;
  $('bookNone').hidden = !all.length || list.length > 0;
}
const heads = new Map();
$('firstPic').innerHTML = scene('', 284, 112);
for (const n of ['recentFind', 'bookFind']) {
  $(n).addEventListener('input', () => renderHome(false));
  $(n).addEventListener('keydown', (e) => {                       // Enter opens the first one found
    if (e.key === 'Enter') { e.preventDefault(); if ($(n).value.trim()) document.querySelector((n === 'bookFind' ? '#bookList' : '#recentRow') + ' .bmain')?.click(); }
  });
}
for (const ev of ['online', 'offline']) window.addEventListener(ev, () => renderHome());

/** What else can be done with a device. */
function deviceMenu(id) {
  const e = book.findEntry(id);
  if (!e) return;
  const name = e.alias || fmtId(id), list = $('menuList');
  $('menuTitle').textContent = name;
  const item = (label, fn, cls) => { const b = el('button', { type: 'button', class: cls || '', text: label }); b.addEventListener('click', () => { $('menuDlg').close(); fn(); }); return b; };
  list.replaceChildren(
    item('Edit name and group', () => editDevice(e)),
    item('Copy its ID', async () => toast(await copyText(fmtId(id)) ? 'ID copied' : 'The ID could not be copied', true)),
    item('Remove', async () => {
      if (!await ask('Remove ' + name + '?\n\nIts saved key, and the key that lets this device in there without a password, are forgotten too.', 'Remove', true)) return;
      book.removeEntry(id);
      devicekey.forget(id);
      viewer.forgetDevice(id);
      renderHome();
    }, 'danger'));
  $('menuDlg').showModal();
}

const WAKE_MS = 90000;
const waking = new Map();                           // device ID -> { sent, timer }: called, and not there yet
const silent = new Set();                           // called, and did not come
async function wakeDevice(e) {
  const name = e.alias || fmtId(e.id), call = { sent: false, timer: 0 };
  waking.set(e.id, call);
  silent.delete(e.id);
  renderHome();
  const end = (came) => { if (waking.get(e.id) !== call) return; clearTimeout(call.timer); waking.delete(e.id); if (!came) silent.add(e.id); renderHome(); };
  try {
    const by = await wake(e, { online, local: host && host.wake, name: clientName() });
    if (by.length) { call.sent = true; call.timer = setTimeout(end, WAKE_MS, false); toast(name + ' was called by ' + by.join(', ') + '. It can take a minute.', true); renderHome(); return; }
    toast('No device could send the wake-up signal to ' + name);
  } catch (err) { toast(err.message); }
  end(true);
}

/** Changes a device, or adds one when e is null. */
function editDevice(e) {
  const d = $('devEdit');
  d.dataset.id = e ? e.id : '';
  $('devEditTitle').textContent = e ? 'Edit ' + (e.alias || fmtId(e.id)) : 'Add a device';
  $('devIdRow').hidden = !!e;
  $('devId').value = $('devErr').textContent = '';
  $('devName').value = e ? e.alias : '';
  $('devGroup').value = e ? e.group : '';
  $('devGroups').textContent = '';
  for (const g of new Set(book.getBook().map((x) => x.group).filter(Boolean))) $('devGroups').appendChild(el('option', { value: g }));
  d.showModal();
  $(e ? 'devName' : 'devId').focus();
}
$('bookAdd').addEventListener('click', () => editDevice(null));
$('devId').addEventListener('input', () => { $('devId').value = fmtId(parseId($('devId').value)); $('devErr').textContent = ''; });
$('devEditCancel').addEventListener('click', () => $('devEdit').close());
$('devEditForm').addEventListener('submit', (ev) => {
  ev.preventDefault();
  const old = $('devEdit').dataset.id, id = old || parseId($('devId').value);
  if (!/^[1-9]\d{9}$/.test(id)) { $('devErr').textContent = 'An ID has 10 digits, for example 1 234 567 890.'; $('devId').focus(); return; }
  if (!old && book.findEntry(id)) { $('devErr').textContent = 'This device is already here as ' + nameOf(id) + '.'; return; }
  book.upsert(id, { alias: $('devName').value.trim().slice(0, 64), group: book.cleanGroup($('devGroup').value) });
  $('devEdit').close();
  renderHome();
  if (!old) startPresence();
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

/** Who was on this device: a press connects back. */
function renderIncoming() {
  const hist = host ? host.history() : [];
  $('inSec').hidden = hist.length === 0;
  const list = $('inList');
  list.textContent = '';
  for (const h of hist) {
    const sub = [h.ts ? timeAgo(h.ts * 1000) : '', h.viewOnly ? 'Viewing only' : 'Full control', h.mode === 'trusted' ? 'Trusted' : '', h.id ? fmtId(h.id) : 'Web browser'].filter(Boolean);
    const main = el('button', { type: 'button', class: 'go-to', title: h.id ? 'Connect to ' + h.name : 'Browsers have no ID to connect back to' },
      [el('span', { class: 'bmeta' }, [el('span', { class: 'bname', text: h.name }), el('span', { class: 'bsub' }, sub.map((t) => el('span', { text: t })))])]);
    if (h.id) main.addEventListener('click', () => { setTab('home'); connectTo(h.id); });
    else main.disabled = true;
    const row = [main];
    if (h.id && !book.findEntry(h.id)) {
      const save = el('button', { type: 'button', class: 'btn', text: 'Save', 'aria-label': 'Save ' + h.name + ' in the address book' });
      save.addEventListener('click', () => { book.upsert(h.id, { alias: h.name }); startPresence(); renderHome(); renderIncoming(); toast(h.name + ' is in the address book now', true); });
      row.push(save);
    }
    list.appendChild(el('div', { class: 'rowbox' }, row));
  }
}
$('inClear').addEventListener('click', async () => {
  if (host && await ask('Clear the list of who was here?', 'Clear the list', true)) host.clearHistory();
});
let incomingSig = '';

// The brokers say who is online. After a pause (a session, a hidden page, a lost broker) what was known last stays until
// the devices answer again, for 10 seconds at most: a Home that goes dark and lights up again says nothing.
const ASK_MS = 8000, KEEP_MS = 10000;
let raw = {}, askedAt = 0, staleTimer = 0;
function keepForNow() {
  raw = {};
  askedAt = Date.now();
  clearTimeout(staleTimer);
  staleTimer = setTimeout(() => { online = { ...raw }; renderHome(); }, KEEP_MS);
}
const presence = createPresence({
  getBrokers: () => book.getBrokers(),
  onUpdate: (o) => {
    if (Object.keys(raw).some((id) => !(id in o))) keepForNow();
    raw = o;
    Object.assign(online, o);
    for (const id of waking.keys()) if (online[id]) { clearTimeout(waking.get(id).timer); waking.delete(id); }
    for (const id of silent) if (online[id]) silent.delete(id);
    if (sortUntil && book.getBook().every((e) => e.id in online)) { renderHome(); sortUntil = 0; return; }
    renderHome();
  },
});
function startPresence() {
  if (!askedAt) sortUntil = Date.now() + 4000;
  keepForNow();
  setTimeout(renderHome, ASK_MS + 100);
  presence.start(book.getBook().map((e) => e.id));
}
document.addEventListener('visibilitychange', () => {
  if (document.hidden) presence.stop();
  else if (currentScreen === 'home') enterHome();
});

// ---------------------------------------------------------------- navigation (sidebar / bottom tabs)
let host = null;                 // host controller when a HostBridge exists
let currentTab = 'home';
const TAB_IDS = ['home', 'sessions', 'book', 'settings'];

function setTab(name) {
  if (!visibleTabs(!!host).includes(name)) name = 'home';
  const step = TAB_IDS.indexOf(name) - TAB_IDS.indexOf(currentTab);
  if (step) setHomeMsg('', '');                           // an old "session ended" notice is stale once you move on
  currentTab = name;
  for (const t of TAB_IDS) $('v-' + t).hidden = t !== name;
  for (const b of document.querySelectorAll('.tab')) {
    if (b.dataset.tab === name) b.setAttribute('aria-current', 'page'); else b.removeAttribute('aria-current');
  }
  moveMark();
  if (name === 'home') sortHome();
  if (name === 'home' || name === 'book') renderHome(false);
  if (name === 'sessions') renderIncoming();
  if (name === 'settings') loadSettings();
  if (host) host.setTab(name);
  if (name === 'settings') settingsNav();
  if (name === 'settings' && step) openTopic('');
  document.querySelector('.main').scrollTop = 0;
  if (step) arrive($('v-' + name), innerWidth < 700 ? 20 * Math.sign(step) : 0, innerWidth < 700 ? 0 : 14 * Math.sign(step));
}
for (const b of document.querySelectorAll('.tab')) b.addEventListener('click', () => setTab(b.dataset.tab));

/** The side bar shows its words or only its pictures, as it was left. */
function foldNav(folded) {
  $('home').classList.toggle('folded', folded);
  $('navFold').setAttribute('aria-expanded', String(!folded));
  $('navFold').setAttribute('aria-label', folded ? 'Open the menu' : 'Make the menu small');
  $('navFold').title = folded ? 'Open the menu' : 'Make the menu small';
  for (const b of document.querySelectorAll('.tab')) b.title = folded ? b.querySelector('.tab-t').textContent : '';
}
$('navFold').addEventListener('click', () => { const f = LS.get('fold', '') === ''; if (f) LS.set('fold', '1'); else LS.del('fold'); foldNav(f); });
foldNav(LS.get('fold', '') !== '');

/** The mark of the current place slides to it. */
function moveMark(still = false) {
  const tabs = [...document.querySelectorAll('.tab:not([hidden])')], b = tabs.find((t) => t.dataset.tab === currentTab), box = b.parentElement;
  box.style.setProperty('--tabs', tabs.length);
  slideMark($('tabMark'), b, innerWidth < 700 ? 0 : 10, still);
}
window.addEventListener('resize', () => { moveMark(true); markTopic(true); });

// ---------------------------------------------------------------- settings (app-level: name, brokers, STUN, TURN)
function loadSettings() {
  $('setName').value = LS.get('name', '');
  $('setBrokers').value = book.getBrokersText();
  $('setStun').value = book.getStunText();
  $('setTurn').value = book.getTurnText();
  $('setErr').textContent = '';
  $('setSave').hidden = true;
  renderLook();
}
for (const n of ['setName', 'setBrokers', 'setStun', 'setTurn']) $(n).addEventListener('input', () => { $('setSave').hidden = false; });
for (const i of document.querySelectorAll('i[data-ic]')) i.append(icon(i.dataset.ic));
for (const s of document.querySelectorAll('summary.opt')) s.append(icon('next'));
$('setBack').prepend(icon('back'));
// The topics that exist on this device, beside the one that is open. Without room for both a phone shows the list first.
let topic = '';
const slim = matchMedia('(max-width: 979px)');
const topics = () => [...document.querySelectorAll('.set-in > .topic:not([hidden])')];
const markTopic = (still) => slideMark($('setMark'), slim.matches ? null : $('setNav').querySelector('[aria-current]'), 12, still);
function settingsNav() {
  const list = topics(), sig = list.map((c) => c.id).join('|'), nav = $('setNav');
  if (nav.dataset.sig !== sig) {
    nav.dataset.sig = sig;
    nav.replaceChildren(el('i', { id: 'setMark', class: 'slide-mark', 'aria-hidden': 'true' }), ...list.map((c) => {
      const b = el('button', { type: 'button', 'data-for': c.id }, [el('i', { class: 'tile' }), el('span', { class: 'nav-t' }, [el('b', { text: c.dataset.group }), el('small')]), icon('next')]);
      b.firstChild.append(icon(c.dataset.ic));
      b.addEventListener('click', () => openTopic(c.id));
      return b;
    }));
    if (!list.some((c) => c.id === topic)) topic = '';
    showTopic(true);
  }
  $('lookCard').dataset.sub = LOOKS.find(([k]) => k === window.mydeskLook.get())[1];
  $('netCard').dataset.sub = $('netVal').textContent = book.usesOwnServers() ? 'Your own servers' : 'Built-in servers';
  for (const c of list) { const s = nav.querySelector('[data-for=' + c.id + '] small'), t = c.dataset.sub || ''; if (s.textContent !== t) s.textContent = t; }
}
function showTopic(still) {
  const list = topics(), now = list.find((c) => c.id === topic) || (slim.matches ? null : list[0]);
  $('set').classList.toggle('open', !!now);
  for (const c of document.querySelectorAll('.set-in > .topic')) c.classList.toggle('now', c === now);
  for (const b of $('setNav').querySelectorAll('button')) { if (now && b.dataset.for === now.id) b.setAttribute('aria-current', 'true'); else b.removeAttribute('aria-current'); }
  markTopic(still);
  return now;
}
/** Opens a topic, or the list ('') where there is room for one of them only. back: the list comes from the other side. */
function openTopic(id, back = false) {
  const was = topics().findIndex((c) => c.classList.contains('now')), from = topic;
  topic = id;
  const now = showTopic(!from && !id), step = Math.sign(topics().indexOf(now) - was);
  if (id === from && !back) return;
  document.querySelector('.main').scrollTop = 0;
  if (slim.matches) { arrive(now || document.querySelector('.set-side'), back ? -24 : 24, 0); if (back) $('setNav').querySelector('[data-for=' + from + ']')?.focus({ preventScroll: true }); } else if (now && step) arrive(now, 0, 14 * step);
  if (id) now?.querySelector('h2').focus({ preventScroll: true });
}
slim.addEventListener('change', () => showTopic(true));
$('setBack').addEventListener('click', () => openTopic('', true));

// Day or night, whatever this device is set to: look.js remembers it and sets it before the page is drawn.
const LOOKS = [['auto', 'Like this device', 'Day or night, as it is set'], ['day', 'Day', 'Always light'], ['night', 'Night', 'Always dark']];
function renderLook() {
  const fp = host && host.self().fp || '3F9A 1C07 E2B4 58D6 9A21', cur = window.mydeskLook.get();
  $('lookRow').replaceChildren(...LOOKS.map(([k, name, note]) => {
    const pic = el('span', { class: 'pic', 'aria-hidden': 'true' });
    pic.innerHTML = (k === 'night' ? '' : scene(fp, 200, 124)) + (k === 'day' ? '' : scene(fp, 200, 124, { night: true }));
    const b = el('button', { type: 'button', class: 'look', 'data-look-is': k, 'aria-pressed': String(k === cur) }, [pic, el('span', { class: 'look-t' }, [el('b', { text: name }), el('small', { text: note })])]);
    b.addEventListener('click', () => { if (k !== window.mydeskLook.get()) setLook(k, b); });
    return b;
  }));
}
let turning = null;
const isNight = () => getComputedStyle(document.documentElement).colorScheme === 'dark';
/** The new light spreads from the button that was pressed: soft at its edge, out of focus until it is there, a glow ahead of it. */
function setLook(k, from) {
  const change = () => {
    window.mydeskLook.set(k);
    for (const b of $('lookRow').children) b.setAttribute('aria-pressed', String(b.dataset.lookIs === k));
    settingsNav();
    if (host) host.showLook();
  };
  const root = document.documentElement, night = k === 'auto' ? matchMedia('(prefers-color-scheme: dark)').matches : k === 'night';
  if (calm() || !document.startViewTransition || night === isNight()) { change(); return; }
  const r = from.getBoundingClientRect(), x = r.left + r.width / 2, y = r.top + r.height / 2, far = Math.hypot(Math.max(x, innerWidth - x), Math.max(y, innerHeight - y));
  const end = far + 260, size = Math.max(innerWidth, innerHeight), at = `translate(${x - size}px,${y - size}px) `;
  root.style.setProperty('--turn-at', `${x}px ${y}px`);
  root.style.setProperty('--glow', night ? '#5b6fb0' : '#ffd56a');
  root.classList.add('turning');
  const go = (part, frames, easing = 'cubic-bezier(.6,0,.4,1)') => root.animate(frames, { duration: 900, easing, fill: 'both', pseudoElement: `::view-transition-${part}` });
  let all = [];
  const t = turning = document.startViewTransition(change);
  t.ready.then(async () => {
    all = [
      go('new(root)', { '--front': ['1px', end + 'px'] }),
      go('new(root)', { filter: ['blur(12px)', 'blur(0)'], transform: ['scale(1.04)', 'none'] }, 'linear'),      // larger, or the blur would show a rim at the edge of the window
      go('old(root)', { filter: ['blur(.1px)', 'blur(10px)'], transform: ['none', 'scale(1.04)'] }, 'ease-out'),
      go('group(glow)', { transform: [at + 'scale(.02)', at + `scale(${end / size})`] }),
      go('group(glow)', { opacity: [0.02, 0.55, 0] }, 'linear'),
    ];
    for (const a of all) a.pause();                       // the first blur takes a graphics chip a moment: it moves once that is ready
    for (let i = 0, was = 0, now; i < 8; i++, was = now) { now = await new Promise(requestAnimationFrame); if (i > 1 && now - was < 25) break; }
    for (const a of all) a.play();
  }).catch(() => { /* the page was hidden: it has changed all the same */ });
  t.finished.finally(() => { if (turning === t) root.classList.remove('turning'); for (const a of all) a.cancel(); });
}
$('setReset').addEventListener('click', () => {
  book.resetNetwork();
  $('setBrokers').value = book.getBrokersText();
  $('setStun').value = book.getStunText();
  $('setTurn').value = '';
  $('setErr').textContent = '';
  online = {}; presence.stop(); startPresence();
  toast('The built-in servers are used again', true);
});
$('setSave').addEventListener('click', () => {
  const err = book.saveNetwork({ brokersText: $('setBrokers').value, stunText: $('setStun').value, turnText: $('setTurn').value });
  if (err) { $('setErr').textContent = err; return; }
  const n = $('setName').value.trim().slice(0, 64);
  if (n) LS.set('name', n); else LS.del('name');
  $('setSave').hidden = true;
  online = {};
  presence.stop();
  if (currentScreen === 'home') startPresence();
  toast('Saved', true);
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
  if ($('reqModal').open) return true;                        // request prompt: answer it explicitly
  const dlg = [...document.querySelectorAll('dialog[open]')].pop();
  if (dlg) { dlg.close(''); return true; }
  if (currentScreen === 'app') {
    if (viewer.kbdFocused()) { viewer.toggleKeyboard(); return true; }
    if (!stageSheet.hidden) { closeSheet(); return true; }
    if (shell.classList.contains('float') && !shell.classList.contains('open')) { openBar(true); return true; }
    $('disconnectBtn').click();                               // Back during a session asks whether to leave it
    return true;
  }
  if (currentScreen === 'connecting' || currentScreen === 'auth') { attempt++; disconnect(''); return true; }
  if (currentScreen === 'keywarn') { goHome(''); return true; }
  if (currentTab === 'settings' && $('set').classList.contains('open') && slim.matches) { openTopic('', true); return true; }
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
  if (!bridge) return;
  keyBridge = bridge;
  clip.setNative(bridge.clip);
  setSaver(bridge.saveFile, bridge.openFile);
  if (bridge.corners) viewer.setCorners(bridge.corners);
  const sessionsTab = document.querySelector('.tab[data-tab="sessions"]');
  $('nameRow').hidden = true;                      // it has a name already, under This device
  $('netNote').textContent = 'How the devices find each other.';
  host = initHost(bridge, {
    onSwitch: (id, code) => connectTo(id, { support: code }),
    isSessionsTabOpen: () => currentTab === 'sessions' && currentScreen === 'home',
    placeOf: (id) => { const s = stateOf(id); return { fp: book.findEntry(id)?.fp || '', night: s !== 'on', moon: s === 'off' }; },
    openSettings: (id) => { setTab('settings'); openTopic(id); },
    onState: (vm) => {
      const sig = vm.history.map((h) => h.id + '~' + h.name + '~' + h.ts).join('|');
      if (sig !== incomingSig) { incomingSig = sig; if (currentTab === 'sessions') renderIncoming(); }
      if (currentTab === 'settings') settingsNav();
    },
  });
  sessionsTab.hidden = false;
  $('v-home').classList.remove('solo');
  if (window.mydeskLook.get() !== 'auto') host.showLook();
  setTab(currentTab);
}).catch(() => { $('v-home').classList.add('solo'); });
document.fonts?.ready.then(() => { moveMark(true); markTopic(true); });

if ('serviceWorker' in navigator) {
  window.addEventListener('load', () => { navigator.serviceWorker.register('sw.js').catch(() => { /* ignore */ }); });
}
