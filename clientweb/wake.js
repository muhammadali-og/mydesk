// Wake a sleeping PC: this device sends the wake-up packet itself if it can, and asks trusted devices
// that are online to send it in their networks (docs/PROTOCOL_V2.md B4a "wake").
import { mdpDecodeJSON, INNER_JSON } from './mdp.js';
import { connectP2P } from './p2p.js';
import * as book from './book.js';
import * as devicekey from './devicekey.js';

const HELPERS = 3;
const STEP_MS = 15000;

/** Online devices that let us in without asking anyone, most recently used first. */
export function helpersFor(id, entries, online) {
  return entries
    .filter((e) => e.id !== id && online[e.id] && e.pub && book.trustActive(e.trustedUntil))
    .sort((a, b) => b.lastConnected - a.lastConnected).slice(0, HELPERS);
}

/** One short session with a helper: sign in with the device key, send the packets, say goodbye. */
async function askHelper(helper, macs, name) {
  const abort = new AbortController();
  const timer = setTimeout(() => abort.abort(), STEP_MS);
  let hs = null;
  try {
    hs = await connectP2P(helper.id, { pinnedPub: helper.pub, name, brokers: book.getBrokers(), iceServers: book.getIceServers(), signal: abort.signal });
    const dp = await devicekey.proof(helper.id, hs.th, false);
    if (!dp || !hs.hello.auth || hs.hello.auth.device !== true) return false;
    return await new Promise((resolve) => {
      let left = 0, ok = false;
      const done = (v) => { clearTimeout(give); resolve(v); };
      const give = setTimeout(() => done(ok), STEP_MS);
      hs.channel.onclose = () => done(ok);
      hs.channel.onmessage = (inner, data) => {
        if (inner !== INNER_JSON) return;
        const m = mdpDecodeJSON(data);
        if (m.t === 'auth_fail') done(false);
        if (m.t === 'hello' && !left) {
          if (m.wake !== true) { done(false); return; }
          left = macs.length;
          // the host allows one packet a second
          macs.forEach((mac, i) => setTimeout(() => hs.channel.sendJSON({ t: 'wake', mac }).catch(() => {}), i * 1100));
        }
        if (m.t === 'woke') { ok = ok || m.ok === true; if (--left <= 0) done(ok); }
      };
      hs.channel.sendJSON({ t: 'auth', mode: 'device', dpub: dp.dpub, dsig: dp.dsig }).catch(() => done(false));
    });
  } catch { return false; } finally {
    clearTimeout(timer);
    if (hs) { try { await Promise.race([hs.channel.sendJSON({ t: 'bye', reason: 'user' }), new Promise((r) => setTimeout(r, 500))]); } catch { /* closing anyway */ } hs.close(); }
  }
}

/** Resolves to the names of the devices that sent the packet; throws when there is nobody to ask. */
export async function wake(entry, { online, local, name }) {
  const by = [];
  if (local) {
    for (const mac of entry.macs) { try { await local(mac); by[0] = 'this device'; } catch { /* no network here */ } }
  }
  const helpers = helpersFor(entry.id, book.getBook(), online);
  if (!helpers.length && !by.length) throw new Error('Nobody can wake it: none of your other trusted devices is online.');
  for (const h of helpers) if (await askHelper(h, entry.macs.slice(0, 4), name)) by.push(h.alias || h.id);
  return by;
}
