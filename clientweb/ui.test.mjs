// Unit tests for the pure parts of hostbridge.js. Run: node ui.test.mjs
import assert from 'node:assert/strict';
import {
  fmtHostId, fmtDuration, countdownLeft, countdownFraction, onlineStatus, permSummary,
  validatePassword, viewModel, visibleTabs, desktopBridge, androidBridge, detectBridge, MIN_PASSWORD,
} from './hostbridge.js';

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
  assert.equal(viewModel({ platform: { captureMode: 'always' } }).platform.captureMode, 'always');
  assert.equal(viewModel({ platform: { captureMode: 'weird' } }).platform.captureMode, 'connect');
}

console.log('ui.test.mjs: all passed');
