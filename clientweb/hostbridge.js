// HostBridge: how the one MyDesk UI talks to "this device" when it is also a host.
// Browser: no bridge (client only). Windows app: same-origin /ui/api (the Go side injects auth).
// Android app: window.MyDeskAndroid (JSON strings in/out) + window.__mydeskHostEvent for push events.
// Everything above the "pure helpers" block is free of DOM access so ui.test.mjs can import it in Node.

// ---------------------------------------------------------------- pure helpers
/** "1234567890" -> "1 234 567 890" */
export function fmtHostId(id) {
  const d = String(id == null ? '' : id).replace(/\D/g, '');
  if (!d) return '';
  return (d.slice(0, 1) + ' ' + d.slice(1).replace(/(\d{3})(?=\d)/g, '$1 ')).trim();
}

/** Seconds -> "m:ss" or "h:mm:ss". */
export function fmtDuration(sec) {
  const s0 = Math.max(0, Math.floor(Number(sec) || 0));
  const h = Math.floor(s0 / 3600), m = Math.floor((s0 % 3600) / 60), s = s0 % 60;
  const p = (n) => String(n).padStart(2, '0');
  return h ? h + ':' + p(m) + ':' + p(s) : m + ':' + p(s);
}

/** Seconds left until `deadlineMs` (epoch ms), never negative. */
export function countdownLeft(deadlineMs, nowMs) {
  return Math.max(0, Math.ceil((deadlineMs - nowMs) / 1000));
}

/** Fraction of the countdown still remaining, 0..1. */
export function countdownFraction(left, total) {
  if (!(total > 0)) return 0;
  return Math.min(1, Math.max(0, left / total));
}

/** Online pill: {kind:'ok'|'warn'|'bad', text}. */
export function onlineStatus(state) {
  const s = state || {};
  const srv = s.server || {};
  const p2p = s.p2p || {};
  const on = Number(p2p.brokers) || 0, total = Number(p2p.total) || 0;
  if (on > 0) return { kind: 'ok', text: 'Online · ' + on + '/' + total + ' brokers' };
  if (srv.connected) return { kind: 'ok', text: 'Online' };
  if (total > 0 && !srv.error) return { kind: 'warn', text: 'Connecting…' };
  return { kind: 'bad', text: 'Offline' };
}

/** Session permissions -> display chips. */
export function permSummary(perm) {
  const p = perm || {};
  const out = [];
  if (p.input) out.push('Control');
  else out.push('View only');
  if (p.clipboard) out.push('Clipboard');
  if (p.files) out.push('Files');
  return out;
}

/** Validate a new unattended password pair. Returns an error string or ''. */
export const MIN_PASSWORD = 10;
export function validatePassword(pw, confirm) {
  const a = String(pw == null ? '' : pw);
  if (a.length < MIN_PASSWORD) return 'Use at least ' + MIN_PASSWORD + ' characters.';
  if (a !== String(confirm == null ? '' : confirm)) return 'The two passwords do not match.';
  return '';
}

/** Normalise any bridge's state JSON to a predictable shape the UI can render without guards. */
export function viewModel(raw) {
  const s = raw && typeof raw === 'object' ? raw : {};
  const srv = s.server && typeof s.server === 'object' ? s.server : {};
  const lan = s.lan && typeof s.lan === 'object' ? s.lan : {};
  const plat = s.platform && typeof s.platform === 'object' ? s.platform : {};
  const str = (v) => (typeof v === 'string' ? v : '');
  const pending = (Array.isArray(s.pending) ? s.pending : [])
    .filter((p) => p && typeof p === 'object' && p.rid)
    .map((p) => ({ rid: String(p.rid), name: str(p.name) || 'Unknown device', ip: str(p.ip), expiresIn: Math.max(0, Number(p.expires_in) || 0) }));
  const sessions = (Array.isArray(s.sessions) ? s.sessions : [])
    .filter((x) => x && typeof x === 'object' && x.sid)
    .map((x) => {
      const perm = x.perm && typeof x.perm === 'object' ? x.perm : {};
      return {
        sid: String(x.sid), name: str(x.name) || 'Unknown device', ip: str(x.ip), since: Number(x.since) || 0, relay: !!x.relay,
        perm: { input: !!perm.input, clipboard: !!perm.clipboard, files: !!perm.files },
      };
    });
  const history = (Array.isArray(s.history) ? s.history : [])
    .filter((h) => h && typeof h === 'object')
    .slice(0, 30)
    .map((h) => {
      const id = String(h.id == null ? '' : h.id).replace(/\D/g, '');
      return {
        id: /^[1-9]\d{9}$/.test(id) ? id : '', name: str(h.name).slice(0, 64) || 'Unknown device',
        ts: Number(h.ts) || 0, mode: str(h.mode), viewOnly: !!h.view_only,
      };
    });
  return {
    version: str(s.version),
    id: String(s.id || '').replace(/\D/g, ''),
    idText: fmtHostId(s.id),
    name: str(s.name),
    fingerprint: str(s.fingerprint),
    online: onlineStatus(s),
    serverError: str(srv.error),
    passwordSet: !!s.password_set,
    interactive: s.interactive !== false,
    managed: !!s.managed,
    lanUrls: lan.enabled && Array.isArray(lan.urls) ? lan.urls.filter((u) => typeof u === 'string') : [],
    pending, sessions, history,
    chatSeq: Number(s.chat_seq) || 0,
    platform: {
      capture: !!plat.capture, accessibility: !!plat.accessibility, hosting: !!plat.hosting,
      batteryExempt: !!plat.batteryExempt, autostart: !!plat.autostart, service: !!plat.service,
      captureMode: plat.captureMode === 'always' ? 'always' : 'connect',
      // a key being present tells the UI the platform reports it (so "unknown" is not shown as "off")
      has: Object.keys(plat),
    },
  };
}

/** Tab ids visible for a given bridge. */
export function visibleTabs(hasHost) {
  return hasHost ? ['home', 'sessions', 'book', 'settings'] : ['home', 'book', 'settings'];
}

// ---------------------------------------------------------------- bridges
function parseJSON(v) {
  if (typeof v === 'string') { try { return v === '' ? {} : JSON.parse(v); } catch { throw new Error('Bad response from the host'); } }
  return v == null ? {} : v;
}

export function desktopBridge(fetchFn) {
  const f = fetchFn || ((...a) => globalThis.fetch(...a));
  const api = async (method, path, body) => {
    const opts = { method, credentials: 'same-origin', cache: 'no-store', headers: {} };
    if (body !== undefined) { opts.headers['Content-Type'] = 'application/json'; opts.body = JSON.stringify(body); }
    const r = await f('/ui/api' + path, opts);
    let j = {};
    try { j = await r.json(); } catch { /* empty body */ }
    if (!r.ok || (j && j.error)) throw new Error((j && j.error) || 'HTTP ' + r.status);
    return j;
  };
  return {
    kind: 'desktop',
    getState: () => api('GET', '/state'),
    getChat: (since) => api('GET', '/chat?since=' + encodeURIComponent(Number(since) || 0)),
    sendChat: (sid, text) => api('POST', '/chat', { sid, text }),
    setPassword: (password) => api('POST', '/password', { password }),
    saveSettings: (obj) => api('POST', '/settings', obj),
    respond: (rid, action) => api('POST', '/pending/' + encodeURIComponent(rid), { action }),
    setPerm: (sid, perm) => api('POST', '/sessions/' + encodeURIComponent(sid) + '/perm', perm),
    disconnect: (sid) => api('POST', '/sessions/' + encodeURIComponent(sid) + '/disconnect', {}),
    setAutostart: (on) => api('POST', '/autostart', { on: !!on }),
    clearHistory: () => api('POST', '/history/clear', {}),
  };
}

export function androidBridge(native) {
  const call = async (method, args) => parseJSON(await native.call(method, JSON.stringify(args === undefined ? {} : args)));
  const bridge = {
    kind: 'android',
    getState: async () => parseJSON(await native.getState()),
    getChat: async (since) => parseJSON(await native.getChat(Number(since) || 0)),
    sendChat: (sid, text) => call('sendChat', { sid, text }),
    setPassword: (password) => call('setPassword', { password }),
    saveSettings: (obj) => call('saveSettings', obj),
    respond: (rid, action) => call('respond', { rid, action }),
    setPerm: (sid, perm) => call('setPerm', { sid, perm }),
    disconnect: (sid) => call('disconnect', { sid }),
    requestCapture: () => call('requestCapture', {}),
    openAccessibilitySettings: () => call('openAccessibilitySettings', {}),
    setHosting: (on) => call('setHosting', { on: !!on }),
    requestBatteryExemption: () => call('requestBatteryExemption', {}),
    setCaptureMode: (mode) => call('setCaptureMode', { mode: mode === 'always' ? 'always' : 'connect' }),
    setImmersive: (on) => call('setImmersive', { on: !!on }),
    clearHistory: () => call('clearHistory', {}),
    /** Subscribe to push events from the native side. Returns an unsubscribe function. */
    onEvent(fn) {
      const prev = globalThis.__mydeskHostEvent;
      globalThis.__mydeskHostEvent = (payload) => {
        let ev = payload;
        if (typeof payload === 'string') { try { ev = JSON.parse(payload); } catch { ev = {}; } }
        try { fn(ev); } catch { /* UI errors must not reach the native caller */ }
        if (typeof prev === 'function') { try { prev(payload); } catch { /* ignore */ } }
      };
      return () => { globalThis.__mydeskHostEvent = prev; };
    },
  };
  return bridge;
}

/** Find the host bridge for this page, or null (plain browser). */
export async function detectBridge() {
  const g = globalThis;
  if (g.MyDeskHost && typeof g.MyDeskHost.getState === 'function') return g.MyDeskHost;
  const loc = g.location;
  if (loc && typeof loc.pathname === 'string' && loc.pathname.startsWith('/app/') && typeof g.fetch === 'function') {
    try {
      const r = await g.fetch('/ui/api/state', { credentials: 'same-origin', cache: 'no-store' });
      if (r.ok) {
        const j = await r.json();
        if (j && typeof j === 'object' && 'id' in j) return desktopBridge();
      }
    } catch { /* not served by the desktop host */ }
  }
  const n = g.MyDeskAndroid;
  if (n && typeof n.getState === 'function' && typeof n.call === 'function') return androidBridge(n);
  return null;
}
