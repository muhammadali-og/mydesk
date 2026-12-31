// Live presence dots: mydesk/v1/p/<id> (retained "1" = online, spec section 2) on every broker. A device tells each of
// them by itself and one of them may be out of date, so it is online when any says so, and offline only when none does.
import { mqttConnect } from './mqtt.js';

const PREFIX = 'mydesk/v1/p/';
const ID_RE = /^[1-9]\d{9}$/;
const REACH_MS = 4000, ANSWER_MS = 1500;       // how long a broker may take until the others decide without it

/**
 * @param {{getBrokers:()=>string[], onUpdate:(online:Record<string,boolean>)=>void}} opts
 */
export function createPresence({ getBrokers, onUpdate, connect = mqttConnect }) {
  let ids = [];
  let links = [];                              // one per broker
  let told = '';

  function stateOf(id) {
    let off = false, open = false;
    for (const l of links) {
      if (l.known[id]) return true;
      if (l.known[id] === false) off = true; else if (Date.now() < l.waitUntil) open = true;
    }
    return off && !open ? false : undefined;
  }
  function emit(always) {
    const online = {};
    for (const id of ids) { const s = stateOf(id); if (s !== undefined) online[id] = s; }
    const now = JSON.stringify(online);
    if (!always && now === told) return;
    told = now;
    try { onUpdate(online); } catch { /* ignore */ }
  }
  const live = (l) => links.includes(l);
  function wait(l, ms) {
    l.waitUntil = Date.now() + ms;
    clearTimeout(l.waitTimer);
    l.waitTimer = setTimeout(emit, ms + 20);
  }

  async function subscribe(l) {
    const fresh = ids.filter((id) => !l.asked.has(id));
    for (let i = 0; l.client && i < fresh.length; i += 50) {
      const part = fresh.slice(i, i + 50);
      for (const id of part) l.asked.add(id);
      await l.client.subscribe(part.map((id) => PREFIX + id));
    }
    if (fresh.length && live(l)) wait(l, ANSWER_MS);
  }

  function lost(l) {
    if (!live(l)) return;
    if (l.client) wait(l, REACH_MS); else l.waitUntil = 0;       // one that worked until now is given time to come back
    l.client = null; l.known = {}; l.asked = new Set();
    emit();
    clearTimeout(l.retry);
    l.retry = setTimeout(() => run(l), l.backoff);
    l.backoff = Math.min(l.backoff * 2, 30000);
  }

  async function run(l) {
    if (!live(l)) return;
    wait(l, REACH_MS);
    try {
      const c = await connect(l.url, {
        timeoutMs: 8000,
        onMessage: (topic, payload) => {
          const id = topic.startsWith(PREFIX) ? topic.slice(PREFIX.length) : '';
          if (!live(l) || !l.asked.has(id)) return;
          l.known[id] = payload.length === 1 && payload[0] === 0x31;       // ascii "1"
          emit();
        },
        onClose: () => lost(l),
      });
      if (!live(l)) { c.close(); return; }
      l.client = c;
      await subscribe(l);
      l.backoff = 1000;
    } catch { const c = l.client; lost(l); if (c) c.close(); }
  }

  return {
    /** Start (or update the watched set of) presence tracking. */
    start(list) {
      ids = [...new Set(list.filter((id) => ID_RE.test(id)))].slice(0, 200);
      if (links.length) {
        emit(true);                                                // whoever starts it again wants to hear what is known
        for (const l of links) subscribe(l).catch(() => {});
        return;
      }
      if (!ids.length) return;
      links = getBrokers().map((url) => ({ url, client: null, known: {}, asked: new Set(), waitUntil: 0, waitTimer: 0, retry: 0, backoff: 1000 }));
      for (const l of links) run(l);
    },
    stop() {
      const old = links;
      links = [];
      told = '';
      for (const l of old) { clearTimeout(l.retry); clearTimeout(l.waitTimer); if (l.client) l.client.close(); }
    },
  };
}
