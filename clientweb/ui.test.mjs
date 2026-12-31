// Unit tests for the pure parts of hostbridge.js. Run: node ui.test.mjs
import assert from 'node:assert/strict';
import {
  fmtHostId, fmtDuration, countdownLeft, countdownFraction, onlineStatus, permSummary,
  validatePassword, viewModel, visibleTabs, desktopBridge, androidBridge, detectBridge, MIN_PASSWORD,
  normTrustDays, fmtExpiry, fmtLastUsed, trustOffer, retimeChoices, TRUST_OFF_HINT, TRUST_PROMPT_HINT, disconnectPrompt, TRUST_REQUEST_CHOICES, TRUST_SESSION_CHOICES, REMEMBER_DAYS_CHOICES, TRUST_ALWAYS_WARNING,
  supportCodeOf, fmtSupportCode,
} from './hostbridge.js';
import { qrMatrix } from './qr.js';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { b64decode, mdpDeriveID } from './mdp.js';
import { parseTrustedUntil, trustActive } from './book.js';
import * as devicekey from './devicekey.js';
import { deviceProofMessage, verifyDeviceProof } from './devicekey.js';

// ID formatting
assert.equal(fmtHostId('1234567890'), '1 234 567 890');
assert.equal(fmtHostId(' 1 234 567 890 '), '1 234 567 890');
assert.equal(fmtHostId('12345'), '1 234 5');
assert.equal(fmtHostId(''), '');
assert.equal(fmtHostId(null), '');

// durations and countdown
assert.equal(fmtDuration(5), '0:05');
assert.equal(fmtDuration(65), '1:05');
assert.equal(fmtDuration(3725), '1:02:05');
assert.equal(fmtDuration(-4), '0:00');
assert.equal(countdownLeft(10_000, 4_500), 6);
assert.equal(countdownLeft(10_000, 20_000), 0);
assert.equal(countdownFraction(15, 60), 0.25);
assert.equal(countdownFraction(5, 0), 0);
assert.equal(countdownFraction(90, 60), 1);

// online pill
assert.deepEqual(onlineStatus({ p2p: { brokers: 3, total: 3 } }), { kind: 'ok', text: 'Online' });
assert.equal(onlineStatus({ p2p: { brokers: 0, total: 3 } }).kind, 'warn');
assert.equal(onlineStatus({ p2p: { brokers: 0, total: 3 }, server: { error: 'x' } }).kind, 'bad');
assert.equal(onlineStatus({ server: { connected: true } }).text, 'Online');
assert.equal(onlineStatus(null).kind, 'bad');

// permissions + password
assert.deepEqual(permSummary({ input: true, clipboard: true, files: false }), ['Control', 'Clipboard']);
assert.deepEqual(permSummary({ input: true, admin: true }), ['Control', 'Administrator']);
assert.deepEqual([viewModel({}).admin, viewModel({}).unattendedAdmin], [null, null]);   // Android, older hosts: nothing shown
assert.deepEqual([viewModel({ admin: true, unattended_admin: false }).admin, viewModel({ admin: false }).admin, viewModel({ admin: true, unattended_admin: false }).unattendedAdmin], [true, false, false]);
assert.equal(viewModel({ sessions: [{ sid: 's', perm: { input: true, admin: true } }] }).sessions[0].perm.admin, true);   // changing another switch must not drop it
assert.deepEqual(permSummary({}), ['View only']);
assert.match(validatePassword('short', 'short'), /10/);
assert.match(validatePassword('longenough1', 'different11'), /match/);
assert.equal(validatePassword('x'.repeat(MIN_PASSWORD), 'x'.repeat(MIN_PASSWORD)), '');

// support codes: never confused with a password (10 characters or more)
assert.equal(supportCodeOf('k7qm-3xpd'), 'K7QM3XPD');
assert.equal(supportCodeOf(' K7QM 3XPD '), 'K7QM3XPD');
assert.equal(supportCodeOf('K7QM3XP0'), '');      // 0 is not used in codes
assert.equal(supportCodeOf('K7QM-3XPD-22'), '');
assert.equal(supportCodeOf('K7QM  3XPD'), '');    // ten characters: may be a password
assert.equal(supportCodeOf(null), '');
assert.equal(fmtSupportCode('K7QM3XPD'), 'K7QM-3XPD');

// QR code: this matrix was compared bit by bit with rsc.io/qr (version 6-L, mask 0)
assert.equal(createHash('sha256').update(qrMatrix('otpauth://totp/MyDesk:My%20PC?secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ&issuer=MyDesk')
  .map((r) => r.join('')).join('\n')).digest('hex'), 'd384a93367b932734f5b99021bd5fa1d1af8e40df03835e0a65ae17123838f5e');
assert.throws(() => qrMatrix('x'.repeat(135)));

// new host settings: missing on older hosts, not "off"
assert.deepEqual([viewModel({}).idleMinutes, viewModel({}).lockOnEnd, viewModel({}).totp, viewModel({}).support], [null, null, null, null]);
const vs = viewModel({ idle_minutes: 15, lock_on_end: true, totp: { enabled: true, backup_left: 7 }, support: { code: 'K7QM3XPD', expires_in: 60 } });
assert.deepEqual([vs.idleMinutes, vs.lockOnEnd, vs.totp, vs.support], [15, true, { enabled: true, backupLeft: 7 }, { code: 'K7QM3XPD', expiresIn: 60 }]);

// view model tolerates junk and normalises the Go schema
const vm = viewModel({
  version: '1.2', id: '1234567890', name: 'PC', fingerprint: 'ab:cd', password_set: true, interactive: false, managed: true,
  server: { error: 'boom' }, lan: { enabled: true, urls: ['http://192.168.1.2:8080', 5] },
  pending: [{ rid: 'r1', name: '', ip: '1.2.3.4', expires_in: 42 }, null, { name: 'no rid' }],
  sessions: [{ sid: 's1', name: 'Phone', since: 100, relay: true, perm: { input: 1, files: 0 } }, 'bad'],
  chat_seq: 7, p2p: { brokers: 2, total: 3 }, platform: { autostart: true },
});
assert.equal(vm.idText, '1 234 567 890');
assert.equal(vm.interactive, false);
assert.equal(vm.managed, true);
assert.deepEqual(vm.lanUrls, ['http://192.168.1.2:8080']);
assert.equal(vm.pending.length, 1);
assert.equal(vm.pending[0].name, 'Unknown device');
assert.equal(vm.pending[0].expiresIn, 42);
assert.equal(vm.sessions.length, 1);
assert.deepEqual(vm.sessions[0].perm, { input: true, clipboard: false, files: false, admin: false });
assert.equal(vm.platform.autostart, true);
assert.equal(vm.platform.capture, false);
const empty = viewModel(undefined);
assert.equal(empty.interactive, true);
assert.deepEqual(empty.sessions, []);

// tabs
assert.deepEqual(visibleTabs(false), ['home', 'book', 'settings']);
assert.deepEqual(visibleTabs(true), ['home', 'sessions', 'book', 'settings']);

// desktop bridge: right URLs, same-origin, no token
const calls = [];
const fakeFetch = async (url, opts) => { calls.push([url, opts]); return { ok: true, json: async () => ({ ok: true }) }; };
const d = desktopBridge(fakeFetch);
await d.getState(); await d.getChat(5); await d.respond('r 1', 'view'); await d.setPerm('s1', { input: true });
assert.equal(calls[0][0], '/ui/api/state');
assert.equal(calls[1][0], '/ui/api/chat?since=5');
assert.equal(calls[2][0], '/ui/api/pending/r%201');
assert.equal(JSON.parse(calls[2][1].body).action, 'view');
assert.equal(calls[3][0], '/ui/api/sessions/s1/perm');
assert.ok(calls.every(([, o]) => o.credentials === 'same-origin' && !('X-MyDesk-UI' in o.headers)));
const bad = desktopBridge(async () => ({ ok: false, status: 403, json: async () => ({ error: 'nope' }) }));
await assert.rejects(bad.getState(), /nope/);

// android bridge: JSON strings in and out, events
const log = [];
const native = {
  getState: () => JSON.stringify({ id: '1234567890' }),
  getChat: (since) => JSON.stringify({ messages: [], since }),
  call: (m, a) => { log.push([m, JSON.parse(a)]); return JSON.stringify({ ok: true }); },
};
const a = androidBridge(native);
assert.equal((await a.getState()).id, '1234567890');
assert.equal((await a.getChat(3)).since, 3);
await a.setHosting(true); await a.sendChat('s', 'hi'); await a.setOrientation('landscape');
assert.deepEqual(log, [['setHosting', { on: true }], ['sendChat', { sid: 's', text: 'hi' }], ['setOrientation', { mode: 'landscape' }]]);
assert.deepEqual(androidBridge({ corners: () => '[0,36,0,12]' }).corners(), [0, 36, 0, 12]);
for (const bad of [undefined, () => 'junk', () => '[1,2]', () => '[1,2,3,"x"]']) assert.equal(androidBridge({ corners: bad }).corners(), null);
let got = null;
const off = a.onEvent((e) => { got = e; });
globalThis.__mydeskHostEvent('{"type":"state"}');
assert.deepEqual(got, { type: 'state' });
off();

// the phone's round corners, and none known from an older app
assert.deepEqual([androidBridge({ corners: () => '[0,36,0,12]' }).corners(), androidBridge({ corners: () => '[1' }).corners(), a.corners()], [[0, 36, 0, 12], null, null]);
log.length = 0;
await a.setSession(true, 'PC'); await a.setSession(false);
assert.deepEqual(log, [['setSession', { on: true, name: 'PC' }], ['setSession', { on: false, name: '' }]]);

// detection order
globalThis.MyDeskAndroid = native;
assert.equal((await detectBridge()).kind, 'android');
globalThis.MyDeskHost = { kind: 'desktop', getState() {} };
assert.equal((await detectBridge()), globalThis.MyDeskHost);
delete globalThis.MyDeskHost; delete globalThis.MyDeskAndroid;
assert.equal(await detectBridge(), null);

// incoming history: only well-formed IDs survive, names are capped, junk entries are dropped
{
  const h = viewModel({ history: [
    { id: '1234567890', name: 'Phone', ts: 5, mode: 'interactive', view_only: true },
    { id: '0123456789', name: 'x'.repeat(100) },
    null, 'junk',
  ] }).history;
  assert.equal(h.length, 2);
  assert.deepEqual(h[0], { id: '1234567890', name: 'Phone', ts: 5, mode: 'interactive', viewOnly: true });
  assert.equal(h[1].id, '');                         // leading zero: not a MyDesk ID
  assert.equal(h[1].name.length, 64);
  assert.deepEqual(viewModel({}).history, []);
// update notice: only a well-formed version is kept; hosts without the field (Android) report none
assert.equal(viewModel({}).update, null);
assert.equal(viewModel({}).updateCheck, null);
assert.deepEqual(viewModel({ update: { version: '3.1.0', url: 'x', notes: 'a<b>' }, update_check: true }).update, { version: '3.1.0', notes: 'a<b>' });
assert.equal(viewModel({ update: { version: '<img>', notes: '' } }).update, null);
assert.equal(viewModel({ update_check: false }).updateCheck, false);
  assert.equal(viewModel({ platform: { captureMode: 'always' } }).platform.captureMode, 'always');
  assert.equal(viewModel({ platform: { captureMode: 'weird' } }).platform.captureMode, 'connect');
}

// ---------------------------------------------------------------- trusted devices (PROTOCOL_V2 B3b)
// host-side view model: trust settings, trusted list, device_id / trusted_until
{
  const t = viewModel({
    trust: { enabled: true, remember: true, remember_days: 90 },
    trusted: [
      { key: '0123456789ABCDEF', id: '1234567890', name: 'Phone', perm: { input: true, files: 1 }, added: 10, until: 0, last_used: 20, via: 'password' },
      { key: 'fedcba9876543210', id: 'nope', name: '', perm: null, added: -1, until: 1.5, last_used: 'x', via: 'evil' },
      { key: 'short', id: '1234567890' }, { key: '<b>0123456789abcd</b>' }, null, 'junk',
    ],
    pending: [{ rid: 'r1', device_id: '1234567890' }, { rid: 'r2', device_id: '' }, { rid: 'r3', device_id: '0123456789' }, { rid: 'r4' }],
    sessions: [
      { sid: 's1', device_id: '1234567890', trusted_until: 1700000000 },
      { sid: 's2', device_id: '1234567890', trusted_until: 0 },
      { sid: 's3', device_id: '', trusted_until: null },
      { sid: 's4' },
      { sid: 's5', trusted_until: -1 },
      { sid: 's6', trusted_until: '5' },
    ],
  });
  assert.deepEqual(t.trust, { supported: true, enabled: true, remember: true, rememberDays: 90 });
  assert.equal(t.trusted.length, 2);
  assert.deepEqual(t.trusted[0], {
    key: '0123456789abcdef', id: '1234567890', name: 'Phone', perm: { input: true, clipboard: false, files: true, admin: false },
    added: 10, until: 0, lastUsed: 20, via: 'password',
  });
  assert.deepEqual(t.trusted[1], {
    key: 'fedcba9876543210', id: '', name: 'Unknown device', perm: { input: false, clipboard: false, files: false, admin: false },
    added: 0, until: null, lastUsed: 0, via: '',
  });
  assert.deepEqual(t.pending.map((p) => p.deviceId), ['1234567890', '', '', '']);
  assert.deepEqual(t.sessions.map((x) => x.deviceId), ['1234567890', '1234567890', '', '', '', '']);
  assert.deepEqual(t.sessions.map((x) => x.trustedUntil), [1700000000, 0, null, null, null, null]);
  // an old host (no B3b) reports no trust object
  const old = viewModel({ sessions: [{ sid: 's' }] });
  assert.equal(old.trust.supported, false);
  assert.equal(old.trust.enabled, false);
  assert.equal(old.trust.rememberDays, 30);
  assert.deepEqual(old.trusted, []);
  assert.equal(viewModel({ trust: { remember_days: 0 } }).trust.rememberDays, 0);
  assert.equal(viewModel({ trust: { remember_days: 1 } }).trust.rememberDays, 30);   // 1 is not a remember choice
  assert.equal(viewModel({ trust: { remember_days: null } }).trust.rememberDays, 30);
}

// trust helpers
assert.deepEqual([0, 1, 7, 30, 90, -1, 2, '7', 'x', null, undefined].map(normTrustDays), [0, 1, 7, 30, 90, -1, 0, 7, 0, 0, 0]);
assert.deepEqual(TRUST_REQUEST_CHOICES.map((c) => c.days), [0, 1, 7, 30, -1]);
assert.equal(TRUST_REQUEST_CHOICES[0].days, 0);                                  // "Don't trust" is the default/first
assert.deepEqual(retimeChoices(0, true, 0).map((c) => c.days), [1, 7, 30, 90, -1]);             // no expiry yet: everything is less
assert.deepEqual(retimeChoices(10 * 86400, true, 0).map((c) => c.days), [1, 7]);
assert.equal(retimeChoices(10 * 86400, false, 0).length, TRUST_SESSION_CHOICES.length);
assert.ok(!TRUST_SESSION_CHOICES.some((c) => c.days === 0));                     // a session card can't "trust for 0"
assert.deepEqual(REMEMBER_DAYS_CHOICES.map((c) => c.days), [7, 30, 90, 0]);
assert.match(TRUST_ALWAYS_WARNING, /without asking/);
assert.equal(fmtExpiry(0, 100), 'Never expires');
assert.equal(fmtExpiry(100 + 5 * 86400 + 30, 100), 'Expires in 5 days');
assert.equal(fmtExpiry(100 + 30 * 3600, 100), 'Expires in 30 hours');
assert.equal(fmtExpiry(100 + 600, 100), 'Expires in 10 minutes');
assert.equal(fmtExpiry(100 + 30, 100), 'Expires in a minute');
assert.equal(fmtExpiry(50, 100), 'Expired');
assert.equal(fmtExpiry(null, 100), 'Expiry unknown');
assert.equal(fmtLastUsed(0, 100), 'Never used');
assert.equal(fmtLastUsed(90, 100), 'Last used just now');
assert.equal(fmtLastUsed(1e9 - 300, 1e9), 'Last used 5 min ago');
assert.equal(fmtLastUsed(1e9 - 7200, 1e9), 'Last used 2 h ago');
assert.equal(fmtLastUsed(1e9 - 3 * 86400, 1e9), 'Last used 3 d ago');

// host-side Disconnect of a trusted device also removes its trust: the prompt must say so
assert.equal(disconnectPrompt('Phone', false), 'Disconnect Phone?');
assert.ok(disconnectPrompt('Phone', true).startsWith('Disconnect Phone?\n\n'));
assert.match(disconnectPrompt('Phone', true), /stays trusted/);
assert.match(disconnectPrompt('Phone', true, true), /stop trusting/);
assert.equal(disconnectPrompt('', false), 'Disconnect this device?');

// which trust control to show: switched off = hint only (hosts refuse grants), no verified key = nothing
{
  const on = viewModel({ trust: { enabled: true } }).trust, off = viewModel({ trust: { enabled: false } }).trust;
  const legacy = viewModel({}).trust;
  assert.equal(trustOffer(on, '1234567890'), 'offer');
  // service mode: never offered in this window (only the PC's SYSTEM prompt grants trust)
  assert.equal(trustOffer(on, '1234567890', true), 'prompt');
  assert.equal(trustOffer(off, '1234567890', true), 'off');
  assert.equal(trustOffer(on, '', true), 'none');
  assert.match(TRUST_PROMPT_HINT, /prompt on this PC/);
  assert.equal(trustOffer(off, '1234567890'), 'off');
  assert.equal(trustOffer(on, ''), 'none');
  assert.equal(trustOffer(off, ''), 'none');
  assert.equal(trustOffer(legacy, '1234567890'), 'none');           // host without B3b
  assert.equal(trustOffer(null, '1234567890'), 'none');
  assert.equal(viewModel({ trust: {} }).trust.enabled, false);       // missing = off, never assumed on
  assert.match(TRUST_OFF_HINT, /off/);
}

// bridge errors reach the caller (the UI shows them and keeps the request answerable)
{
  const e1 = desktopBridge(async () => ({ ok: false, status: 409, json: async () => ({ error: 'Trusted devices are switched off in Settings' }) }));
  await assert.rejects(e1.respond('r1', 'accept', 7), /switched off/);
  await assert.rejects(e1.trustSession('s1', 7), /switched off/);
  const e2 = androidBridge({ getState: () => '{}', getChat: () => '{}', call: () => '{"error":"Trusted devices are switched off in Settings"}' });
  await assert.rejects(e2.trustSession('s1', 7), /switched off/);
  await assert.rejects(e2.respond('r1', 'view', 1), /switched off/);
}

// bridge routes for trust
{
  const c2 = [];
  const d2 = desktopBridge(async (url, opts) => { c2.push([url, opts.method, opts.body ? JSON.parse(opts.body) : undefined]); return { ok: true, json: async () => ({ ok: true }) }; });
  await d2.respond('r1', 'accept', 7);
  await d2.respond('r2', 'reject');
  await d2.respond('r3', 'view', -1);
  await d2.respond('r4', 'accept', 5);                     // not an allowed value -> don't trust
  await d2.trustSession('s/1', 30);
  await d2.untrust('0123456789abcdef');
  await d2.retrust('0123456789abcdef', 7);
  await d2.clearTrusted();
  await d2.saveSettings({ trust_enabled: true, trust_remember: false, trust_remember_days: 90 });
  assert.deepEqual(c2, [
    ['/ui/api/pending/r1', 'POST', { action: 'accept', trust_days: 7 }],
    ['/ui/api/pending/r2', 'POST', { action: 'reject', trust_days: 0 }],
    ['/ui/api/pending/r3', 'POST', { action: 'view', trust_days: -1 }],
    ['/ui/api/pending/r4', 'POST', { action: 'accept', trust_days: 0 }],
    ['/ui/api/sessions/s%2F1/trust', 'POST', { days: 30 }],
    ['/ui/api/trusted/0123456789abcdef/remove', 'POST', {}],
    ['/ui/api/trusted/0123456789abcdef/until', 'POST', { days: 7 }],
    ['/ui/api/trusted/clear', 'POST', {}],
    ['/ui/api/settings', 'POST', { trust_enabled: true, trust_remember: false, trust_remember_days: 90 }],
  ]);
  const l2 = [];
  const a2 = androidBridge({ getState: () => '{}', getChat: () => '{}', call: (m, a) => { l2.push([m, JSON.parse(a)]); return '{"ok":true}'; } });
  await a2.respond('r1', 'view', 1);
  await a2.respond('r2', 'reject');
  await a2.trustSession('s1', -1);
  await a2.untrust('0123456789abcdef');
  await a2.retrust('0123456789abcdef', 1);
  await a2.clearTrusted();
  assert.deepEqual(l2, [
    ['respond', { rid: 'r1', action: 'view', trust_days: 1 }],
    ['respond', { rid: 'r2', action: 'reject', trust_days: 0 }],
    ['trustSession', { sid: 's1', days: -1 }],
    ['untrust', { key: '0123456789abcdef' }],
    ['retrust', { key: '0123456789abcdef', days: 1 }],
    ['clearTrusted', {}],
  ]);
}

// viewer side: address-book trust flag
{
  assert.equal(parseTrustedUntil(0), 0);
  assert.equal(parseTrustedUntil(1700000000), 1700000000);
  assert.equal(parseTrustedUntil(-1), null);
  assert.equal(parseTrustedUntil('5'), null);
  assert.equal(parseTrustedUntil(1.5), null);
  assert.equal(parseTrustedUntil(undefined), null);
  assert.equal(trustActive(0, 1e9), true);                 // no expiry
  assert.equal(trustActive(2e9, 1e9), true);
  assert.equal(trustActive(1e9 - 1, 1e9), false);          // expired
  assert.equal(trustActive(null, 1e9), false);
  assert.equal(trustActive(-1, 1e9), false);
}

// viewer side: device proof format, pinned by docs/test-vectors.json "device_proof"
{
  const tv = JSON.parse(readFileSync(new URL('../docs/test-vectors.json', import.meta.url), 'utf8')).device_proof;
  const th = b64decode(tv.th);
  const msg = deviceProofMessage(th);
  assert.equal(new TextDecoder().decode(msg.subarray(0, 11)), 'MDP1 device');
  assert.equal(msg.length, 11 + th.length);
  assert.equal(b64decode(tv.dsig).length, 64);                      // raw r||s, not DER
  assert.equal(await verifyDeviceProof(tv.dpub, tv.dsig, th), true);
  assert.equal(await verifyDeviceProof(tv.dpub, tv.dsig_bad, th), false);
  const th2 = th.slice(); th2[0] ^= 1;
  assert.equal(await verifyDeviceProof(tv.dpub, tv.dsig, th2), false); // bound to this TH
  const key = await crypto.subtle.importKey('spki', b64decode(tv.dpub), { name: 'ECDSA', namedCurve: 'P-256' }, false, ['verify']);
  assert.equal(await crypto.subtle.verify({ name: 'ECDSA', hash: 'SHA-256' }, key, b64decode(tv.dsig), th), false); // no domain prefix: fails
  assert.equal(await verifyDeviceProof('junk', tv.dsig, th), false);
}

// viewer side: device keys (no IndexedDB in Node -> graceful null; a Map-backed store for the rest)
{
  assert.equal(await devicekey.getOrCreate('1234567890'), null);
  assert.equal(await devicekey.proof('1234567890', new Uint8Array(32)), null);
  await devicekey.forget('1234567890');                               // must not throw

  const mem = new Map();
  devicekey._setStore({
    get: async (id) => mem.get(id),
    add: async (id, rec) => { if (mem.has(id)) return false; mem.set(id, rec); return true; },
    delete: async (id) => { mem.delete(id); },
  });
  assert.equal(devicekey.available(), true);
  assert.equal(await devicekey.getOrCreate('bad id'), null);
  assert.equal(await devicekey.load('1234567890'), null);             // load never creates
  const [k1, k1b] = await Promise.all([devicekey.getOrCreate('1234567890'), devicekey.getOrCreate('1234567890')]);
  assert.ok(k1 && k1b);
  assert.equal(k1.pubB64, k1b.pubB64);                                 // one key per host, even when asked twice at once
  assert.equal(mem.size, 1);
  assert.equal(mem.get('1234567890').priv.extractable, false);        // the private key can never be exported
  assert.equal(k1.deviceId, await mdpDeriveID(k1.pubB64));
  assert.match(k1.deviceId, /^[1-9]\d{9}$/);
  const k2 = await devicekey.getOrCreate('2234567890');
  assert.notEqual(k2.pubB64, k1.pubB64);                               // per host: hosts can't link a viewer
  assert.equal((await devicekey.load('1234567890')).pubB64, k1.pubB64);

  const th = crypto.getRandomValues(new Uint8Array(32));
  const pr = await devicekey.proof('1234567890', th, false);
  assert.equal(pr.dpub, k1.pubB64);
  assert.equal(pr.deviceId, k1.deviceId);
  assert.equal(b64decode(pr.dsig).length, 64);
  assert.equal(await verifyDeviceProof(pr.dpub, pr.dsig, th), true);
  assert.equal(await verifyDeviceProof(k2.pubB64, pr.dsig, th), false);

  await devicekey.forget('1234567890');
  assert.equal(await devicekey.load('1234567890'), null);
  assert.equal(await devicekey.proof('1234567890', th, false), null);  // trusted sign-in never makes a new key
  const k3 = await devicekey.getOrCreate('1234567890');
  assert.notEqual(k3.pubB64, k1.pubB64);                               // a forgotten key is gone for good

  devicekey._setStore({ get: async () => undefined, add: async () => { throw new Error('quota'); }, delete: async () => {} });
  assert.equal(await devicekey.getOrCreate('3234567890'), null);       // can't store -> no key (it could never be trusted)
  devicekey._setStore(null);
}

// service mode switch (Windows): available only where the host can do it, error text bounded
{
  const off = viewModel({});
  assert.deepEqual(off.serviceSwitch, { available: false, busy: false, error: '' });
  const on = viewModel({ service_switch: { available: true, busy: true, error: 'x'.repeat(500) } });
  assert.equal(on.serviceSwitch.available, true);
  assert.equal(on.serviceSwitch.busy, true);
  assert.equal(on.serviceSwitch.error.length, 300);
  assert.equal(viewModel({ service_switch: { error: 42 } }).serviceSwitch.error, '');
  const calls = [];
  const fetchStub = async (url, init) => { calls.push([url, init.method, init.body]); return { ok: true, status: 202, json: async () => ({ ok: true }) }; };
  await desktopBridge(fetchStub).setServiceMode(1);
  assert.deepEqual(calls.at(-1), ['/ui/api/service', 'POST', '{"on":true}']);
}

// address book: export and import. What is saved here wins, above all the pinned key; trust never travels.
{
  const mem = new Map();
  globalThis.localStorage = { getItem: (k) => (mem.has(k) ? mem.get(k) : null), setItem: (k, v) => mem.set(k, v), removeItem: (k) => mem.delete(k) };
  const book = await import('./book.js');
  book.upsert('1234567890', { alias: 'Office', pub: 'KEY', fp: 'FP', trustedUntil: 0, group: 'Work', macs: ['00:11:22:33:44:55', 'junk'] });
  const file = book.exportBook();
  assert.ok(!file.includes('trusted'));
  assert.equal(book.importBook(file), 0);
  assert.equal(book.findEntry('1234567890').trustedUntil, 0);
  assert.equal(book.importBook(file.replace('KEY', 'EVIL')), 0);
  assert.equal(book.findEntry('1234567890').pub, 'KEY');
  // a device that was given a new name: the address book follows, unless the user named it
  assert.equal(book.aliasFor(null, 'PC'), 'PC');
  assert.equal(book.aliasFor({ alias: 'PC', host: 'PC' }, 'Studio'), 'Studio');
  assert.equal(book.aliasFor({ alias: 'Mum', host: 'PC' }, 'Studio'), 'Mum');
  assert.ok(book.unsureName({ alias: 'PC', host: '' }, 'Studio') && !book.unsureName({ alias: 'PC', host: '' }, 'PC') && !book.unsureName({ alias: 'Mum', host: 'PC' }, 'Studio') && !book.unsureName(null, 'PC'));
  mem.clear();
  assert.equal(book.importBook(file), 1);
  assert.deepEqual(book.findEntry('1234567890'), { id: '1234567890', alias: 'Office', host: '', pub: 'KEY', fp: 'FP', group: 'Work', macs: ['00:11:22:33:44:55'], lastConnected: 0, trustedUntil: null });
  assert.throws(() => book.importBook('{}'), /address book/);
  assert.throws(() => book.importBook('nope'), /address book/);
  // who can wake a device: online, trusted and not the sleeping one
  const { helpersFor } = await import('./wake.js');
  const d = (id, trustedUntil, lastConnected) => ({ id, pub: 'K', trustedUntil, lastConnected });
  const ids = helpersFor('1', [d('1', 0, 9), d('2', 0, 1), d('3', 0, 5), d('4', null, 9), d('5', 0, 9)], { 1: true, 2: true, 3: true, 4: true, 5: false }).map((e) => e.id);
  assert.deepEqual(ids, ['3', '2']);
}

// the viewer's touch gestures, on a stand-in page: what each one sends to the remote device
{
  const node = () => {
    const l = {}, cls = new Set();
    const classList = { add: (c) => cls.add(c), remove: (c) => cls.delete(c), contains: (c) => cls.has(c), toggle: (c, on = !cls.has(c)) => { if (on) cls.add(c); else cls.delete(c); } };
    return {
      l, children: [], style: { setProperty() {} }, classList, remove() {}, animate: () => ({}), dataset: {}, hidden: false, clientWidth: 1000, clientHeight: 600,
      addEventListener: (t, f) => { (l[t] ||= []).push(f); }, setAttribute() {}, appendChild() {}, focus() {}, blur() {}, play: async () => {},
      getContext: () => ({ fillRect() {}, clearRect() {}, drawImage() {} }), getBoundingClientRect: () => ({ left: 0, top: 0, right: 1000, bottom: 600, width: 1000, height: 600 }),
    };
  };
  const nodes = {}, frames = [], realInterval = globalThis.setInterval;
  globalThis.window = node();
  globalThis.document = Object.assign(node(), { getElementById: (id) => (nodes[id] ||= node()), createElement: node, body: node() });
  nodes.wrap = node(); nodes.wrap.kids = []; nodes.wrap.appendChild = (n) => nodes.wrap.kids.push(n);
  globalThis.requestAnimationFrame = (f) => frames.push(f);
  globalThis.setInterval = () => 0;                       // the statistics timer would keep this test running
  const v = await import('./viewer.js');
  globalThis.setInterval = realInterval;
  let sent = [], waiting = 0, at = 10_000;
  v.setSender((m) => { sent.push(m); return true; }, () => waiting);
  const fire = (type, pts, dt = 20) => {
    at += dt;
    const touches = pts.map(([clientX, clientY], identifier) => ({ clientX, clientY, identifier }));
    for (const f of nodes.stage.l[type]) f({ type, touches, timeStamp: at, preventDefault() {} });
  };
  const frame = () => { for (const f of frames.splice(0)) f(); };
  const said = () => { const r = sent.filter((m) => m.t !== 'mm' && m.t !== 'nop').map((m) => m.t + (m.b ?? '')).join(' '); sent = []; return r; };
  const tap = (ms = 80, slip = 0, gap = 1000) => { fire('touchstart', [[500, 300]], gap); if (slip) fire('touchmove', [[500 + slip, 300]], ms - 20); fire('touchend', [], slip ? 20 : ms); };

  v.setMode('touch');
  tap(); assert.equal(said(), 'click0');
  tap(80, 12); assert.equal(said(), 'click0');            // a tap that slips a little is still a tap
  tap(700); assert.equal(said(), 'click2');               // long press, by the events' own times: no timer ran here
  tap(700, 12); assert.equal(said(), 'click2');           // and a slip while lifting doesn't press the left button
  tap(400, 60); assert.equal(said(), 'md0 mu0');          // hold and move: drag
  tap(80, 60); assert.equal(said(), '');                  // a quick swipe is no click
  for (const end of ['touchend', 'touchcancel']) {
    fire('touchstart', [[480, 300]], 1000); fire('touchstart', [[480, 300], [540, 300]]); fire(end, [], 350);
    assert.equal(said(), end === 'touchend' ? 'click2' : '');   // two-finger tap; one the system took away does nothing
  }
  // the toolbar's right-click: exactly one, however it is made, and never left on without being visible
  for (const make of [() => tap(), () => tap(700), () => tap(80, 12)]) {
    v.setRightNext(true); make(); assert.equal(said(), 'click2'); assert.equal(v.isRightNext(), false);
    tap(); assert.equal(said(), 'click0');
  }
  v.setRightNext(true); tap(80, 60); assert.equal(said(), ''); assert.equal(v.isRightNext(), true);   // still waiting for its tap
  v.setUserViewOnly(true); assert.equal(v.isRightNext(), false); v.setUserViewOnly(false);
  v.setRightNext(true); v.suspend(); assert.equal(v.isRightNext(), false);
  // double-click: the second tap lands where the first did
  fire('touchstart', [[500, 300]], 1000); fire('touchend', []); fire('touchstart', [[510, 308]], 100); fire('touchend', []);
  assert.deepEqual(sent.map((m) => [m.t, m.x, m.y]), [['click', 0.5, 0.5], ['click', 0.5, 0.5]]); sent = [];
  // beside the picture, where the rest of an upright phone's screen is black, nothing is tapped, dragged or right-clicked
  for (const [x, y] of [[500, 700], [1100, 300]]) {
    fire('touchstart', [[x, y]], 1000); fire('touchend', [], 80); fire('touchstart', [[x, y]], 1000); fire('touchend', [], 700);
    fire('touchstart', [[x, y]], 1000); fire('touchmove', [[x, y - 60]], 400); fire('touchend', []);
    fire('touchstart', [[x, y]], 1000); fire('touchstart', [[x, y], [x + 40, y]]); fire('touchend', []);
    assert.equal(said(), '');
  }
  fire('touchstart', [[500, 606]], 1000); fire('touchend', [], 80); assert.deepEqual(sent.map((m) => [m.t, m.y]), [['click', 1]]); sent = [];
  v.setRightNext(true); fire('touchstart', [[500, 700]], 1000); fire('touchend', [], 80); assert.equal(v.isRightNext(), true); v.setRightNext(false);
  // trackpad: a tap clicks where the pointer is, two fingers and the toolbar make right-clicks
  v.setMode('trackpad');
  const wait180 = () => new Promise((r) => setTimeout(r, 200));
  tap(); assert.equal(said(), 'md0'); await wait180(); assert.equal(said(), 'mu0');
  // a finger that comes back at once and moves drags with the button still down; one that taps again double-clicks
  tap(); fire('touchstart', [[500, 300]], 100); fire('touchmove', [[540, 300]]); await wait180(); assert.equal(said(), 'md0'); fire('touchend', []); assert.equal(said(), 'mu0');
  tap(); fire('touchstart', [[500, 300]], 100); fire('touchend', []); assert.equal(said(), 'md0 mu0 click0'); await wait180(); assert.equal(said(), '');
  tap(80, 0, 100); fire('touchstart', [[500, 300]], 100); fire('touchmove', [[540, 300]]); fire('touchend', []); assert.equal(said(), 'md0 mu0');   // also soon after another
  tap(); fire('touchstart', [[500, 300]], 100); fire('touchcancel', []); assert.equal(said(), 'md0 mu0');
  tap(); fire('touchstart', [[500, 300]], 100); fire('touchstart', [[500, 300], [560, 300]]); assert.equal(said(), 'md0 mu0'); fire('touchcancel', []);
  tap(); v.setMode('touch'); assert.equal(said(), 'md0 mu0'); v.setMode('trackpad');
  tap(); v.suspend(); assert.equal(said(), 'md0'); await wait180(); assert.equal(said(), '');                 // the connection is gone: nothing to let go
  tap(700); assert.equal(said(), '');
  v.setRightNext(true); tap(); assert.equal(said(), 'click2'); assert.equal(v.isRightNext(), false);
  // one position per frame, the newest; fewer while the connection is full, and the last one before the button goes up
  v.setMode('touch');
  fire('touchstart', [[100, 300]], 1000); fire('touchmove', [[150, 300]], 400); frame(); sent = [];
  fire('touchmove', [[200, 300]]); fire('touchmove', [[300, 300]]); frame();
  assert.deepEqual(sent.map((m) => m.x), [0.3]); sent = [];
  waiting = 1e6;
  fire('touchmove', [[400, 300]]); frame(); assert.equal(sent.length, 0);
  fire('touchend', []); assert.deepEqual(sent.map((m) => [m.t, m.x]), [['mm', 0.4], ['mu', undefined]]);
  // presets can be told apart by what the host echoes, also by a host that allows 30 fps at most
  for (const k of Object.keys(v.QUALITY)) assert.equal(v.presetOf({ ...v.QUALITY[k], fps: 30 }), k);
  assert.equal(v.presetOf({ quality: 1, scale: 1 }), '');

  // the remote pointer: the mouse wears its shape; drawn on the picture for fingers, or when the remote side moves it
  globalThis.Image = class {};
  const ptr = nodes.wrap.kids.find((n) => n.className === 'remote-pointer' || n.alt === '') || nodes.wrap.kids[1];
  nodes.stage.contains = () => true;
  const mouse = (x, y) => { for (const f of window.l.mousemove) f({ clientX: x, clientY: y }); };
  waiting = 0; frame();
  v.handleHello({ w: 1000, h: 600, cursor: true, quality: 60, fps: 60, scale: 1 });
  assert.ok(sent.some((m) => m.t === 'cursor')); sent = [];
  const realNow = performance.now.bind(performance); let skew = 5000; performance.now = () => realNow() + skew;   // the last touch is long ago
  v.handleCursor({ t: 'cur', id: 7, png: 'AAAA', hx: 3, hy: 4 });
  v.handleCursorPos({ x: 0.5, y: 0.5 });
  assert.equal(ptr.hidden, false); assert.equal(ptr.style.transform, 'translate(497px,296px) scale(1)');
  mouse(100, 60);
  assert.equal(ptr.hidden, true); assert.match(nodes.wrap.style.cursor, /AAAA\) 3 4, default$/);
  frame(); v.handleCursorPos({ x: 0.2, y: 0.2 });
  assert.equal(ptr.hidden, false);                        // someone at the remote PC moved it
  mouse(200, 60); assert.equal(ptr.hidden, true);
  v.handleCursor({ t: 'cur', id: 0 }); assert.equal(nodes.wrap.style.cursor, '');
  v.handleCursor({ t: 'cur', id: 7 }); assert.match(nodes.wrap.style.cursor, /AAAA/);   // known by its id
  fire('touchstart', [[500, 300]], 1000); fire('touchend', []);
  assert.equal(ptr.hidden, false);
  // a mouse: every button is itself, also for an older host, and says which press is a click of its own
  frame(); sent = []; skew += 5000;
  const on = (o, type, e) => { for (const f of o.l[type]) f({ type, detail: 1, preventDefault() {}, ...e }); };
  const press = (button, detail = 1, x = 500, y = 300) => { on(nodes.stage, 'mousedown', { button, detail, clientX: x, clientY: y }); on(window, 'mouseup', { button }); };
  press(3); assert.equal(said(), 'combo');
  v.handleHello({ w: 1000, h: 600, cursor: true, sidebuttons: true }); sent = [];
  for (const b of [0, 1, 2, 3, 4]) { press(b); assert.equal(said(), `md${b} mu${b}`); }
  press(0); press(0, 2, 502, 301); press(0, 1, 502, 301);
  assert.deepEqual(sent.filter((m) => m.t !== 'mu').map((m) => m.new ?? m.x), [0.5, true, 0.5, false, 0.502, true]); sent = [];
  // a drag goes on to the edge when the mouse leaves the picture
  mouse(1200, 300); frame(); assert.equal(sent.length, 0);
  on(nodes.stage, 'mousedown', { button: 0, clientX: 900, clientY: 300 }); sent = []; mouse(1200, 300); on(window, 'mouseup', { button: 0 });
  assert.deepEqual(sent.map((m) => [m.t, m.x]), [['mm', 1], ['mu', undefined]]); frame(); sent = [];
  // Ctrl is let go when the keyboard goes elsewhere, and pressed again for the next click
  const keys = () => { const l = sent.filter((m) => m.k).map((m) => m.t + ' ' + m.k); sent = []; return l; };
  on(nodes.stage, 'keydown', { key: 'Control', ctrlKey: true }); on(nodes.stage, 'blur', {}); assert.deepEqual(keys(), ['kd Control', 'ku Control']);
  on(nodes.stage, 'mousedown', { button: 0, clientX: 500, clientY: 300, ctrlKey: true }); on(window, 'mouseup', { button: 0 });
  on(nodes.stage, 'keyup', { key: 'Control' }); on(nodes.stage, 'keyup', { key: 'PrintScreen' }); assert.deepEqual(keys(), ['kd Control', 'ku Control', 'key PrintScreen']);
  frame(); sent = []; performance.now = realNow;

  // the toolbar's right-click also with a long hold on the trackpad
  v.setMode('trackpad'); sent = [];
  v.setRightNext(true); tap(700); assert.equal(said(), 'click2'); assert.equal(v.isRightNext(), false);
  v.setMode('touch');

  // a Ctrl+V typed on the soft keyboard brings this device's clipboard along; no key when that failed
  let ready;
  v.setHooks({ beforePaste: async () => ready });
  const ctrlV = async () => { for (const f of nodes.kbd.l.keydown) f({ key: 'v', ctrlKey: true, preventDefault() {} }); await new Promise((r) => setTimeout(r, 160)); return said(); };
  assert.equal(await ctrlV(), 'combo');
  ready = false; assert.equal(await ctrlV(), '');
  // keys with a held modifier and F keys go to the other device, AltGr characters are text
  let kept = 0; sent = [];
  const kbdKey = (o) => { for (const f of nodes.kbd.l.keydown) f({ preventDefault() { kept++; }, getModifierState: () => !!o.altGr, ...o }); };
  kbdKey({ key: 'ArrowRight', shiftKey: true }); kbdKey({ key: 'F5' }); kbdKey({ key: 'é', ctrlKey: true, altKey: true, altGr: true });
  assert.equal(kept, 2); assert.deepEqual(sent[0], { t: 'combo', k: ['Shift', 'ArrowRight'] }); assert.ok(sent.slice(1).every((m) => (m.k || '').includes('F5')) && sent.length > 1); sent = [];

  // Android's Back closes the keyboard but not our field's focus: the height says so
  let blurred = 0;
  nodes.kbd.blur = () => { blurred++; document.activeElement = null; };
  const height = (h) => { nodes.app.clientHeight = h; v.layout(); };
  height(800); document.activeElement = nodes.kbd; height(600); height(450); height(500); assert.equal(blurred, 0);
  height(800); assert.equal(blurred, 1);
  height(800); assert.equal(blurred, 1);

  // the first picture is late: a key frame at 5 s, JPEG frames only at 20 s
  const realTimeout = globalThis.setTimeout, realClear = globalThis.clearTimeout;
  let timers = [], waits = [];
  globalThis.setTimeout = (f, ms, ...a) => { const t = { ms, go: () => f(...a) }; timers.push(t); return t; };
  globalThis.clearTimeout = (t) => { timers = timers.filter((x) => x !== t); };
  globalThis.MediaStream = class {};
  const next = () => { const t = timers.shift(); t.go(); return t.ms; };
  v.setHooks({ waiting: (on) => waits.push(on) });
  const hello = { t: 'hello', video: true, w: 1000, h: 600, quality: 60, fps: 60, scale: 1, monitors: [], monitor: 0 };
  const video = nodes.wrap.kids[0];
  const start = () => { v.reset(); v.setVideo({}, {}); sent = []; timers = []; waits = []; v.handleHello(hello); };
  start(); v.handleHello(hello); assert.equal(timers.length, 1);   // a repeated hello doesn't start the wait anew
  assert.equal(next(), 5000); assert.deepEqual([said(), waits.at(-1)], ['refresh', true]);
  assert.equal(next(), 15000); assert.deepEqual([said(), waits.at(-1)], ['novideo', false]);
  start(); next(); said(); video.videoWidth = 1000; next(); assert.equal(said(), '');   // it came in time

  // too weak a device: 30 fps, then a smaller picture, not on one bad second, and undone by a new connection
  const s = (got, decoded, dropped) => ({ got, decoded, dropped });
  assert.equal(v.fellBehind(s(0, 0, 0), s(60, 58, 1)), false);
  assert.equal(v.fellBehind(s(0, 0, 0), s(60, 40, 20)), true);
  assert.equal(v.fellBehind(s(60, 50, 0), s(120, 90, 0)), true);
  assert.equal(v.fellBehind(s(0, 0, 0), s(2, 0, 2)), false);       // a still screen says nothing
  assert.equal(v.fellBehind(s(0, 0, 0), {}), false);               // a browser that doesn't count them
  const timed = (o, time) => ({ ...o, time });
  assert.equal(v.fellBehind(timed(s(0, 0, 0), 0), timed(s(60, 40, 20), 0.1)), false);   // decoding is quick: they came in a bunch
  assert.equal(v.fellBehind(timed(s(0, 0, 0), 0), timed(s(60, 40, 20), 1)), true);
  assert.equal(v.fellBehind(timed(s(0, 0, 0), 0), timed(s(60, 48, 12), 0.58)), false);  // 12 ms each: could do more than 60
  assert.equal(v.fellBehind(timed(s(0, 0, 0), 0), timed(s(60, 48, 12), 1.7)), false);   // several at once, 35 ms each
  assert.equal(v.fellBehind(timed(s(0, 0, 0), 0), timed(s(60, 40, 20), 6)), true);      // several at once, and all of them late
  assert.equal(v.fellBehind({ ...s(0, 0, 0), lost: 1 }, { ...s(60, 40, 20), lost: 9 }), false);   // packets were lost: the network's doing
  assert.equal(v.fellBehind({ ...timed(s(0, 0, 0), 0), lost: 1 }, { ...timed(s(60, 40, 20), 1), lost: 2 }), true);    // but a decoder without a rest is too slow with or without them
  start(); sent = [];
  const bad = (n) => { for (let i = 0; i < n; i++) v.checkLag(s(0, 0, 0), s(60, 30, 30)); return sent.splice(0).map((m) => [m.fps, m.scale]); };
  assert.deepEqual(bad(2), []); v.checkLag(s(0, 0, 0), s(60, 60, 0));
  assert.deepEqual(bad(3), [[30, 1]]); assert.equal(v.qualityLabel(), 'Balanced, lowered for now');
  assert.deepEqual(bad(7), []); assert.deepEqual(bad(1), [[30, 0.75]]); assert.deepEqual(bad(8), [[30, 0.5]]); assert.deepEqual(bad(30), []);
  // it goes back up by itself, one step after each calm while; when that fails, the next try waits twice as long
  const good = (n, got = 60) => { for (let i = 0; i < n; i++) v.checkLag(s(0, 0, 0), s(got, got, 0)); return sent.splice(0).map((m) => [m.fps, m.scale]); };
  assert.deepEqual(good(20, 0), [[30, 0.75]]); assert.deepEqual(bad(8), [[30, 0.5]]);   // a screen at rest gets sharp again too
  assert.deepEqual(good(44), []); assert.deepEqual(good(1), [[30, 0.75]]);
  assert.deepEqual(good(45), [[30, 1]]); assert.deepEqual(good(45), [[60, 1]]);          // it held: no longer wait
  good(45); assert.deepEqual(bad(3), [[30, 1]]); assert.deepEqual(good(25), [[60, 1]]);  // and a later dip starts afresh
  v.resumed(); v.handleHello(hello); assert.equal(v.qualityLabel(), 'Balanced');
  sent = [];

  // a PC is moved by trackpad, a phone by touch, unless the user chose; a phone that can't be controlled gets no input
  const pc = { ...hello, cursor: true };
  v.handleHello(pc); v.setMode(''); v.handleHello(pc); assert.equal(v.getMode(), 'touch');                  // a touchscreen laptop
  globalThis.matchMedia = (q) => ({ matches: q === '(pointer: coarse)' });
  v.handleHello(pc); assert.equal(v.getMode(), 'trackpad');
  v.handleHello(hello); v.setMode(''); v.handleHello(hello); assert.equal(v.getMode(), 'touch');   // no pointer to see: an older phone app
  v.handleHello({ ...hello, touch: true }); assert.equal(v.getMode(), 'touch');
  v.setMode('trackpad'); v.handleHello(pc); v.setMode('touch'); v.handleHello({ ...hello, touch: true }); assert.equal(v.getMode(), 'trackpad');
  v.handleHello(pc); assert.equal(v.getMode(), 'touch'); delete globalThis.matchMedia;
  // a phone at the other end: a swipe is a finger that moves there, and the keys are its own
  const swipe = (ms) => { sent = []; fire('touchstart', [[500, 300]], 1000); fire('touchmove', [[500, 200]], ms); frame(); fire('touchend', []); return said(); };
  v.setMode('touch'); assert.equal(swipe(60), ''); assert.equal(nodes.phoneRow.hidden, true); assert.equal(nodes.modRow.hidden, false);
  v.handleHello({ ...hello, touch: true }); v.setMode('touch'); assert.equal(swipe(60), 'md0 mu0'); assert.equal(swipe(400), 'md0 mu0');
  assert.equal(nodes.phoneRow.hidden, false); assert.equal(nodes.modRow.hidden, true); assert.equal(nodes.fnRow.hidden, true);
  v.setUserViewOnly(true); assert.equal(swipe(60), ''); v.setUserViewOnly(false);
  // with the trackpad a phone gets a pointer to aim with, and whole taps: a press that waits for its release would be a long one
  const ours = nodes.wrap.kids.find((n) => n.className === 'remote-pointer');
  const late = () => { const t = timers.find((x) => x.ms === 180); clearTimeout(t); t?.go(); };
  assert.equal(ours.hidden, true); v.setMode('trackpad'); assert.equal(ours.hidden, false); sent = [];
  tap(); assert.equal(said(), ''); late(); assert.deepEqual(sent.map((m) => m.t + (m.n ?? '')), ['click1']); sent = [];
  tap(); fire('touchstart', [[500, 300]], 100); fire('touchend', []); late(); assert.deepEqual(sent.filter((m) => m.t !== 'mm' && m.t !== 'nop').map((m) => m.t + m.n), ['click2']); sent = [];
  tap(); fire('touchstart', [[500, 300]], 100); fire('touchmove', [[540, 300]]); late(); assert.equal(said(), 'md0'); fire('touchend', []); assert.equal(said(), 'mu0');
  v.setMode('touch'); assert.equal(ours.hidden, true); v.handleHello(pc);
  assert.equal(v.isViewOnly(), false); v.handleHello({ ...hello, noinput: 'off' }); assert.equal(v.isViewOnly(), true);
  v.handleHello(hello); assert.equal(v.isViewOnly(), false);

  // the pointer is as large as in the picture, never tiny; while Windows draws it into the picture there is no second one
  const arrow = nodes.wrap.kids.find((n) => n.className === 'remote-pointer');
  globalThis.Image ||= class {};
  const place = (w, h, m) => { nodes.stage.clientWidth = nodes.app.clientWidth = w; nodes.stage.clientHeight = nodes.app.clientHeight = h; v.handleHello(m); v.layout(); };
  place(960, 540, { ...hello, w: 1920, h: 1080, monitors: [{ i: 0, w: 1920, h: 1080 }] });
  v.handleCursor({ id: 5, png: 'x', hx: 4, hy: 2 }); v.handleCursorPos({ x: 0.5, y: 0.5 });
  assert.equal(arrow.style.transform, 'translate(478px,269px) scale(0.5)');
  place(192, 400, { ...hello, w: 1920, h: 1080, monitors: [{ i: 0, w: 1920, h: 1080 }] });
  assert.match(arrow.style.transform, /scale\(0\.4\)$/);
  assert.equal(nodes.wrap.style.transform, 'translate(0px,146px) scale(1)');
  globalThis.matchMedia = (q) => ({ matches: q === '(pointer: coarse)' }); v.setMode('trackpad');   // held in the hand: the picture on top, the trackpad below
  assert.equal(nodes.wrap.style.transform, 'translate(0px,0px) scale(1)'); v.setMode('touch'); delete globalThis.matchMedia;
  v.handleCursor({ id: 5, drawn: true }); assert.equal(arrow.hidden, true); assert.equal(nodes.wrap.style.cursor, 'none');
  v.handleCursor({ id: 5 }); assert.equal(arrow.hidden, false); assert.match(nodes.wrap.style.cursor, /^url/);
  sent = [];

  // nobody looks for 10 s: one frame a second, unless it is being recorded
  const look = (hidden) => { document.hidden = hidden; for (const f of document.l.visibilitychange) f(); };
  timers = []; look(true); assert.equal(next(), 10000); assert.equal(sent.pop().fps, 1);
  look(false); assert.equal(sent.pop().fps, 60);
  look(true); look(false); assert.equal(sent.length, 0);
  v.setHooks({ recording: () => true }); look(true); next(); assert.equal(sent.length, 0); look(false);
  // the host sends the picture in this window's size, pixel by pixel; asked once when the window changes
  v.setHooks({ recording: () => false });
  const size = (w, h) => { nodes.stage.clientWidth = w; nodes.stage.clientHeight = h; timers = []; v.layout(); while (timers.length) next(); };
  const fits = { ...hello, fit: true, res: true, w: 1920, h: 1080, monitors: [{ i: 0, w: 1920, h: 1080 }] };
  size(1920, 1017); start(); v.handleHello(fits);
  size(1920, 1017); assert.deepEqual(sent.filter((m) => m.t === 'cfg').map((m) => Math.round(m.scale * 1920)), [1808]); sent = [];
  v.handleHello({ ...fits, w: 1808, h: 1016, scale: 1808 / 1920 });
  assert.equal(nodes.wrap.style.width, '1808px'); assert.equal(nodes.wrap.style.height, '1016px');
  assert.equal(nodes.wrap.style.transform, 'translate(56px,1px) scale(1)');
  size(1920, 1017); size(1919, 1017); assert.equal(sent.length, 0);          // it is right already
  size(1920, 1080); assert.equal(sent.pop().scale, 1); assert.equal(sent.length, 0);
  // match my window: asked for in pixels, again after a resize; a slightly larger window gets a border, not a blown up picture
  size(1920, 1017); sent = []; v.setMatch(true); assert.deepEqual(sent.pop(), { t: 'res', w: 1920, h: 1017 });
  const small = { ...fits, w: 1600, h: 900, monitors: [{ i: 0, w: 1600, h: 900 }] };
  v.handleHello(small); v.handleMatch({ on: true }); size(1920, 1017);
  assert.equal(nodes.wrap.style.width, '1600px'); assert.equal(v.isMatched(), true); assert.equal(sent.filter((m) => m.t === 'res').length, 0);
  size(1300, 800); assert.deepEqual(sent.find((m) => m.t === 'res'), { t: 'res', w: 1300, h: 800 });
  v.resumed(); sent = []; v.handleHello(small); assert.ok(sent.some((m) => m.t === 'res'));   // the host undid it with the old connection
  const two = { ...small, monitors: [small.monitors[0], { i: 1, w: 1600, h: 900 }] };        // back on the first monitor: not that one
  v.handleHello({ ...two, monitor: 1 }); v.resumed(); sent = []; v.handleHello(two); assert.ok(sent.some((m) => m.t === 'mon') && !sent.some((m) => m.t === 'res'));
  v.handleHello({ ...two, monitor: 1 }); assert.ok(sent.some((m) => m.t === 'res'));
  v.handleMatch({ on: false }); assert.equal(v.isMatched(), false); sent = []; size(1200, 800); assert.ok(!sent.some((m) => m.t === 'res'));
  // each remote device keeps its own settings; a new one gets what was set for all of them before
  localStorage.setItem('mydesk.quality', 'high');
  const visit = (id, h) => { v.reset(); v.setDevice(id); sent = []; v.handleHello(h); return sent.filter((m) => ['cfg', 'mon', 'res'].includes(m.t)).map((m) => m.t + (m.i ?? m.quality ?? '')).join(' '); };
  const both = { ...fits, monitors: [fits.monitors[0], { i: 1, w: 1920, h: 1080 }] };
  assert.equal(visit('1111111111', both), 'cfg85'); assert.equal(v.stepMonitor(1), 2); assert.equal(v.stepMonitor(-1), 2); v.setMatch(true); v.setStretch(true); v.remember('sound', false);
  assert.equal(visit('2222222222', both), 'cfg85'); assert.equal(v.isStretched(), false); assert.equal(v.remembered('sound', true), true);
  assert.equal(visit('1111111111', both), 'mon1 cfg85'); assert.equal(v.isStretched(), true); assert.equal(v.remembered('sound', true), false);
  sent = []; v.handleHello({ ...both, monitor: 1 }); assert.ok(sent.some((m) => m.t === 'res'));                       // that screen is matched again
  assert.equal(visit('1111111111', { ...fits, res: false }), 'cfg85');                                                // one screen now, and no other sizes
  v.forgetDevice('1111111111'); assert.equal(visit('1111111111', both), 'cfg85');
  assert.equal(visit('3333333333', fits), 'cfg85'); assert.equal(v.stepMonitor(1), 0);
  localStorage.setItem('mydesk.view.4444444444', 'null'); assert.equal(visit('4444444444', fits), 'cfg85');
  localStorage.removeItem('mydesk.quality'); start(); v.setDevice('5555555555'); v.handleHello(fits);
  // extra-sharp text: asked for with each hello, laid over the video, taken away where the screen changed
  const layer = nodes.wrap.kids.find((n) => n.className === 'remote-fine');
  sent = []; v.handleHello({ ...fits, fine: true }); assert.deepEqual(sent.filter((m) => m.t === 'fine'), [{ t: 'fine', on: true }]);
  globalThis.createImageBitmap = async () => ({ close() {} });
  const tiles = (w, ...at) => { const b = new DataView(new ArrayBuffer(12 + 13 * at.length)); b.setUint8(0, 1); b.setUint8(1, 2); b.setUint16(6, w, true); b.setUint16(8, 1080, true); b.setUint16(10, at.length, true);
    at.forEach(([x, y], i) => { const o = 12 + 13 * i; b.setUint16(o, x, true); b.setUint16(o + 2, y, true); b.setUint16(o + 4, 64, true); b.setUint16(o + 6, 64, true); b.setUint32(o + 8, 1, true); }); return new Uint8Array(b.buffer); };
  const settle = () => new Promise((r) => setImmediate(() => setImmediate(r)));
  assert.equal(layer.hidden, true); v.handleFrame(tiles(1920, [0, 0], [64, 0])); await settle(); assert.equal(layer.hidden, false);
  assert.ok(sent.some((m) => m.t === 'ack'));
  v.handleFine({ clear: [[0, 0, 64, 64]] }); await settle(); assert.equal(layer.hidden, false);
  v.handleFine({ clear: [[64, 0, 128, 128]] }); await settle(); assert.equal(layer.hidden, true);
  v.handleFrame(tiles(1600, [0, 0])); await settle(); assert.equal(layer.hidden, true);   // of a size the picture no longer has
  const shown = async () => { v.handleHello({ ...fits, fine: true }); v.handleFrame(tiles(1920, [0, 0])); await settle(); assert.equal(layer.hidden, false); };
  await shown(); v.handleHello({ ...fits, video: false }); assert.equal(layer.hidden, true);  // the host went back to JPEG frames
  await shown(); v.reset(); assert.equal(layer.hidden, true);                                 // never over another PC's screen
  v.handleHello({ ...fits, fine: true });
  sent = []; v.setFine(false); assert.deepEqual(sent, [{ t: 'fine', on: false }]);
  // zoomed in: the host's rounded sizes must not make it ask for another one again and again
  const big = { ...fits, monitors: [{ i: 0, w: 2560, h: 1440 }] }, even = (n) => Math.round(n) & ~1;
  nodes.stage.getBoundingClientRect ||= () => ({ left: 0, top: 0 });
  for (let z = 1.01; z < 1.6; z += 0.01) {
    size(936, 779); v.resetView(); v.handleHello({ ...big, w: 936, h: 526, scale: 936 / 2560 });
    for (const f of nodes.stage.l.wheel) f({ ctrlKey: true, deltaY: -100 * Math.log(z), clientX: 400, clientY: 300, preventDefault() {} });
    let asks = 0;
    for (let i = 0; i < 6; i++) { sent = []; while (timers.length) next(); const c = sent.filter((m) => m.t === 'cfg').pop(); if (!c) break; asks++; v.handleHello({ ...big, w: even(2560 * c.scale), h: even(1440 * c.scale), scale: c.scale }); }
    assert.ok(asks <= 1, 'zoom ' + z.toFixed(2) + ': asked ' + asks + ' times');
  }
  v.reset();
  globalThis.setTimeout = realTimeout; globalThis.clearTimeout = realClear;
}

// the place of the picture on a phone with round corners, where a word being composed is typed, the delay, the session's own keys
{
  const v = await import('./viewer.js');
  const none = [0, 0, 0, 0], r = [40, 40, 40, 40], box = (...a) => { const b = v.safeBox(...a); return [b.x, b.y, b.w, b.h].map(Math.round); };
  assert.deepEqual(box(1000, 600, 16 / 9, none, none), [0, 0, 1000, 600]);                 // a PC: all of it
  assert.deepEqual(box(412, 915, 16 / 9, none, r), [0, 40, 412, 835]);                    // upright: down out of the corners, full width
  assert.deepEqual(box(915, 412, 16 / 9, none, r), [40, 0, 835, 412]);                    // sideways: nothing lost, there is room at the sides
  assert.deepEqual(box(915, 412, 20 / 9, none, r), [12, 12, 891, 388]);                   // the phone's own shape: a little smaller
  assert.deepEqual(box(915, 412, 16 / 9, [50, 0, 0, 0], none), [50, 0, 865, 412]);        // a cutout on one side
  assert.deepEqual(box(412, 915, 16 / 9, [0, 60, 0, 0], r), [0, 60, 412, 815]);
  assert.deepEqual(box(412, 915, 16 / 9, none, r, true), [12, 12, 388, 891]);             // filled: the largest that clears the corners
  assert.deepEqual(box(30, 30, 1, [40, 40, 0, 0], none), [0, 0, 30, 30]);                 // too small for any of it

  const d = (a, b, f) => { const x = v.typedDiff(a, b, f); return [x.back, x.text]; };
  assert.deepEqual(d('', 'h'), [0, 'h']); assert.deepEqual(d('hel', 'hell'), [0, 'l']); assert.deepEqual(d('hello', 'hello'), [0, '']);
  assert.deepEqual(d('teh', 'the'), [2, 'he']); assert.deepEqual(d('helo', 'hell'), [1, 'l']); assert.deepEqual(d('hel', 'he'), [1, '']); assert.deepEqual(d('hel', ''), [3, '']);
  assert.deepEqual(d('hello', 'Hello'), [5, 'Hello']); assert.deepEqual(d('nihao', '你好'), [5, '你好']); assert.deepEqual(d('하', '한'), [1, '한']);
  assert.deepEqual(d('a\u{1F600}', 'a\u{1F601}'), [1, '\u{1F601}']);                        // one Backspace takes the whole character
  assert.deepEqual(d('hel', 'hell', 3), [0, 'l']); assert.deepEqual(d('hel', 'Hello', 3), [0, 'lo']);   // the caret was moved: what stands elsewhere stays
  assert.deepEqual(d('hell', 'Help', 3), [1, 'p']); assert.deepEqual(d('hel', 'Hell', 2), [0, 'l']); assert.deepEqual(d('hel', 'he', 3), [1, '']); assert.deepEqual(d('hel', 'Hi', 3), [0, '']);

  let p = v.answered(null, 1, 30); assert.equal(p.rtt, 30);
  p = v.answered(p, 2, 260); p = v.answered(p, 2, 260); p = v.answered(p, 2, 260); assert.equal(p.rtt, 30);   // one late answer, read three times
  p = v.answered(p, 3, 400); assert.equal(p.rtt, 260); p = v.answered(p, 4, 0); assert.equal(p.rtt, 260); assert.equal(v.answered(null, 0, 0), null);

  const k = (o) => v.shortcutOf({ ctrlKey: true, altKey: true, shiftKey: true, ...o });
  assert.equal(k({ key: 'S', code: 'KeyS' }), 's'); assert.equal(k({ key: 'Ś', code: 'KeyS' }), 's'); assert.equal(k({ key: 'ArrowLeft', code: 'ArrowLeft' }), 'arrowleft');
  assert.equal(k({ key: 'O', code: 'KeyS' }), 'o'); assert.equal(k({ key: 'S', code: 'KeyS', altKey: false }), '');
}

// what a stutter comes from, and what is remembered of it
{
  const info = await import('./info.js');
  const h = { new: 50, sent: 45, want: 50, enc: 15, held: 0, cpu: 40 }, s = { fps: 45, rtt: 30, base: 25, loss: 0, behind: false, quiet: 0, host: h };
  assert.equal(info.judge(s), 'good');
  assert.equal(info.judge({ ...s, host: null }), 'good');
  assert.equal(info.judge({ ...s, fps: 0, host: { ...h, new: 0, sent: 0, want: 0, cpu: 100, held: 90 } }), 'still');
  assert.equal(info.judge({ ...s, loss: 0.05 }), 'net');
  assert.equal(info.judge({ ...s, rtt: 400 }), 'net');
  assert.equal(info.judge({ ...s, rtt: 260, base: 240 }), 'good');               // far away, but steady
  assert.equal(info.judge({ ...s, host: { ...h, held: 40 } }), 'net');
  assert.equal(info.judge({ ...s, fps: 12, host: { ...h, want: 60, sent: 12, cpu: 99 } }), 'there');
  assert.equal(info.judge({ ...s, fps: 28, host: { ...h, new: 28, want: 60, sent: 28, enc: 60, cpu: 12 } }), 'heavy');   // the graphics chip is full
  for (const [what, x] of [['24 fps film, resting chip', { new: 24, want: 24, sent: 24, enc: 41, cpu: 5 }], ['typing', { new: 8, want: 8, sent: 8, enc: 42, cpu: 5 }], ['film at 95 % load', { new: 24, want: 24, sent: 24, cpu: 95 }],
    ['an older host', { new: 24, want: 0, sent: 24, enc: 45, cpu: 95 }]]) assert.equal(info.judge({ ...s, fps: x.sent, host: { ...h, ...x } }), 'good', what);
  assert.equal(info.judge({ ...s, fps: 20, host: { ...h, want: 60, sent: 20, held: 60 } }), 'net');              // left out because the link is full
  assert.equal(info.judge({ ...s, fps: 20, host: { ...h, want: 60, sent: 60 } }), 'here');
  assert.equal(info.judge({ ...s, loss: 0.05, behind: true }), 'net');                                         // lost packets cause dropped pictures too
  assert.equal(info.judge({ ...s, behind: true, rtt: 900 }), 'here');
  assert.equal(info.judge({ ...s, rtt: 900, host: { ...h, cpu: 99 } }), 'there');  // a busy PC answers late: not the internet
  assert.equal(info.judge({ ...s, rtt: 900, hot: true }), 'here');
  assert.equal(info.judge({ ...s, loss: 0.05, host: { ...h, cpu: 99 } }), 'net');
  assert.equal(info.judge({ ...s, quiet: 3 }), 'silent');
  info.reset();
  const slow = { ...s, kbs: 100, rtt: 900 }, ok = { ...s, kbs: 100 }, t = 1_000_000;
  info.onStat({ ...h, est: 5000, hw: true });
  info.sample({ ...ok, loss: 0.2 }, t - 9000); assert.equal(info.label(), 'Measuring…'); info.reset();   // the start is always rough
  info.onStat({ ...h, est: 5000, hw: true }); info.sample(ok, t); assert.equal(info.label(), 'Good');
  for (let i = 0; i < 8; i++) { info.sample(i % 2 ? ok : slow, t + 100 + i); assert.equal(info.label(), 'Good'); }
  info.sample(slow, t + 1000); info.sample(slow, t + 2000); info.sample(ok, t + 3000);
  assert.equal(info.history().length, 0); assert.equal(info.label(), 'Good');    // two bad seconds are no problem
  for (let i = 4; i < 9; i++) info.sample(slow, t + i * 1000);
  assert.equal(info.label(), 'Slow internet'); assert.match(info.history()[0][1], /^Slow internet, 5 s$/);
  for (let i = 0; i < 2; i++) info.sample(ok, t + 8100 + i); assert.equal(info.label(), 'Slow internet');
  info.onStat({ ...h, new: 1 }); info.sample(ok, t + 8200); assert.equal(info.label(), 'Good');   // a screen at rest is as good as a moving one
  assert.match(info.cause(t + 9000), /^Slow internet just before/); assert.equal(info.cause(t + 60000), '');
  info.note('lost', t + 9000); info.resumed(); assert.equal(info.history().length, 2); assert.equal(info.label(), 'Measuring…');
  for (let i = 0; i < 6; i++) info.sample({ ...ok, kbs: 0 }, t + 20000 + i * 1000);
  assert.equal(info.label(), 'Good');                                             // an old host sends no statistics: silence means nothing
}

// updates of the Android app: started here, followed in its state
{
  const log = [];
  const b = androidBridge({ call: (m, json) => { log.push([m, JSON.parse(json)]); return JSON.stringify({ started: true }); } });
  await b.checkUpdate(); await b.installUpdate(); await b.setUpdateCheck(0);
  assert.deepEqual(log, [['checkUpdate', {}], ['installUpdate', {}], ['setUpdateCheck', { on: false }]]);
  assert.equal(viewModel({}).updateState, null);
  assert.deepEqual(viewModel({ update_state: { busy: true, progress: 130, checked: 5 } }).updateState, { busy: true, progress: 100, error: '', checked: 5, checkError: '' });
}

// saving a file on the phone: in parts, after the question old phones ask, and dropped when a part fails
{
  let asked = 0, full = false, parts = [], log = [];
  const b = androidBridge({ call(method, json) {
    const a = JSON.parse(json);
    log.push(method);
    if (method === 'saveBegin') return JSON.stringify(asked++ ? { id: 7 } : { asking: true });
    if (method === 'saveData') { if (full) return JSON.stringify({ error: 'disk full' }); assert.equal(a.id, 7); parts.push(Buffer.from(a.data, 'base64')); }
    return JSON.stringify(method === 'saveEnd' ? { where: 'Downloads' } : { ok: true });
  } });
  const data = Buffer.alloc(600_000, 'mydesk');
  assert.equal(await b.saveFile(new Blob([data]), 'a.bin'), 'Downloads');
  assert.equal(parts.length, 3); assert.ok(Buffer.concat(parts).equals(data));
  full = true;
  await assert.rejects(b.saveFile(new Blob([data]), 'a.bin'), /disk full/);
  assert.equal(log.at(-1), 'saveDrop');
}

// Settings, Look: kept, forgotten again, set before the first picture, and nothing breaks without storage
{
  const { runInNewContext } = await import('node:vm'), code = (await import('node:fs')).readFileSync(new URL('look.js', import.meta.url), 'utf8');
  const start = (store) => {
    const root = { dataset: {} }, metas = [{ media: '(prefers-color-scheme: light)' }, { media: '(prefers-color-scheme: dark)' }], window = {};
    const localStorage = { getItem: (k) => { if (!store) throw new Error('blocked'); return store[k] ?? null; }, setItem: (k, v) => { if (!store) throw new Error('blocked'); store[k] = v; }, removeItem: (k) => { delete store[k]; } };
    runInNewContext(code, { window, localStorage, document: { documentElement: root, querySelectorAll: () => metas } });
    return { look: window.mydeskLook, root, bars: () => metas.map((m) => m.media) };
  };
  const store = {}, a = start(store);
  assert.deepEqual([a.look.get(), a.root.dataset.look], ['auto', undefined]);
  a.look.set('night'); assert.deepEqual([a.look.get(), a.root.dataset.look, ...a.bars()], ['night', 'night', 'not all', 'all']);
  assert.equal(start(store).root.dataset.look, 'night');
  a.look.set('auto'); assert.deepEqual([store['mydesk.look'], a.root.dataset.look, a.bars()[0]], [undefined, undefined, '(prefers-color-scheme: light)']);
  assert.equal(start({ 'mydesk.look': 'purple' }).look.get(), 'auto');
  const b = start(null); b.look.set('day'); assert.equal(b.root.dataset.look, 'day');
}

console.log('ui.test.mjs: all passed');
