// HostBridge: how the one MyDesk UI talks to "this device" when it is also a host.
// Browser: no bridge (client only). Windows app: same-origin /ui/api (the Go side injects auth).
// Android app: window.MyDeskAndroid (JSON strings in/out) + window.__mydeskHostEvent for push events.
// Everything above the "pure helpers" block is free of DOM access so ui.test.mjs can import it in Node.
import { b64encode } from './mdp.js';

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
  if (on > 0) return { kind: 'ok', text: 'Online' };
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
  if (p.admin) out.push('Administrator');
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

/** Typed text -> a support code (PROTOCOL_V2 B3d), or '' when it isn't one. Passwords have 10 characters or more. */
export function supportCodeOf(text) {
  const s = String(text == null ? '' : text);
  const code = s.replace(/[\s-]/g, '').toUpperCase();
  return s.trim().length < MIN_PASSWORD && /^[A-HJKMNP-Z2-9]{8}$/.test(code) ? code : '';
}
export const fmtSupportCode = (code) => code.slice(0, 4) + '-' + code.slice(4);

/** Settings: end a session without activity (idle_minutes). */
export const IDLE_CHOICES = [
  { days: 0, label: 'Never' }, { days: 5, label: '5 minutes' }, { days: 15, label: '15 minutes' },
  { days: 30, label: '30 minutes' }, { days: 60, label: '1 hour' }, { days: 240, label: '4 hours' },
];

// ---------------------------------------------------------------- trusted devices (PROTOCOL_V2 B3b)
/** Accept-dialog choices. trust_days: 0 = don't trust, -1 = no expiry. */
export const TRUST_REQUEST_CHOICES = [
  { days: 0, label: 'No, ask me each time' }, { days: 1, label: '1 day' }, { days: 7, label: '7 days' },
  { days: 30, label: '30 days' }, { days: -1, label: 'Always' },
];
/** Session-card choices ("Trust this device…"): 0 is not allowed there. */
export const TRUST_SESSION_CHOICES = [
  { days: 1, label: '1 day' }, { days: 7, label: '7 days' }, { days: 30, label: '30 days' },
  { days: 90, label: '90 days' }, { days: -1, label: 'Always' },
];
/** Durations a trusted device's access can be changed to. onlyShorter: service mode, where the window may only take time away. */
export function retimeChoices(until, onlyShorter, nowSec = Date.now() / 1000) {
  return TRUST_SESSION_CHOICES.filter((c) => !onlyShorter || until === 0 || (c.days > 0 && nowSec + c.days * 86400 < until));
}
/** Settings: how long a password sign-in may remember itself (trust_remember_days; 0 = no expiry). */
export const REMEMBER_DAYS_CHOICES = [
  { days: 7, label: '7 days' }, { days: 30, label: '30 days' }, { days: 90, label: '90 days' }, { days: 0, label: 'No expiry' },
];
const TRUST_DAYS = [0, 1, 7, 30, 90, -1];
/** Any value -> an allowed trust_days (0, 1, 7, 30, 90, -1); unknown values mean "don't trust". */
export function normTrustDays(v) {
  const n = Number(v);
  return TRUST_DAYS.includes(n) ? n : 0;
}
export const TRUST_ALWAYS_WARNING =
  'Anyone with that device can then connect and control this computer without asking, until you remove it in Settings, under Who can get in.';

export const TRUST_OFF_HINT = 'Trusted devices are off (Settings)';

/**
 * Confirmation text for the host user's Disconnect. A plain Disconnect keeps a trusted device trusted
 * (PROTOCOL_V2 B3b); with untrust it also stops trusting it, so next time someone here has to accept it again.
 */
export function disconnectPrompt(name, trusted, untrust = false) {
  const who = name || 'this device';
  if (untrust) return 'Disconnect ' + who + ' and stop trusting it?\n\nNext time someone here has to accept it again.';
  const q = 'Disconnect ' + who + '?';
  return trusted ? q + '\n\nIt stays trusted and can connect again without asking.' : q;
}
/**
 * What trust control a pending request or session card may show (vm.trust, verified device ID):
 * 'offer' = duration choice, 'off' = "switched off" hint (hosts refuse grants then), 'prompt' = service mode
 * (granted only in the PC's own prompt), 'none' = nothing.
 */
export function trustOffer(trust, deviceId, managed = false) {
  if (!deviceId || !trust || !trust.supported) return 'none';
  if (!trust.enabled) return 'off';
  // Service mode: only the SYSTEM prompt on this PC (or an administrator) can grant trust, never this window.
  return managed ? 'prompt' : 'offer';
}
export const TRUST_PROMPT_HINT = 'Administrator mode: a device can be trusted only in the MyDesk prompt on this PC, when its request is allowed.';

/** A trust expiry (unix s, 0 = never) -> "Never expires" / "Expires in 3 days" / "Expired". */
export function fmtExpiry(until, nowSec) {
  if (typeof until !== 'number' || !Number.isFinite(until) || until < 0) return 'Expiry unknown';
  const u = until;
  if (u === 0) return 'Never expires';
  const left = u - (nowSec === undefined ? Date.now() / 1000 : nowSec);
  if (!(left > 0)) return 'Expired';
  if (left >= 86400 * 2) return 'Expires in ' + Math.round(left / 86400) + ' days';
  if (left >= 7200) return 'Expires in ' + Math.round(left / 3600) + ' hours';
  if (left >= 120) return 'Expires in ' + Math.floor(left / 60) + ' minutes';
  return 'Expires in a minute';
}

/** Last use (unix s, 0 = never) -> "Never used" / "Last used 5 min ago". */
export function fmtLastUsed(ts, nowSec) {
  const t = Number(ts) || 0;
  if (t <= 0) return 'Never used';
  const s = Math.max(0, (nowSec === undefined ? Date.now() / 1000 : nowSec) - t);
  if (s < 60) return 'Last used just now';
  if (s < 3600) return 'Last used ' + Math.floor(s / 60) + ' min ago';
  if (s < 86400) return 'Last used ' + Math.floor(s / 3600) + ' h ago';
  return 'Last used ' + Math.floor(s / 86400) + ' d ago';
}

const deviceIdOf = (v) => { const d = typeof v === 'string' || typeof v === 'number' ? String(v).replace(/\D/g, '') : ''; return /^[1-9]\d{9}$/.test(d) ? d : ''; };
const unixOrNull = (v) => (typeof v === 'number' && Number.isInteger(v) && v >= 0 ? v : null);
export const permOf = (p) => { const o = p && typeof p === 'object' ? p : {}; return { input: !!o.input, clipboard: !!o.clipboard, files: !!o.files, admin: !!o.admin }; };

/** Normalise any bridge's state JSON to a predictable shape the UI can render without guards. */
export function viewModel(raw) {
  const s = raw && typeof raw === 'object' ? raw : {};
  const srv = s.server && typeof s.server === 'object' ? s.server : {};
  const lan = s.lan && typeof s.lan === 'object' ? s.lan : {};
  const plat = s.platform && typeof s.platform === 'object' ? s.platform : {};
  const sw = s.service_switch && typeof s.service_switch === 'object' ? s.service_switch : {};
  const str = (v) => (typeof v === 'string' ? v : '');
  const pending = (Array.isArray(s.pending) ? s.pending : [])
    .filter((p) => p && typeof p === 'object' && p.rid)
    .map((p) => ({
      rid: String(p.rid), name: str(p.name) || 'Unknown device', ip: str(p.ip), expiresIn: Math.max(0, Number(p.expires_in) || 0),
      deviceId: deviceIdOf(p.device_id),
    }));
  const sessions = (Array.isArray(s.sessions) ? s.sessions : [])
    .filter((x) => x && typeof x === 'object' && x.sid)
    .map((x) => ({
      sid: String(x.sid), name: str(x.name) || 'Unknown device', ip: str(x.ip), since: Number(x.since) || 0, relay: !!x.relay,
      perm: permOf(x.perm),
      deviceId: deviceIdOf(x.device_id),
      trustedUntil: unixOrNull(x.trusted_until),          // null = not trusted, 0 = no expiry
      offer: x.offer && deviceIdOf(x.offer.id) && supportCodeOf(x.offer.code) ? { id: String(x.offer.id), code: supportCodeOf(x.offer.code) } : null,
    }));
  const tr = s.trust && typeof s.trust === 'object' ? s.trust : null;
  const rd = Number(tr && tr.remember_days);
  const trust = {
    supported: !!tr,                                      // hosts without B3b report no "trust" object
    enabled: !!(tr && tr.enabled),
    remember: !!(tr && tr.remember),
    rememberDays: REMEMBER_DAYS_CHOICES.some((c) => c.days === rd) && tr && tr.remember_days != null ? rd : 30,
  };
  const trusted = (Array.isArray(s.trusted) ? s.trusted : [])
    .filter((t) => t && typeof t === 'object' && typeof t.key === 'string' && /^[0-9a-f]{16}$/i.test(t.key))
    .slice(0, 50)
    .map((t) => ({
      key: t.key.toLowerCase(), id: deviceIdOf(t.id), name: str(t.name).slice(0, 64) || 'Unknown device', perm: permOf(t.perm),
      added: unixOrNull(t.added) || 0, until: unixOrNull(t.until), lastUsed: unixOrNull(t.last_used) || 0,
      via: ['interactive', 'password', 'session'].includes(t.via) ? t.via : '',
    }));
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
  const obj = (v) => (v && typeof v === 'object' ? v : null);
  const totp = obj(s.totp), sup = obj(s.support);
  const us = obj(s.update_state);
  const up = s.update && typeof s.update === 'object' && /^\d+\.\d+\.\d+$/.test(str(s.update.version)) ? s.update : null;
  return {
    version: str(s.version),
    updateCheck: typeof s.update_check === 'boolean' ? s.update_check : null,   // null = this host has no update check (Android)
    update: up ? { version: up.version, notes: str(up.notes).slice(0, 4096) } : null,
    // the Android app downloads and checks in the background and says here how it goes
    updateState: us && { busy: !!us.busy, progress: Math.min(100, Math.max(0, Math.round(Number(us.progress) || 0))), error: str(us.error).slice(0, 300), checked: Number(us.checked) || 0, checkError: str(us.check_error).slice(0, 300) },
    id: String(s.id || '').replace(/\D/g, ''),
    idText: fmtHostId(s.id),
    name: str(s.name),
    fingerprint: str(s.fingerprint),
    online: onlineStatus(s),
    serverError: str(srv.error),
    passwordSet: !!s.password_set,
    interactive: s.interactive !== false,
    // null = this host doesn't know the setting
    idleMinutes: typeof s.idle_minutes === 'number' ? s.idle_minutes : null,
    folders: Array.isArray(s.folders) ? s.folders.filter((x) => typeof x === 'string') : null,   // null = this host has no such setting
    audio: typeof s.audio === 'boolean' ? s.audio : null,
    admin: typeof s.admin === 'boolean' ? s.admin : null,   // administrator access means something on this host
    unattendedAdmin: typeof s.unattended_admin === 'boolean' ? s.unattended_admin : null,
    lockOnEnd: typeof s.lock_on_end === 'boolean' ? s.lock_on_end : null,
    totp: totp && { enabled: !!totp.enabled, backupLeft: Number(totp.backup_left) || 0 },
    support: sup && { code: supportCodeOf(sup.code), expiresIn: Math.max(0, Number(sup.expires_in) || 0) },
    managed: !!s.managed,
    elevate: !!s.elevate,   // service mode, in its own window: a change asks Windows for administrator approval
    lanUrls: lan.enabled && Array.isArray(lan.urls) ? lan.urls.filter((u) => typeof u === 'string') : [],
    pending, sessions, history, trust, trusted,
    chatSeq: Number(s.chat_seq) || 0,
    // Windows: turn service mode on (desktop app) or off (service control window)
    serviceSwitch: { available: !!sw.available, busy: !!sw.busy, error: str(sw.error).slice(0, 300) },
    platform: {
      capture: !!plat.capture, accessibility: !!plat.accessibility, controllable: plat.controllable !== false, hosting: !!plat.hosting,
      batteryExempt: !!plat.batteryExempt, notifications: !!plat.notifications, autostart: !!plat.autostart, service: !!plat.service,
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
    totp: (action, code) => api('POST', '/totp', { action, code: code || '' }),
    support: (on) => api('POST', '/support', { on: !!on }),
    respond: (rid, action, trustDays) => api('POST', '/pending/' + encodeURIComponent(rid), { action, trust_days: normTrustDays(trustDays) }),
    setPerm: (sid, perm) => api('POST', '/sessions/' + encodeURIComponent(sid) + '/perm', perm),
    disconnect: (sid, untrust) => api('POST', '/sessions/' + encodeURIComponent(sid) + '/disconnect', { untrust: !!untrust }),
    trustSession: (sid, days) => api('POST', '/sessions/' + encodeURIComponent(sid) + '/trust', { days: normTrustDays(days) }),
    untrust: (key) => api('POST', '/trusted/' + encodeURIComponent(key) + '/remove', {}),
    retrust: (key, days) => api('POST', '/trusted/' + encodeURIComponent(key) + '/until', { days: normTrustDays(days) }),
    clearTrusted: () => api('POST', '/trusted/clear', {}),
    setAutostart: (on) => api('POST', '/autostart', { on: !!on }),
    setServiceMode: (on) => api('POST', '/service', { on: !!on }),
    clearHistory: () => api('POST', '/history/clear', {}),
    setKeyCapture: (on) => api('POST', '/keycapture', { on: !!on }),
    openUpdate: () => api('POST', '/update/open', {}),   // the host opens the release page itself; the window never navigates
    installUpdate: () => api('POST', '/update/install', {}),
    checkUpdate: () => api('POST', '/update/check', {}),   // { current, latest }
    setUpdateCheck: (on) => api('POST', '/update/auto', { on: !!on }),
    // only in the app's window: its frame and the taskbar go too, which a page can't do there
    setFullscreen: globalThis.location?.hostname === 'wails.localhost' ? (on) => api('POST', '/window/fullscreen', { on: !!on }) : null,
    setFrame: globalThis.location?.hostname === 'wails.localhost' ? (look) => api('POST', '/window/look', { look }) : null,   // its title bar
    exitApp: globalThis.location?.hostname === 'wails.localhost' ? () => api('POST', '/window/exit', {}) : null,
    wake: (mac) => api('POST', '/wake', { mac }),
    clip: clipBridge(api, f),
  };
}

/** This PC's own clipboard (host/localclip.go). */
function clipBridge(api, f) {
  const at = (id, what) => '/clip/' + encodeURIComponent(id) + '/' + what;
  return {
    seq: async () => (await api('GET', '/clip?brief=1')).seq,
    read: () => api('GET', '/clip'),
    /** The bytes from..to of file n in the list that read() gave with seq. */
    file: async (n, seq, from, to) => {
      const r = await f('/ui/api/clip/file/' + n + '?seq=' + seq + '&at=' + from + '&len=' + (to - from), { credentials: 'same-origin', cache: 'no-store' });
      if (!r.ok) throw new Error((await r.json().catch(() => ({}))).error || 'HTTP ' + r.status);
      return r.arrayBuffer();
    },
    setText: (text) => api('POST', '/clip/text', { text }),
    begin: (since) => api('POST', '/clip/begin' + (since ? '?since=' + since : ''), {}),
    newFile: (id, name, sub) => api('POST', at(id, 'file') + '?name=' + encodeURIComponent(name) + '&sub=' + encodeURIComponent(sub), {}),
    data: async (id, bytes) => {
      const r = await f('/ui/api' + at(id, 'data'), { method: 'POST', credentials: 'same-origin', body: bytes.slice(), headers: { 'Content-Type': 'application/octet-stream' } });
      if (!r.ok) throw new Error((await r.json().catch(() => ({}))).error || 'HTTP ' + r.status);
    },
    commit: (id, force) => api('POST', at(id, 'commit') + (force ? '?force=1' : ''), {}),
    cancel: (id) => api('POST', at(id, 'cancel'), {}),
  };
}

const SAVE_CHUNK = 256 * 1024;

export function androidBridge(native) {
  // The native side answers {"error":"…"} on failure (MainActivity.err): reject like the desktop bridge does,
  // so the UI shows the message instead of treating it as success.
  const call = async (method, args) => {
    const j = parseJSON(await native.call(method, JSON.stringify(args === undefined ? {} : args)));
    if (j && typeof j === 'object' && typeof j.error === 'string' && j.error) throw new Error(j.error);
    return j;
  };
  const bridge = {
    kind: 'android',
    getState: async () => parseJSON(await native.getState()),
    getChat: async (since) => parseJSON(await native.getChat(Number(since) || 0)),
    sendChat: (sid, text) => call('sendChat', { sid, text }),
    setPassword: (password) => call('setPassword', { password }),
    saveSettings: (obj) => call('saveSettings', obj),
    totp: (action, code) => call('totp', { action, code: code || '' }),
    support: (on) => call('support', { on: !!on }),
    respond: (rid, action, trustDays) => call('respond', { rid, action, trust_days: normTrustDays(trustDays) }),
    setPerm: (sid, perm) => call('setPerm', { sid, perm }),
    disconnect: (sid, untrust) => call('disconnect', { sid, untrust: !!untrust }),
    trustSession: (sid, days) => call('trustSession', { sid, days: normTrustDays(days) }),
    untrust: (key) => call('untrust', { key }),
    retrust: (key, days) => call('retrust', { key, days: normTrustDays(days) }),
    clearTrusted: () => call('clearTrusted', {}),
    requestCapture: () => call('requestCapture', {}),
    openAccessibilitySettings: () => call('openAccessibilitySettings', {}),
    setHosting: (on) => call('setHosting', { on: !!on }),
    requestBatteryExemption: () => call('requestBatteryExemption', {}),
    openNotificationSettings: () => call('openNotificationSettings', {}),
    setCaptureMode: (mode) => call('setCaptureMode', { mode: mode === 'always' ? 'always' : 'connect' }),
    wake: (mac) => call('wake', { mac }),
    pickFolder: () => call('pickFolder', {}),
    removeFolder: (name) => call('removeFolder', { name }),
    setImmersive: (on, look) => call('setImmersive', { on: !!on, night: look === 'night', day: look === 'day' }),   // night: a session is always dark, also around the page
    /** How far the round corners of the phone's screen reach into the page: [left, top, right, bottom] in px. */
    corners() {
      try { const c = JSON.parse(native.corners()); if (Array.isArray(c) && c.length === 4 && c.every(Number.isFinite)) return c; } catch { /* an older app */ }
      return null;
    },
    /** A session with the device called name is open here: the screen stays on, and the connection survives another app in front. */
    setSession: (on, name) => call('setSession', { on: !!on, name: name || '' }),
    /** 'landscape' or 'portrait' whatever the phone's auto-rotate says, 'auto' = back to the phone's setting. */
    setOrientation: (mode) => call('setOrientation', { mode }),
    clearHistory: () => call('clearHistory', {}),
    openUpdate: () => call('openUpdate', {}),
    installUpdate: () => call('installUpdate', {}),   // starts it; updateState follows it
    checkUpdate: () => call('checkUpdate', {}),       // likewise
    setUpdateCheck: (on) => call('setUpdateCheck', { on: !!on }),
    /** This phone's own clipboard, text only. seq changes with every copy; all: also what is marked as a password. */
    clip: {
      seq: async () => (await call('clip')).seq,
      read: (all) => call('clip', { read: true, all: !!all }),
      setText: (text) => call('setClip', { text }),
    },
    /** A new file in the phone's Downloads, written part by part. end() resolves to the folder's name. */
    async openFile(name) {
      let r = await call('saveBegin', { name });
      while (r.asking) { await new Promise((ok) => setTimeout(ok, 300)); r = await call('saveBegin', { name }); }   // old phones ask their user first
      const id = r.id;
      return {
        write: (bytes) => call('saveData', { id, data: b64encode(bytes) }),
        end: async () => (await call('saveEnd', { id })).where,
        drop: () => { call('saveDrop', { id }).catch(() => {}); },
      };
    },
    /** Write a file into the phone's Downloads. Resolves to the folder's name. */
    async saveFile(blob, name) {
      const f = await bridge.openFile(name);
      try {
        for (let o = 0; o < blob.size; o += SAVE_CHUNK) await f.write(await blob.slice(o, o + SAVE_CHUNK).arrayBuffer());
        return await f.end();
      } catch (e) { f.drop(); throw e; }
    },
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
