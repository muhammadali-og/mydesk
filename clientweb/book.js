// Address book (localStorage) and network settings (brokers, STUN, TURN). Pins are per device ID.
import { LS } from './util.js';
import { DEFAULT_BROKERS, DEFAULT_STUN } from './p2p.js';

const KEY = 'book';
const ID_RE = /^[1-9]\d{9}$/;

function load() {
  try {
    const a = JSON.parse(LS.get(KEY, '[]'));
    if (!Array.isArray(a)) return [];
    return a.filter((e) => e && ID_RE.test(String(e.id))).map((e) => ({
      id: String(e.id),
      alias: typeof e.alias === 'string' ? e.alias : '',
      host: typeof e.host === 'string' ? e.host : '',             // what the device called itself last
      pub: typeof e.pub === 'string' ? e.pub : '',
      fp: typeof e.fp === 'string' ? e.fp : '',
      lastConnected: Number(e.lastConnected) || 0,
      trustedUntil: parseTrustedUntil(e.trustedUntil),
      group: cleanGroup(e.group),
      macs: cleanMacs(e.macs),
    }));
  } catch { return []; }
}
export const cleanGroup = (v) => (typeof v === 'string' ? v.trim().slice(0, 40) : '');
const cleanMacs = (v) => (Array.isArray(v) ? v : []).filter((m) => /^[0-9a-f]{2}(:[0-9a-f]{2}){5}$/i.test(String(m))).slice(0, 4);
function save(list) { LS.set(KEY, JSON.stringify(list)); }

export function getBook() { return load(); }
export function findEntry(id) { return load().find((e) => e.id === id) || null; }

export function upsert(id, patch) {
  const list = load();
  let e = list.find((x) => x.id === id);
  if (!e) { e = { id, alias: '', host: '', pub: '', fp: '', lastConnected: 0, trustedUntil: null, group: '', macs: [] }; list.push(e); }
  Object.assign(e, patch);
  save(list);
  return e;
}
/** The name in the address book of a device that calls itself host now: a name the user gave it stays. */
export const aliasFor = (e, host) => (!e || !e.alias || e.alias === e.host ? host : e.alias);
/** Saved before the last name was kept: nobody knows whether the user chose this one. */
export const unsureName = (e, host) => !!e && !!e.alias && !e.host && e.alias !== host;
// ---------------------------------------------------------------- export / import
// Trust is not exported: it belongs to this device's own key, which never leaves it.
export function exportBook() {
  return JSON.stringify({ app: 'MyDesk', book: 1, devices: load().map(({ id, alias, group, pub, fp, macs }) => ({ id, alias, group, pub, fp, macs })) }, null, 2);
}

/** Merge an exported address book. What is already saved here wins, above all the pinned key. Returns how many entries are new. */
export function importBook(text) {
  let j;
  try { j = JSON.parse(text); } catch { throw new Error('This file is not a MyDesk address book.'); }
  if (!j || j.app !== 'MyDesk' || !Array.isArray(j.devices)) throw new Error('This file is not a MyDesk address book.');
  const list = load();
  let added = 0;
  for (const d of j.devices.slice(0, 1000)) {
    if (!d || !ID_RE.test(String(d.id))) continue;
    const id = String(d.id), alias = typeof d.alias === 'string' ? d.alias.slice(0, 64) : '';
    const old = list.find((e) => e.id === id);
    if (old) {
      old.alias = old.alias || alias;
      old.group = old.group || cleanGroup(d.group);
      if (!old.macs.length) old.macs = cleanMacs(d.macs);
      continue;
    }
    const pub = typeof d.pub === 'string' && d.pub.length < 1000 ? d.pub : '';
    list.push({ id, alias, host: '', group: cleanGroup(d.group), pub, fp: pub && typeof d.fp === 'string' ? d.fp.slice(0, 200) : '', macs: cleanMacs(d.macs), lastConnected: 0, trustedUntil: null });
    added++;
  }
  save(list);
  return added;
}

export function removeEntry(id) { save(load().filter((e) => e.id !== id)); }
export function clearPin(id) {
  const list = load();
  const e = list.find((x) => x.id === id);
  if (e) { e.pub = ''; e.fp = ''; e.trustedUntil = null; save(list); }   // trust was tied to the old key
}

// ---------------------------------------------------------------- trusted-device flag (PROTOCOL_V2 B3b)
// trustedUntil: unix seconds, 0 = no expiry, null = not trusted.

/** A host-sent `until` (or stored value) -> unix seconds >= 0, or null when not trusted / malformed. */
export function parseTrustedUntil(v) {
  return typeof v === 'number' && Number.isInteger(v) && v >= 0 && v <= 1e11 ? v : null;
}

/** True while a stored trustedUntil still lets this device connect without approval. */
export function trustActive(until, nowSec = Date.now() / 1000) {
  const u = parseTrustedUntil(until);
  return u !== null && (u === 0 || u > nowSec);
}

/** Set (until >= 0) or clear (anything else, e.g. -1 or null) the trusted flag of an existing entry. */
export function setTrusted(id, until) {
  const list = load();
  const e = list.find((x) => x.id === id);
  if (!e) return;
  e.trustedUntil = parseTrustedUntil(until);
  save(list);
}
export function recent(n = 5) {
  return load().filter((e) => e.lastConnected > 0).sort((a, b) => b.lastConnected - a.lastConnected).slice(0, n);
}

// ---------------------------------------------------------------- network settings
const lines = (text) => String(text || '').split(/\r?\n/).map((s) => s.trim()).filter(Boolean);

function validBroker(u) {
  try { const x = new URL(u); return (x.protocol === 'wss:' || x.protocol === 'ws:') && !!x.hostname; } catch { return false; }
}
function validStun(u) { return /^stuns?:[^\s/?#]+(:\d{1,5})?$/i.test(u); }

export function getBrokers() {
  const raw = LS.get('brokers', '');
  const l = lines(raw).filter(validBroker);
  return l.length ? l.slice(0, 8) : DEFAULT_BROKERS.slice();
}
export function getStun() {
  const raw = LS.get('stun', null);
  if (raw === null) return DEFAULT_STUN.slice();
  return lines(raw).filter(validStun).slice(0, 8);
}
export function getTurnText() { return LS.get('turn', ''); }

/** Returns validated TURN entries or throws Error with a user-facing message. */
export function parseTurn(text) {
  const t = String(text || '').trim();
  if (!t) return [];
  let a;
  try { a = JSON.parse(t); } catch { throw new Error('TURN servers: invalid JSON.'); }
  if (!Array.isArray(a) || a.length > 8) throw new Error('TURN servers: expected a JSON array (max 8 entries).');
  return a.map((s) => {
    if (!s || typeof s !== 'object') throw new Error('TURN servers: each entry must be an object.');
    const urls = (Array.isArray(s.urls) ? s.urls : [s.urls]);
    if (!urls.length || !urls.every((u) => typeof u === 'string' && /^turns?:[^\s/?#]+(:\d{1,5})?(\?transport=(udp|tcp))?$/i.test(u))) {
      throw new Error('TURN servers: "urls" must be turn: or turns: addresses.');
    }
    if (typeof s.username !== 'string' || typeof s.credential !== 'string') throw new Error('TURN servers: "username" and "credential" are required strings.');
    return { urls, username: s.username, credential: s.credential };
  });
}

export function getIceServers() {
  const out = [];
  const stun = getStun();
  if (stun.length) out.push({ urls: stun });
  try { out.push(...parseTurn(getTurnText())); } catch { /* ignore broken saved value */ }
  return out;
}

/** Save settings from the dialog. Returns '' on success or an error message. */
export function saveNetwork({ brokersText, stunText, turnText }) {
  const b = lines(brokersText);
  if (b.length > 8) return 'At most 8 brokers.';
  if (!b.every(validBroker)) return 'Brokers must be wss:// URLs, one per line.';
  const s = lines(stunText);
  if (s.length > 8 || !s.every(validStun)) return 'STUN servers must look like stun:host:port, one per line.';
  try { parseTurn(turnText); } catch (e) { return e.message; }
  if (b.length) LS.set('brokers', b.join('\n')); else LS.del('brokers');
  LS.set('stun', s.length ? s.join('\n') : 'none');   // 'none' = user disabled STUN
  if (String(turnText || '').trim()) LS.set('turn', String(turnText).trim()); else LS.del('turn');
  return '';
}
export const usesOwnServers = () => LS.get('brokers', '') !== '' || LS.get('stun', null) !== null || LS.get('turn', '') !== '';
export function resetNetwork() { LS.del('brokers'); LS.del('stun'); LS.del('turn'); }
export function getBrokersText() { return getBrokers().join('\n'); }
export function getStunText() { return getStun().join('\n'); }
