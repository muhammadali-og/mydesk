// Live presence dots: one shared MQTT connection to the first working broker, subscribed to
// mydesk/v1/p/<id> (retained "1" = online, spec section 2). Reconnects with backoff.
import { mqttConnect } from './mqtt.js';

const PREFIX = 'mydesk/v1/p/';
const ID_RE = /^[1-9]\d{9}$/;

/**
 * @param {{getBrokers:()=>string[], onUpdate:(online:Record<string,boolean>)=>void}} opts
 */
export function createPresence({ getBrokers, onUpdate }) {
  let ids = [];
  let running = false;
  let gen = 0;                     // invalidates old connection loops
  let client = null;
  let subscribed = new Set();
  let online = {};
  let backoff = 1000;
  let retryTimer = null;

  const emit = () => { try { onUpdate({ ...online }); } catch { /* ignore */ } };

  function onMessage(topic, payload) {
    if (!topic.startsWith(PREFIX)) return;
    const id = topic.slice(PREFIX.length);
    if (!subscribed.has(id)) return;
    const on = payload.length === 1 && payload[0] === 0x31;       // ascii "1"
    if (online[id] !== on) { online[id] = on; emit(); }
  }

  async function syncSubs(my) {
    if (!client || my !== gen) return;
    const fresh = ids.filter((id) => !subscribed.has(id));
    if (!fresh.length) return;
    for (let i = 0; i < fresh.length; i += 50) {
      const part = fresh.slice(i, i + 50);
      await client.subscribe(part.map((id) => PREFIX + id));
      if (my !== gen) return;
      for (const id of part) subscribed.add(id);
    }
  }

  async function run(my) {
    const brokers = getBrokers();
    for (const url of brokers) {
      if (my !== gen) return;
      try {
        const c = await mqttConnect(url, {
          timeoutMs: 8000,
          onMessage,
          onClose: () => { if (my === gen) { client = null; scheduleRetry(my); } },
        });
        if (my !== gen) { c.close(); return; }
        client = c;
        subscribed = new Set();
        backoff = 1000;
        await syncSubs(my);
        return;
      } catch { /* try the next broker */ }
    }
    if (my === gen) scheduleRetry(my);
  }

  function scheduleRetry(my) {
    if (my !== gen || !running) return;
    clearTimeout(retryTimer);
    online = {};
    emit();
    retryTimer = setTimeout(() => { if (my === gen) run(my); }, backoff);
    backoff = Math.min(backoff * 2, 30000);
  }

  return {
    /** Start (or update the watched set of) presence tracking. */
    start(list) {
      const next = [...new Set(list.filter((id) => ID_RE.test(id)))].slice(0, 200);
      ids = next;
      for (const k of Object.keys(online)) if (!next.includes(k)) delete online[k];
      if (running) {
        emit();                                                    // whoever starts it again wants to hear what is known
        syncSubs(gen).catch(() => {});
        return;
      }
      if (!next.length) return;
      running = true;
      backoff = 1000;
      run(++gen);
    },
    stop() {
      running = false;
      gen++;
      clearTimeout(retryTimer);
      if (client) { client.close(); client = null; }
      subscribed = new Set();
      online = {};
    },
    /** Drop and re-establish the connection (e.g. after changing brokers). */
    restart() {
      const list = ids;
      this.stop();
      this.start(list);
    },
  };
}
