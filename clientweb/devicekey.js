// Trusted-device keys, viewer side (docs/PROTOCOL_V2.md B3b).
// One ECDSA P-256 key pair per host ID, generated with WebCrypto as NON-extractable and kept
// in IndexedDB ("mydesk-device" database, "keys" store, key = host ID). The private key never
// leaves this browser profile. Without IndexedDB or WebCrypto every function degrades to
// "no device key" (null), and the caller then simply sends no device proof.
import { b64encode, b64decode, mdpDeriveID } from './mdp.js';

const DB_NAME = 'mydesk-device';
const STORE = 'keys';
const OPEN_TIMEOUT_MS = 4000;
const ID_RE = /^[1-9]\d{9}$/;
const ECDSA = { name: 'ECDSA', namedCurve: 'P-256' };
const SIGN = { name: 'ECDSA', hash: 'SHA-256' };
const enc = new TextEncoder();
const subtle = () => (globalThis.crypto && globalThis.crypto.subtle) || null;

/** ascii("MDP1 device") || TH: the exact bytes a device proof signs. */
export function deviceProofMessage(th) {
  const prefix = enc.encode('MDP1 device');
  const t = th instanceof Uint8Array ? th : new Uint8Array(th);
  const out = new Uint8Array(prefix.length + t.length);
  out.set(prefix, 0);
  out.set(t, prefix.length);
  return out;
}

/** Verify a device proof (b64 SPKI dpub, b64 raw r||s dsig) over TH. Never throws. */
export async function verifyDeviceProof(dpubB64, dsigB64, th) {
  const s = subtle();
  if (!s) return false;
  try {
    const sig = b64decode(dsigB64);
    if (sig.length !== 64) return false;
    const key = await s.importKey('spki', b64decode(dpubB64), ECDSA, false, ['verify']);
    return await s.verify(SIGN, key, sig, deviceProofMessage(th));
  } catch { return false; }
}

// ---------------------------------------------------------------- storage
// The store holds {priv: CryptoKey (non-extractable), pub: b64 SPKI, deviceId}. A CryptoKey can be
// stored in IndexedDB (structured clone keeps it non-extractable). Tests swap in a Map-backed store.

function reqP(req) {
  return new Promise((resolve, reject) => {
    req.onsuccess = () => resolve(req.result);
    req.onerror = () => reject(req.error || new Error('IndexedDB request failed'));
  });
}

function txDone(tx) {
  return new Promise((resolve, reject) => {
    tx.oncomplete = () => resolve();
    tx.onabort = tx.onerror = () => reject(tx.error || new Error('IndexedDB transaction failed'));
  });
}

let dbPromise = null;
function openDB() {
  if (dbPromise) return dbPromise;
  const idb = globalThis.indexedDB;
  if (!idb || typeof idb.open !== 'function') return Promise.reject(new Error('IndexedDB is not available'));
  dbPromise = new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('IndexedDB did not open')), OPEN_TIMEOUT_MS);
    let req;
    try { req = idb.open(DB_NAME, 1); } catch (e) { clearTimeout(timer); reject(e); return; }
    req.onupgradeneeded = () => { if (!req.result.objectStoreNames.contains(STORE)) req.result.createObjectStore(STORE); };
    req.onsuccess = () => {
      clearTimeout(timer);
      const db = req.result;
      db.onversionchange = () => { db.close(); dbPromise = null; };
      resolve(db);
    };
    req.onerror = () => { clearTimeout(timer); reject(req.error || new Error('IndexedDB open failed')); };
    req.onblocked = () => { clearTimeout(timer); reject(new Error('IndexedDB is blocked')); };
  });
  dbPromise.catch(() => { dbPromise = null; });
  return dbPromise;
}

const idbStore = {
  async get(id) {
    const db = await openDB();
    return reqP(db.transaction(STORE, 'readonly').objectStore(STORE).get(id));
  },
  /** Adds only if absent; resolves false when another tab stored a key first. Waits for the commit. */
  async add(id, rec) {
    const db = await openDB();
    const tx = db.transaction(STORE, 'readwrite');
    const r = tx.objectStore(STORE).add(rec, id);
    try { await txDone(tx); return true; } catch (e) {
      if ((r.error && r.error.name === 'ConstraintError') || (e && e.name === 'ConstraintError')) return false;
      throw e;
    }
  },
  async delete(id) {
    const db = await openDB();
    const tx = db.transaction(STORE, 'readwrite');
    tx.objectStore(STORE).delete(id);
    await txDone(tx);
  },
};

let store = idbStore;
/** Test hook: replace the storage backend ({get, add, delete}); pass null to restore IndexedDB. */
export function _setStore(s) { store = s || idbStore; pending.clear(); }

const pending = new Map();      // hostId -> in-flight getOrCreate promise (one key per host, even with double clicks)

function validRecord(r) {
  return !!(r && typeof r === 'object' && r.priv && typeof r.pub === 'string' && r.pub && typeof r.deviceId === 'string');
}

function handle(rec) {
  return {
    pubB64: rec.pub,
    deviceId: rec.deviceId,
    /** Sign bytes with the device key: raw r||s (64 bytes), base64. */
    async sign(bytes) { return b64encode(new Uint8Array(await subtle().sign(SIGN, rec.priv, bytes))); },
  };
}

/** Is it worth trying (WebCrypto + IndexedDB present)? A true answer can still fail later. */
export function available() {
  return !!(subtle() && (store !== idbStore || (globalThis.indexedDB && typeof globalThis.indexedDB.open === 'function')));
}

/** The existing key for this host, or null (none stored, or storage unavailable). Never creates one. */
export async function load(hostId) {
  if (!ID_RE.test(String(hostId)) || !available()) return null;
  try {
    const rec = await store.get(String(hostId));
    return validRecord(rec) ? handle(rec) : null;
  } catch { return null; }
}

/** The key for this host, created on first use. Null when keys can't be generated or stored. */
export function getOrCreate(hostId) {
  const id = String(hostId);
  if (!ID_RE.test(id) || !available()) return Promise.resolve(null);
  if (pending.has(id)) return pending.get(id);
  const p = (async () => {
    try {
      const old = await store.get(id);
      if (validRecord(old)) return handle(old);
      const s = subtle();
      const kp = await s.generateKey(ECDSA, false, ['sign', 'verify']);   // private key: non-extractable
      const pub = b64encode(new Uint8Array(await s.exportKey('spki', kp.publicKey)));
      const rec = { priv: kp.privateKey, pub, deviceId: await mdpDeriveID(pub), created: Date.now() };
      if (await store.add(id, rec)) return handle(rec);
      const won = await store.get(id);                                     // another tab was faster
      return validRecord(won) ? handle(won) : null;
    } catch { return null; }                                               // no storage: an unsaved key could never be trusted later
  })();
  pending.set(id, p);
  p.finally(() => { if (pending.get(id) === p) pending.delete(id); });
  return p;
}

/** Delete the key for this host (address book "Remove"). Never throws. */
export async function forget(hostId) {
  const id = String(hostId);
  pending.delete(id);
  if (!ID_RE.test(id) || !available()) return;
  try { await store.delete(id); } catch { /* nothing stored, or no storage */ }
}

/** {dpub, dsig, deviceId} for this handshake, or null. `create` = make a key if there is none yet. */
export async function proof(hostId, th, create = true) {
  const k = create ? await getOrCreate(hostId) : await load(hostId);
  if (!k) return null;
  try {
    return { dpub: k.pubB64, dsig: await k.sign(deviceProofMessage(th)), deviceId: k.deviceId };
  } catch { return null; }
}
