// Unit tests for the pure parts of hostbridge.js. Run: node ui.test.mjs
import assert from 'node:assert/strict';
import {
  fmtHostId, fmtDuration, countdownLeft, countdownFraction, onlineStatus, permSummary,
  validatePassword, viewModel, visibleTabs, desktopBridge, androidBridge, detectBridge, MIN_PASSWORD,
  normTrustDays, fmtExpiry, fmtLastUsed, trustOffer, TRUST_OFF_HINT, TRUST_PROMPT_HINT, disconnectPrompt, TRUST_REQUEST_CHOICES, TRUST_SESSION_CHOICES, REMEMBER_DAYS_CHOICES, TRUST_ALWAYS_WARNING,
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
assert.deepEqual(onlineStatus({ p2p: { brokers: 3, total: 3 } }), { kind: 'ok', text: 'Online · 3/3 brokers' });
assert.equal(onlineStatus({ p2p: { brokers: 0, total: 3 } }).kind, 'warn');
assert.equal(onlineStatus({ p2p: { brokers: 0, total: 3 }, server: { error: 'x' } }).kind, 'bad');
assert.equal(onlineStatus({ server: { connected: true } }).text, 'Online');
assert.equal(onlineStatus(null).kind, 'bad');

// permissions + password
assert.deepEqual(permSummary({ input: true, clipboard: true, files: false }), ['Control', 'Clipboard']);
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
assert.deepEqual(vm.sessions[0].perm, { input: true, clipboard: false, files: false });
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
await a.setHosting(true); await a.sendChat('s', 'hi');
assert.deepEqual(log, [['setHosting', { on: true }], ['sendChat', { sid: 's', text: 'hi' }]]);
let got = null;
const off = a.onEvent((e) => { got = e; });
globalThis.__mydeskHostEvent('{"type":"state"}');
assert.deepEqual(got, { type: 'state' });
off();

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
    key: '0123456789abcdef', id: '1234567890', name: 'Phone', perm: { input: true, clipboard: false, files: true },
    added: 10, until: 0, lastUsed: 20, via: 'password',
  });
  assert.deepEqual(t.trusted[1], {
    key: 'fedcba9876543210', id: '', name: 'Unknown device', perm: { input: false, clipboard: false, files: false },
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
  await d2.clearTrusted();
  await d2.saveSettings({ trust_enabled: true, trust_remember: false, trust_remember_days: 90 });
  assert.deepEqual(c2, [
    ['/ui/api/pending/r1', 'POST', { action: 'accept', trust_days: 7 }],
    ['/ui/api/pending/r2', 'POST', { action: 'reject', trust_days: 0 }],
    ['/ui/api/pending/r3', 'POST', { action: 'view', trust_days: -1 }],
    ['/ui/api/pending/r4', 'POST', { action: 'accept', trust_days: 0 }],
    ['/ui/api/sessions/s%2F1/trust', 'POST', { days: 30 }],
    ['/ui/api/trusted/0123456789abcdef/remove', 'POST', {}],
    ['/ui/api/trusted/clear', 'POST', {}],
    ['/ui/api/settings', 'POST', { trust_enabled: true, trust_remember: false, trust_remember_days: 90 }],
  ]);
  const l2 = [];
  const a2 = androidBridge({ getState: () => '{}', getChat: () => '{}', call: (m, a) => { l2.push([m, JSON.parse(a)]); return '{"ok":true}'; } });
  await a2.respond('r1', 'view', 1);
  await a2.respond('r2', 'reject');
  await a2.trustSession('s1', -1);
  await a2.untrust('0123456789abcdef');
  await a2.clearTrusted();
  assert.deepEqual(l2, [
    ['respond', { rid: 'r1', action: 'view', trust_days: 1 }],
    ['respond', { rid: 'r2', action: 'reject', trust_days: 0 }],
    ['trustSession', { sid: 's1', days: -1 }],
    ['untrust', { key: '0123456789abcdef' }],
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
  mem.clear();
  assert.equal(book.importBook(file), 1);
  assert.deepEqual(book.findEntry('1234567890'), { id: '1234567890', alias: 'Office', pub: 'KEY', fp: 'FP', group: 'Work', macs: ['00:11:22:33:44:55'], lastConnected: 0, trustedUntil: null });
  assert.throws(() => book.importBook('{}'), /address book/);
  assert.throws(() => book.importBook('nope'), /address book/);
  // who can wake a device: online, trusted and not the sleeping one
  const { helpersFor } = await import('./wake.js');
  const d = (id, trustedUntil, lastConnected) => ({ id, pub: 'K', trustedUntil, lastConnected });
  const ids = helpersFor('1', [d('1', 0, 9), d('2', 0, 1), d('3', 0, 5), d('4', null, 9), d('5', 0, 9)], { 1: true, 2: true, 3: true, 4: true, 5: false }).map((e) => e.id);
  assert.deepEqual(ids, ['3', '2']);
}

console.log('ui.test.mjs: all passed');
