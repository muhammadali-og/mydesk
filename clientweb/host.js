// "This device" host panels. Only started when a HostBridge exists (see hostbridge.js).
// Security: every host/remote-provided string reaches the DOM through textContent (util.el), never innerHTML.
import { $, el, toast } from './util.js';
import {
  viewModel, fmtDuration, countdownLeft, countdownFraction, permSummary, validatePassword, fmtHostId,
  TRUST_REQUEST_CHOICES, TRUST_SESSION_CHOICES, REMEMBER_DAYS_CHOICES, TRUST_ALWAYS_WARNING, normTrustDays, fmtExpiry, fmtLastUsed,
  trustOffer, retimeChoices, TRUST_OFF_HINT, TRUST_PROMPT_HINT, disconnectPrompt, fmtSupportCode, IDLE_CHOICES,
} from './hostbridge.js';
import { qrSvg } from './qr.js';

const POLL_MS = 1000;
const CHAT_KEEP = 200;
const SERVICE_OFF_TEXT = 'Off. Turn it on to reach this PC at the Windows sign-in screen, after a restart and, when you allow it, in administrator (UAC) prompts.';
const SERVICE_ON_TEXT = 'On. MyDesk runs as a Windows service and works at the sign-in screen and after a restart. UAC prompts and programs run as administrator are only for sessions with administrator access.';
const SERVICE_ON_CONFIRM = 'Turn on service mode?\n\nWindows asks for administrator approval. MyDesk then restarts as a service with the same ID; open sessions end.\n\n'
  + 'Your trusted devices and unattended password are not carried over, and they are removed here too: approve your devices once more '
  + '(set a password again here in Settings).';
const SERVICE_OFF_CONFIRM = 'Turn off service mode?\n\nWindows asks for administrator approval. Open sessions end, '
  + 'and MyDesk restarts as a normal app (it no longer works at the sign-in screen).';

/**
 * @param {object} bridge HostBridge (see PLAN_NATIVE.md)
 * @param {{onUnread:(n:number)=>void, isSessionsTabOpen:()=>boolean}} hooks
 */
export function initHost(bridge, hooks) {
  let vm = viewModel(null);
  let polling = false, timer = 0, tick = 0;
  let sessSig = '', lanSig = '';
  let chatLast = 0, chatFetching = false, unread = 0;
  const chat = [];
  const deadlines = new Map();       // rid -> {end, total}
  let modalRid = '';
  let lastFocus = null;
  const dirty = { settings: false };
  const isAndroid = bridge.kind === 'android';
  const isDesktop = bridge.kind === 'desktop';

  // ------------------------------------------------------------ small helpers
  const fail = (e) => toast(e && e.message ? e.message : String(e));
  async function run(fn, okMsg) {
    try { const r = await fn(); if (okMsg) toast(okMsg, true); poll(); return r; } catch (e) { fail(e); poll(); return null; }
  }
  // Android: when sharing is off the phone is only a client; "Offline"/"Connecting…" would be misleading
  const pillState = () => (isAndroid && !vm.platform.hosting ? { kind: 'warn', text: 'Not sharing' } : vm.online);
  function setPill(node, st) { node.className = 'pill ' + st.kind; node.textContent = st.text; }
  const can = (name) => typeof bridge[name] === 'function';
  function fillSelect(sel, choices, value) {
    sel.textContent = '';
    for (const c of choices) sel.appendChild(el('option', { value: String(c.days), text: c.label }));
    sel.value = String(value);
  }
  /** "Always" trust needs a second, explicit yes (PROTOCOL_V2 B3b). */
  const confirmAlways = (name) => confirm('Trust ' + name + ' with no expiry?\n\n' + TRUST_ALWAYS_WARNING);
  const trustedToast = (days) => 'Device trusted ' + (days === -1 ? 'with no expiry' : 'for ' + days + (days === 1 ? ' day' : ' days'));

  // ------------------------------------------------------------ polling
  async function poll() {
    if (polling || document.hidden) return;
    polling = true;
    try {
      const raw = await bridge.getState();
      vm = viewModel(raw);
      render();
      if (vm.chatSeq > chatLast) fetchChat();
    } catch (e) {
      const st = { kind: 'bad', text: 'Host unavailable' };
      setPill($('hostPill'), st); setPill($('navPill'), st);
    } finally { polling = false; }
  }
  function start() {
    if (timer) return;
    poll();
    timer = setInterval(poll, POLL_MS);
  }
  function stop() { clearInterval(timer); timer = 0; }
  document.addEventListener('visibilitychange', () => { if (document.hidden) stop(); else start(); });
  if (typeof bridge.onEvent === 'function') bridge.onEvent(() => poll());

  // ------------------------------------------------------------ rendering
  function render() {
    renderCard();
    renderSessions();
    renderSettings();
    renderTrust();
    renderRequests();
    $('navStatus').hidden = false;
    setPill($('navPill'), pillState());
    const n = vm.sessions.length;
    renderLive();
    renderUpdate();
    $('hostCard').hidden = false;
    $('aboutVer').textContent = vm.version ? 'MyDesk ' + vm.version : '';
    $('noSessions').hidden = n > 0;
    if (typeof hooks.onState === 'function') hooks.onState(vm);
  }

  // "Update available": the host only tells us. Notes are plain text.
  const newest = () => 'You have the newest version, ' + vm.version + '.';
  const isThere = (v) => 'MyDesk ' + v + ' is available. Choose Update now at the top.';
  let updError = '', updAsked = -1;                     // updAsked: when the last check had been, as "Check now" was pressed
  function renderUpdate() {
    const up = typeof bridge.openUpdate === 'function' ? vm.update : null;
    $('updNotice').hidden = !up;
    const us = vm.updateState;
    if (us) {
      if (us.error && us.error !== updError) toast(us.error);
      updError = us.error;
      $('updGet').disabled = us.busy;
      $('updGet').textContent = us.busy ? (us.progress ? 'Downloading… ' + us.progress + '%' : 'Downloading…') : 'Update now';
      if (updAsked >= 0 && us.checked !== updAsked) {
        updAsked = -1;
        $('hsUpdCheck').disabled = false;
        $('hsUpdTxt').textContent = us.checkError || (up ? isThere(up.version) : newest());
      }
    }
    if (!up) return;
    $('updTxt').textContent = 'Update available: MyDesk ' + up.version;
    $('updNotes').textContent = up.notes;
    $('updNotesBtn').hidden = !up.notes;
  }
  $('updNotesBtn').addEventListener('click', () => {
    const open = $('updNotes').hidden;
    $('updNotes').hidden = !open;
    $('updNotesBtn').setAttribute('aria-expanded', String(open));
  });
  $('updGet').addEventListener('click', async () => {
    const b = $('updGet');
    if (vm.updateState) { run(() => bridge.installUpdate()); return; }   // Android: renderUpdate() follows it
    b.disabled = true;
    b.textContent = 'Downloading…';
    await run(() => bridge.installUpdate(), 'Windows now asks for permission to install the update');
    b.disabled = false;
    b.textContent = 'Update now';
  });

  // Always-visible "someone is connected" banner + Sessions tab badge (unread chat wins, in red; else the count, in green).
  function renderLive() {
    const n = vm.sessions.length;
    const badge = $('navBadge');
    const shown = unread || n;
    badge.hidden = shown === 0;
    badge.classList.toggle('ok', !unread);
    badge.textContent = shown > 99 ? '99+' : String(shown);
    const one = n === 1 ? vm.sessions[0] : null;
    $('connBanner').hidden = n === 0;
    $('connBannerTxt').textContent = !n ? '' : one ? 'Connected: ' + one.name + ' (' + permSummary(one.perm).join(', ').toLowerCase() + ')'
      : n + ' devices connected';
    $('connBannerEnd').hidden = !one;
  }
  $('connBannerOpen').addEventListener('click', () => document.querySelector('.tab[data-tab="sessions"]').click());
  $('connBannerEnd').addEventListener('click', () => {
    const x = vm.sessions[0];
    if (vm.sessions.length !== 1) return;
    const trusted = !!trustKeyFor(x.deviceId);
    if (confirm(disconnectPrompt(x.name, trusted))) run(() => bridge.disconnect(x.sid, false), trusted ? 'Disconnected. It is still trusted.' : 'Disconnected');
  });

  function renderCard() {
    $('hostId').textContent = vm.idText || '—';
    $('hostCopy').disabled = $('hostLink').disabled = !vm.id;
    $('hostName').textContent = vm.name;
    $('hostFp').textContent = vm.fingerprint || '—';
    $('hostPw').textContent = vm.passwordSet ? 'Set' : 'Not set. Others need your approval.';
    setPill($('hostPill'), pillState());
    const err = $('hostErr');
    err.hidden = !(vm.serverError && vm.online.kind !== 'ok');
    err.textContent = vm.serverError;

    const sup = vm.support;
    $('supBox').hidden = !sup;
    if (sup) {
      $('supOn').hidden = !sup.code;
      $('supOff').hidden = !!sup.code;
      $('supCode').textContent = sup.code ? fmtSupportCode(sup.code) : '';
      $('supLeft').textContent = 'Works once, for the next ' + fmtDuration(sup.expiresIn);
    }

    const lan = $('hostLan');
    const sig = vm.lanUrls.join('|');
    lan.hidden = vm.lanUrls.length === 0;
    if (sig !== lanSig) {
      lanSig = sig;
      lan.textContent = '';
      for (const u of vm.lanUrls) lan.appendChild(el('li', { text: u }));
    }

    $('androidBox').hidden = !isAndroid;
    if (isAndroid) {
      const p = vm.platform;
      const sw = $('hostSwitch');
      if (sw.checked !== p.hosting) sw.checked = p.hosting;
      const modeRow = $('captureModeRow');
      modeRow.hidden = !(p.has.includes('captureMode') && typeof bridge.setCaptureMode === 'function');
      const always = p.captureMode === 'always';
      const cm = $('captureAlways');
      if (document.activeElement !== cm && cm.checked !== always) cm.checked = always;
      $('captureModeNote').textContent = always
        ? 'On: screen capture stays ready so approved devices can connect when nobody is at the phone.'
        : 'Off: the screen is captured only while someone is connected, and you confirm it each time.';
      if (always) stat('stCapture', p.capture, 'Ready', 'Needed', typeof bridge.requestCapture === 'function');
      else stat('stCapture', p.capture, 'Sharing now', vm.sessions.length ? 'Waiting for you' : 'When someone connects', vm.sessions.length > 0 && typeof bridge.requestCapture === 'function');
      stat('stAccess', p.accessibility, 'On', p.controllable ? 'Off (view only)' : 'Not in this version (view only)', typeof bridge.openAccessibilitySettings === 'function');
      $('stAccessBtn').textContent = p.controllable ? 'Enable' : 'Get it';
      $('hostSwitchNote').textContent = 'Approved devices can connect to see ' + (p.controllable ? 'and control ' : '') + 'this screen.';
      stat('stBattery', p.batteryExempt, 'Unrestricted', 'Restricted', typeof bridge.requestBatteryExemption === 'function');
      $('stNotif').hidden = !p.has.includes('notifications');
      stat('stNotif', p.notifications, 'On', 'Off: you miss requests', typeof bridge.openNotificationSettings === 'function');
    }
  }
  function stat(id, ok, yes, no, canAct) {
    const li = $(id);
    li.className = 'st ' + (ok ? 'ok' : 'bad');
    li.querySelector('.st-v').textContent = ok ? yes : no;
    li.querySelector('button').hidden = ok || !canAct;
  }

  async function copyText(text, okMsg) {
    let ok = true;
    try { await navigator.clipboard.writeText(text); } catch {     // no permission or not a secure page
      const t = el('textarea', { class: 'offscreen' });
      t.value = text;
      document.body.appendChild(t); t.select();
      ok = document.execCommand('copy');
      t.remove();
    }
    if (ok) toast(okMsg, true); else toast('Could not copy. Select the text and copy it yourself.');
  }
  $('hostCopy').addEventListener('click', () => { if (vm.id) copyText(vm.id, 'ID copied'); });
  // Only the ID, never a support code: a message can be passed on.
  $('hostLink').addEventListener('click', () => {
    if (vm.id) copyText('https://muhammadali-og.github.io/mydesk/#connect=' + vm.id, 'Link copied. Send it to the person who should connect; you will be asked before they get in.');
  });

  $('hostSwitch').addEventListener('change', async (e) => {
    const on = e.target.checked;
    if (typeof bridge.setHosting !== 'function') return;
    try {
      await bridge.setHosting(on);
      const always = vm.platform.captureMode === 'always';
      if (on && always && !vm.platform.capture && typeof bridge.requestCapture === 'function') await bridge.requestCapture();
    } catch (err) { fail(err); }
    poll();
  });
  $('captureAlways').addEventListener('change', async (e) => {
    const always = e.target.checked;
    try {
      await bridge.setCaptureMode(always ? 'always' : 'connect');
      if (always && vm.platform.hosting && !vm.platform.capture && typeof bridge.requestCapture === 'function') await bridge.requestCapture();
    } catch (err) { fail(err); }
    poll();
  });
  $('stCaptureBtn').addEventListener('click', () => bridge.requestCapture && run(() => bridge.requestCapture()));
  $('stAccessBtn').addEventListener('click', () => bridge.openAccessibilitySettings && run(() => bridge.openAccessibilitySettings()));
  $('stBatteryBtn').addEventListener('click', () => bridge.requestBatteryExemption && run(() => bridge.requestBatteryExemption()));
  $('stNotifBtn').addEventListener('click', () => bridge.openNotificationSettings && run(() => bridge.openNotificationSettings()));

  // ------------------------------------------------------------ sessions + chat
  function renderSessions() {
    const sig = vm.sessions.map((x) => [x.sid, x.name, x.ip, x.since, x.relay ? 1 : 0, +x.perm.input, +x.perm.clipboard, +x.perm.files, +x.perm.admin,
      x.deviceId, x.trustedUntil, trustKeyFor(x.deviceId), x.offer ? x.offer.code : ''].join('~')).join('|') + '#' + (vm.folders || []).length + '#' + vm.managed + '#' + vm.admin + '#' + vm.trust.supported + '#' + vm.trust.enabled;
    if (sig !== sessSig) {
      sessSig = sig;
      const box = $('sessList');
      box.textContent = '';
      for (const x of vm.sessions) box.appendChild(sessionCard(x));
      renderChatTargets();
      pruneChat();
    }
    for (const d of document.querySelectorAll('#sessList [data-since]')) {
      d.textContent = fmtDuration(Date.now() / 1000 - Number(d.dataset.since));
    }
    for (const d of document.querySelectorAll('#sessList [data-until]')) d.textContent = fmtExpiry(Number(d.dataset.until));
    $('chatCard').hidden = vm.sessions.length === 0;
  }

  // Chat belongs to a session: drop messages of sessions that have ended so an old
  // conversation never shows up next to a new, unrelated connection.
  function pruneChat() {
    const live = new Set(vm.sessions.map((x) => x.sid));
    const before = chat.length;
    for (let i = chat.length - 1; i >= 0; i--) if (!live.has(chat[i].sid)) chat.splice(i, 1);
    if (chat.length !== before) renderChat();
    if (!vm.sessions.length && unread) { unread = 0; hooks.onUnread(0); }
  }

  function sessionCard(x) {
    const dur = el('span', { 'data-since': String(x.since) });
    const sub = el('span', { class: 'sess-sub' });
    const how = x.ip === 'p2p' ? 'Direct peer-to-peer' : (x.ip || 'unknown address') + (x.relay ? ', relayed' : ', direct');
    sub.append(document.createTextNode(how + ', connected '), dur);
    const dc = el('button', { type: 'button', class: 'btn danger', text: 'Disconnect' });
    const wasTrusted = !!trustKeyFor(x.deviceId);
    dc.addEventListener('click', () => {
      if (confirm(disconnectPrompt(x.name, wasTrusted))) run(() => bridge.disconnect(x.sid, false), wasTrusted ? 'Disconnected. It is still trusted.' : 'Disconnected');
    });
    const actions = [dc];
    if (wasTrusted) {
      const forget = el('button', { type: 'button', class: 'btn ghost', text: 'Disconnect and remove trust' });
      forget.addEventListener('click', () => {
        if (confirm(disconnectPrompt(x.name, true, true))) run(() => bridge.disconnect(x.sid, true), 'Disconnected. That device is no longer trusted.');
      });
      actions.unshift(forget);
    }
    const head = el('div', { class: 'sess-head' }, [
      el('div', { class: 'sess-who' }, [el('span', { class: 'sess-name', text: x.name }), sub]),
      el('div', { class: 'sess-actions' }, actions),
    ]);
    const perms = el('div', { class: 'perms' });
    const defs = [['input', 'Control mouse and keyboard'], ['clipboard', 'Clipboard'], ['files', 'File transfer']];
    if (vm.admin !== null) defs.push(['admin', 'Administrator access']);
    for (const [key, label] of defs) {
      const cb = el('input', { type: 'checkbox', role: 'switch' });
      cb.checked = !!x.perm[key];
      const noFolder = key === 'files' && vm.folders !== null && vm.folders.length === 0;
      const admin = key === 'admin';
      cb.disabled = noFolder || admin && !(vm.admin && x.perm.input);
      cb.addEventListener('change', () => {
        if (admin && cb.checked) {   // only MyDesk's own prompt gives it, out of the viewer's reach
          cb.checked = false;
          run(() => bridge.setPerm(x.sid, Object.assign({}, x.perm, { admin: true })), 'Answer the MyDesk prompt on this screen');
          return;
        }
        const next = Object.assign({}, x.perm, { [key]: cb.checked });
        next.admin = next.admin && next.input;
        x.perm = next;   // a second switch may follow before the next poll: it must not bring this one back
        run(() => bridge.setPerm(x.sid, next)).then((r) => { if (!r) sessSig = ''; });   // refused: show what is true again
      });
      const hint = noFolder ? 'Share a folder in Settings first.' : !admin ? '' : vm.admin ? 'Windows’ own prompts and programs run as administrator' : 'Needs service mode, see Settings.';
      const sm = hint ? el('small', { text: hint }) : null;
      const text = el('span', { class: 'switch-text' }, [el('b', { text: label })].concat(sm ? [sm] : []));
      perms.appendChild(el('label', { class: 'switch-row' }, [text, cb, el('span', { class: 'switch', 'aria-hidden': 'true' })]));
    }
    const card = el('article', { class: 'sess', 'aria-label': 'Session with ' + x.name }, [head]);
    const trust = trustBlock(x);
    if (x.offer && typeof hooks.onSwitch === 'function') {
      const go = el('button', { type: 'button', class: 'btn primary', text: 'See their screen' });
      go.addEventListener('click', async () => {
        await run(() => bridge.disconnect(x.sid, false));
        hooks.onSwitch(x.offer.id, x.offer.code);
      });
      card.appendChild(el('div', { class: 'notice' }, [el('span', { text: x.name + ' wants to show you their screen. This session ends first.' }), go]));
    }
    if (trust) card.appendChild(trust);
    card.appendChild(perms);
    card.appendChild(el('p', { class: 'note', text: 'Allowed: ' + permSummary(x.perm).join(', ') + (x.deviceId ? '. Device ID ' + fmtHostId(x.deviceId) : '') }));
    return card;
  }

  // ------------------------------------------------------------ trusted devices (PROTOCOL_V2 B3b)
  /** Removal key of the trusted entry for a verified device ID ('' if the host lists none). */
  function trustKeyFor(deviceId) {
    if (!deviceId) return '';
    const t = vm.trusted.find((e) => e.id === deviceId);
    return t ? t.key : '';
  }

  /** Session card: "Trusted device" badge + expiry + Remove trust, or "Trust this device…" when it has a verified key. */
  function trustBlock(x) {
    if (x.trustedUntil !== null) {
      const exp = el('span', { 'data-until': String(x.trustedUntil), text: fmtExpiry(x.trustedUntil) });
      const box = el('div', { class: 'trust-line' }, [el('span', { class: 'tbadge', text: 'Trusted device' }), exp]);
      const key = trustKeyFor(x.deviceId);
      if (key && can('untrust')) {
        const rm = el('button', { type: 'button', class: 'btn small', text: 'Remove trust', 'aria-label': 'Remove trust for ' + x.name });
        rm.addEventListener('click', () => run(() => bridge.untrust(key), x.name + ' is no longer trusted'));
        box.appendChild(rm);
      }
      return box;
    }
    const offer = trustOffer(vm.trust, x.deviceId, vm.managed);
    if (offer === 'off') return el('p', { class: 'note', text: TRUST_OFF_HINT });   // hosts refuse grants while switched off
    if (offer === 'prompt') return el('p', { class: 'note', text: TRUST_PROMPT_HINT }); // service mode: no card trust
    if (offer !== 'offer' || !can('trustSession')) return null;
    const open = el('button', { type: 'button', class: 'btn small', text: 'Trust this device…', 'aria-expanded': 'false' });
    const sel = el('select', { 'aria-label': 'Trust ' + x.name + ' for' });
    fillSelect(sel, TRUST_SESSION_CHOICES, 7);
    const ok = el('button', { type: 'button', class: 'btn small primary', text: 'Trust' });
    const cancel = el('button', { type: 'button', class: 'btn small', text: 'Cancel' });
    const row = el('div', { class: 'trust-row' }, [sel, ok, cancel]);
    row.hidden = true;
    const toggle = (on) => {
      row.hidden = !on; open.hidden = on; open.setAttribute('aria-expanded', String(on));
      (on ? sel : open).focus();
    };
    open.addEventListener('click', () => toggle(true));
    cancel.addEventListener('click', () => toggle(false));
    ok.addEventListener('click', () => {
      const days = normTrustDays(sel.value);
      if (days === 0) return;
      if (days === -1 && !confirmAlways(x.name)) return;
      run(() => bridge.trustSession(x.sid, days), trustedToast(days));
    });
    return el('div', { class: 'trust-line' }, [open, row]);
  }

  // Settings → Trusted devices
  let trustSig = '', trustBusy = 0;
  fillSelect($('tdRememberDays'), REMEMBER_DAYS_CHOICES, 30);
  function renderTrust() {
    const t = vm.trust;
    $('trustCard').hidden = !t.supported;
    if (!t.supported) return;
    const n = vm.trusted.length;
    $('trustLine').hidden = !n || !t.enabled;
    $('trustLineTxt').textContent = n === 1 ? vm.trusted[0].name + ' can connect without asking.' : n + ' devices can connect without asking.';
    const locked = lockedSettings();
    $('tdManaged').hidden = !vm.managed || vm.elevate;
    $('tdEmpty').textContent = vm.managed
      ? 'No trusted devices. A device can be trusted in the MyDesk prompt on this PC when you allow its request.'
      : 'No trusted devices. You can trust a device when you accept its request, or from its card under Sessions.';
    const en = $('tdEnabled'), rem = $('tdRemember'), days = $('tdRememberDays');
    if (!trustBusy) {
      if (document.activeElement !== en) en.checked = t.enabled;
      if (document.activeElement !== rem) rem.checked = t.remember;
      if (document.activeElement !== days) days.value = String(t.rememberDays);
    }
    en.disabled = locked; rem.disabled = locked;
    days.disabled = locked || !rem.checked;

    // Revoking stays possible even when the other settings are locked: removing trust only takes access away.
    const canRemove = can('untrust');
    const rows = vm.trusted.map((d) => ({
      key: d.key, name: d.name, until: d.until,
      sub: [d.id ? 'Device ID ' + fmtHostId(d.id) : '', fmtExpiry(d.until), fmtLastUsed(d.lastUsed)].filter(Boolean),
      via: d.via === 'password' ? 'Remembered after a password sign-in' : '',
      chips: permSummary(d.perm),
    }));
    const sig = JSON.stringify(rows) + canRemove;
    $('tdEmpty').hidden = rows.length > 0;
    $('tdClear').hidden = !(rows.length > 0 && can('clearTrusted'));
    if (sig === trustSig) return;
    trustSig = sig;
    const list = $('tdList');
    list.textContent = '';
    for (const r of rows) {
      const main = el('div', { class: 'tdmain' }, [
        el('span', { class: 'bname', text: r.name }),
        el('span', { class: 'bsub' }, r.sub.map((t) => el('span', { text: t }))),
        el('div', { class: 'pchips', 'aria-label': 'Permissions' }, r.chips.map((c) => el('span', { class: 'pchip', text: c }))),
      ]);
      if (r.via) main.appendChild(el('span', { class: 'bsub', text: r.via }));
      const row = el('div', { class: 'tdrow', role: 'listitem' }, [main]);
      const choices = can('retrust') ? retimeChoices(r.until, vm.managed) : [];
      if (choices.length) {
        const sel = el('select', { class: 'tdtime', 'aria-label': 'Change how long ' + r.name + ' may connect without asking' });
        sel.appendChild(el('option', { value: '', text: 'Change time' }));
        for (const c of choices) sel.appendChild(el('option', { value: String(c.days), text: c.days < 0 ? 'Always' : c.label + ' from now' }));
        sel.addEventListener('change', () => {
          const days = normTrustDays(sel.value);
          sel.value = '';
          if (days === 0 || (days === -1 && !confirmAlways(r.name))) return;
          run(() => bridge.retrust(r.key, days), trustedToast(days));
        });
        row.appendChild(sel);
      }
      if (canRemove) {
        const rm = el('button', { type: 'button', class: 'btn small danger', text: 'Remove', 'aria-label': 'Remove ' + r.name + ' from trusted devices' });
        rm.addEventListener('click', () => run(() => bridge.untrust(r.key), r.name + ' is no longer trusted'));
        row.appendChild(rm);
      }
      list.appendChild(row);
    }
  }
  async function saveTrust(patch, okMsg) {
    $('tdErr').textContent = '';
    trustBusy++;
    try { await bridge.saveSettings(patch); toast(okMsg, true); } catch (e) { $('tdErr').textContent = e && e.message ? e.message : String(e); }
    trustBusy--;
    poll();
  }
  $('tdEnabled').addEventListener('change', (e) => {
    saveTrust({ trust_enabled: e.target.checked }, e.target.checked ? 'Trusted devices can connect without asking' : 'Trusted devices now need approval');
  });
  $('tdRemember').addEventListener('change', (e) => {
    const on = e.target.checked;
    $('tdRememberDays').disabled = !on || lockedSettings();
    saveTrust({ trust_remember: on, trust_remember_days: rememberDaysValue() }, on ? 'Password sign-ins may remember themselves' : 'Password sign-ins are not remembered');
  });
  $('tdRememberDays').addEventListener('change', () => {
    saveTrust({ trust_remember_days: rememberDaysValue() }, 'Saved');
  });
  function rememberDaysValue() {
    const n = Number($('tdRememberDays').value);
    return REMEMBER_DAYS_CHOICES.some((c) => c.days === n) ? n : 30;
  }
  $('trustManage').addEventListener('click', () => {
    document.querySelector('.tab[data-tab="settings"]').click();
    $('trustCard').scrollIntoView();
  });
  $('tdClear').addEventListener('click', () => {
    const n = vm.trusted.length;
    if (!n) return;
    if (!confirm('Remove all ' + n + ' trusted device' + (n === 1 ? '' : 's') + '?\n\nThey will need someone to accept, or the password, to connect again. ' +
      'Devices connected now stay connected until you disconnect them.')) return;
    run(() => bridge.clearTrusted(), 'All trusted devices removed');
  });

  function renderChatTargets() {
    const sel = $('hostChatTo');
    const prev = sel.value;
    sel.textContent = '';
    for (const x of vm.sessions) sel.appendChild(el('option', { value: x.sid, text: x.name }));
    if (vm.sessions.some((x) => x.sid === prev)) sel.value = prev;
    const none = vm.sessions.length === 0;
    sel.disabled = none; $('hostChatIn').disabled = none;
  }

  async function fetchChat() {
    if (chatFetching) return;
    chatFetching = true;
    try {
      const j = await bridge.getChat(chatLast);
      const msgs = j && Array.isArray(j.messages) ? j.messages : [];
      let added = 0;
      for (const m of msgs) {
        if (!m || typeof m !== 'object' || typeof m.text !== 'string') continue;
        const n = Number(m.n) || 0;
        if (n <= chatLast && n !== 0) continue;
        if (n > chatLast) chatLast = n;
        if (!vm.sessions.some((x) => x.sid === String(m.sid || ''))) continue;
        chat.push({ n, sid: String(m.sid || ''), name: typeof m.name === 'string' ? m.name : '', from: m.from === 'local' ? 'local' : 'remote', text: m.text.slice(0, 4000) });
        added++;
        if (m.from !== 'local' && !hooks.isSessionsTabOpen()) unread++;
      }
      while (chat.length > CHAT_KEEP) chat.shift();
      if (added) { renderChat(); hooks.onUnread(unread); }
    } catch { /* retried on the next poll */ } finally { chatFetching = false; }
  }

  function renderChat() {
    const log = $('hostChatLog');
    const stick = log.scrollTop + log.clientHeight >= log.scrollHeight - 24;
    log.textContent = '';
    for (const m of chat) {
      const many = vm.sessions.length > 1;
      const who = m.from === 'local' ? 'You' + (many && m.name ? ' to ' + m.name : '') : (m.name || 'Remote');
      log.appendChild(el('div', { class: 'msg' + (m.from === 'local' ? ' me' : '') }, [el('span', { class: 'who', text: who }), document.createTextNode(m.text)]));
    }
    if (stick) log.scrollTop = log.scrollHeight;
    $('chatCard').hidden = vm.sessions.length === 0;
  }

  $('hostChatForm').addEventListener('submit', async (e) => {
    e.preventDefault();
    const inp = $('hostChatIn');
    const text = inp.value.trim().slice(0, 4000);
    const sid = $('hostChatTo').value;
    if (!text || !sid) return;
    try { await bridge.sendChat(sid, text); inp.value = ''; poll(); } catch (err) { fail(err); }
  });

  // ------------------------------------------------------------ host settings
  const lockedSettings = () => (vm.managed || vm.platform.service) && !vm.elevate;
  let folderSig = '';
  function renderFolders() {
    $('folderCard').hidden = !(vm.folders && can('pickFolder'));
    const sig = JSON.stringify(vm.folders);
    if (sig === folderSig || !vm.folders) return;
    folderSig = sig;
    $('fdEmpty').hidden = vm.folders.length > 0;
    const box = $('fdList');
    box.textContent = '';
    for (const name of vm.folders) {
      const rm = el('button', { type: 'button', class: 'bact del', text: 'Stop sharing', 'aria-label': 'Stop sharing ' + name });
      rm.addEventListener('click', () => run(() => bridge.removeFolder(name), name + ' is no longer shared'));
      box.appendChild(el('div', { class: 'brow' }, [el('span', { class: 'bmeta grow' }, [el('span', { class: 'bname', text: name })]), rm]));
    }
  }
  $('fdAdd').addEventListener('click', () => run(() => bridge.pickFolder()));

  function renderSettings() {
    $('hostSettings').hidden = false;
    const locked = lockedSettings();
    $('hsService').hidden = !(vm.managed || locked);
    $('hsServiceAsk').hidden = !vm.elevate;
    $('hsServiceCli').hidden = !!vm.elevate;
    $('hsName').disabled = locked; $('hsInteractive').disabled = locked; $('hsSave').disabled = locked;
    $('pwNew').disabled = locked; $('pwConfirm').disabled = locked; $('pwSave').disabled = locked;
    if (document.activeElement !== $('hsInteractive')) $('hsInteractive').checked = vm.interactive;
    if (!dirty.settings) {
      if (document.activeElement !== $('hsName')) $('hsName').value = vm.name;
    }
    const upd = $('hsUpdate');
    $('hsUpdRow').hidden = $('hsUpdNow').hidden = vm.updateCheck === null || !can('checkUpdate');
    if (document.activeElement !== upd) upd.checked = vm.updateCheck !== false;
    upd.disabled = locked;
    const auto = $('hsAutostart');
    $('hsAutoRow').hidden = vm.managed && !vm.elevate || !(isDesktop && typeof bridge.setAutostart === 'function');
    if (document.activeElement !== auto) auto.checked = vm.platform.autostart;
    auto.disabled = locked && !vm.platform.has.includes('autostart');
    $('hsAudioRow').hidden = vm.audio === null;
    if (document.activeElement !== $('hsAudio')) $('hsAudio').checked = !!vm.audio;
    $('hsAudio').disabled = locked;
    $('hsLockRow').hidden = vm.lockOnEnd === null;
    if (document.activeElement !== $('hsLock')) $('hsLock').checked = !!vm.lockOnEnd;
    $('hsLock').disabled = locked;
    $('hsAdminRow').hidden = vm.unattendedAdmin === null;
    if (document.activeElement !== $('hsAdmin')) $('hsAdmin').checked = !!vm.unattendedAdmin;
    $('hsAdmin').disabled = locked;
    $('hsIdleRow').hidden = vm.idleMinutes === null;
    if (document.activeElement !== $('hsIdle')) $('hsIdle').value = String(vm.idleMinutes || 0);
    $('hsIdle').disabled = locked;
    renderTotp(locked);
    renderFolders();
    $('pwState').textContent = vm.passwordSet
      ? 'A password is set. Setting a new one replaces it.'
      : 'No password set. Every connection needs someone here to accept it.';
    $('pwSave').textContent = vm.passwordSet ? 'Change password' : 'Set password';
    renderServiceMode();
  }

  // Service mode on/off (Windows). Both ways Windows asks for administrator approval.
  let smAskedAt = 0; // turning off: the prompt belongs to another process, so remember the click for a while
  function renderServiceMode() {
    const sw = vm.serviceSwitch;
    $('smRow').hidden = !(isDesktop && sw.available && typeof bridge.setServiceMode === 'function');
    if ($('smRow').hidden) return;
    const waiting = sw.busy || (vm.managed && Date.now() - smAskedAt < 60000);
    $('smText').textContent = waiting
      ? 'Waiting for administrator approval: answer the Windows prompt on this PC (it may be flashing in the taskbar).'
      : vm.managed ? SERVICE_ON_TEXT : SERVICE_OFF_TEXT;
    $('smBtn').textContent = vm.managed ? 'Turn off service mode' : 'Turn on service mode';
    $('smBtn').disabled = waiting;
    if (!waiting && sw.error) $('smErr').textContent = sw.error;
  }
  $('smBtn').addEventListener('click', async () => {
    const on = !vm.managed;
    if (!confirm(on ? SERVICE_ON_CONFIRM : SERVICE_OFF_CONFIRM)) return;
    $('smErr').textContent = '';
    try {
      await bridge.setServiceMode(on);
      if (!on) smAskedAt = Date.now(); // "on" reports its progress in the state (busy, error)
      renderServiceMode();
    } catch (e) { $('smErr').textContent = e.message || String(e); }
  });
  $('exitRow').hidden = !can('exitApp');
  $('exitBtn').addEventListener('click', async () => {
    if (!confirm('Exit MyDesk?\n\nNobody can connect to this PC, trusted devices neither, until MyDesk is opened here again.' +
      (vm.platform.autostart ? '\n\nStart with Windows is on, so MyDesk also starts the next time you sign in.' : '') +
      (vm.sessions.length ? '\n\nA device is connected right now. It is disconnected and can’t come back by itself.' : ''))) return;
    $('exitBtn').disabled = true;
    try { await bridge.exitApp(); } catch (e) { fail(e); }
    $('exitBtn').disabled = false;
  });
  $('hsName').addEventListener('input', () => { dirty.settings = true; });
  $('hsInteractive').addEventListener('change', (e) => run(() => bridge.saveSettings({ interactive: e.target.checked })));
  $('hsSave').addEventListener('click', async () => {
    $('hsErr').textContent = '';
    const name = $('hsName').value.trim();
    if (!name) { $('hsErr').textContent = 'Give this device a name.'; return; }
    try {
      await bridge.saveSettings({ name: name.slice(0, 64) });
      dirty.settings = false;
      toast('Device settings saved', true);
      poll();
    } catch (e) { $('hsErr').textContent = e.message || String(e); }
  });
  $('hsUpdCheck').addEventListener('click', async () => {
    const b = $('hsUpdCheck'), say = (t) => { $('hsUpdTxt').textContent = t; };
    b.disabled = true;
    say('Checking…');
    try {
      const before = vm.updateState && vm.updateState.checked;
      const r = await bridge.checkUpdate();
      if (r.started) { updAsked = before || 0; poll(); return; }
      say(r.latest === r.current ? newest() : isThere(r.latest));
      poll();
    } catch (err) { say(err.message); }
    b.disabled = false;
  });
  $('hsUpdate').addEventListener('change', async (e) => {
    try { await bridge.setUpdateCheck(e.target.checked); } catch (err) { fail(err); }
    poll();
  });
  fillSelect($('hsIdle'), IDLE_CHOICES, 0);
  $('hsIdle').addEventListener('change', (e) => run(() => bridge.saveSettings({ idle_minutes: Number(e.target.value) }), 'Saved'));
  $('hsLock').addEventListener('change', (e) => run(() => bridge.saveSettings({ lock_on_end: e.target.checked })));
  $('hsAdmin').addEventListener('change', (e) => {
    const on = e.target.checked;
    if (!on && !confirm('Switch this off?\n\nFrom far away you can’t switch it back on.')) { e.target.checked = true; return; }
    run(() => bridge.saveSettings({ unattended_admin: on })).then((r) => { if (!r) e.target.checked = !on; });
  });

  $('hsAudio').addEventListener('change', (e) => run(() => bridge.saveSettings({ audio: e.target.checked })));

  // Two-step codes. The secret and the backup codes only exist in this panel, until it is closed.
  let tfStep = '';                                   // '' | 'setup' | 'backup'
  function renderTotp(locked) {
    const t = vm.totp;
    $('tfBox').hidden = !t;
    if (!t) return;
    $('tfState').textContent = t.enabled
      ? 'On. Signing in with the password also needs a code from your authenticator app. ' + t.backupLeft + (t.backupLeft === 1 ? ' backup code left.' : ' backup codes left.')
      : vm.passwordSet ? 'Off. Turn it on so a leaked password alone lets nobody in.'
        : 'Set a password first. The code is asked for together with it.';
    $('tfStart').hidden = t.enabled || !!tfStep;
    $('tfStart').disabled = locked || !vm.passwordSet;
    $('tfOff').hidden = !t.enabled || !!tfStep;
    $('tfOff').disabled = locked;
    $('tfSetup').hidden = tfStep !== 'setup';
    $('tfBackup').hidden = tfStep !== 'backup';
  }
  function tfShow(step) {
    tfStep = step;
    if (step !== 'setup') { $('tfQr').textContent = ''; $('tfKey').textContent = ''; $('tfCode').value = ''; }
    if (step !== 'backup') $('tfCodes').textContent = '';
    renderTotp(lockedSettings());
  }
  async function tfRun(fn) {
    $('tfErr').textContent = '';
    try { await fn(); } catch (e) { $('tfErr').textContent = e.message || String(e); }
    poll();
  }
  $('tfStart').addEventListener('click', () => tfRun(async () => {
    const j = await bridge.totp('begin');
    $('tfQr').replaceChildren(qrSvg(j.uri));
    $('tfKey').textContent = j.secret.replace(/(.{4})(?=.)/g, '$1 ');
    tfShow('setup');
    $('tfCode').focus();
  }));
  $('tfSetup').addEventListener('submit', (e) => {
    e.preventDefault();
    tfRun(async () => {
      const j = await bridge.totp('enable', $('tfCode').value);
      tfShow('backup');
      for (const c of j.backup) $('tfCodes').appendChild(el('li', { text: c }));
      $('tfDone').focus();
    });
  });
  $('tfOff').addEventListener('click', () => {
    if (confirm('Turn off two-step codes?\n\nThe password alone is then enough to connect. Your backup codes stop working.')) tfRun(() => bridge.totp('disable'));
  });
  $('tfCancel').addEventListener('click', () => { $('tfErr').textContent = ''; tfShow(''); });
  $('tfDone').addEventListener('click', () => tfShow(''));
  $('tfCopy').addEventListener('click', () => copyText($('tfKey').textContent.replace(/ /g, ''), 'Key copied'));
  $('tfCopyCodes').addEventListener('click', () => copyText([...$('tfCodes').children].map((n) => n.textContent).join('\n'), 'Codes copied'));

  $('supNew').addEventListener('click', () => run(() => bridge.support(true), vm.managed ? 'Answer the MyDesk prompt on this PC to create the code' : ''));
  $('supCancel').addEventListener('click', () => run(() => bridge.support(false), 'The code no longer works'));

  $('hsAutostart').addEventListener('change', async (e) => {
    try { await bridge.setAutostart(e.target.checked); toast(e.target.checked ? 'MyDesk starts with Windows' : 'MyDesk no longer starts with Windows', true); } catch (err) { fail(err); }
    poll();
  });
  $('pwForm').addEventListener('submit', async (e) => {
    e.preventDefault();
    const pw = $('pwNew').value, cf = $('pwConfirm').value;
    const err = validatePassword(pw, cf);
    $('pwErr').textContent = err;
    if (err) return;
    try {
      await bridge.setPassword(pw);
      $('pwNew').value = ''; $('pwConfirm').value = '';      // never kept
      toast('Unattended password saved', true);
      poll();
    } catch (ex) { $('pwErr').textContent = ex.message || String(ex); }
  });

  // ------------------------------------------------------------ incoming request modal
  const modal = $('reqModal');
  function renderRequests() {
    const now = Date.now();
    const live = new Set();
    for (const p of vm.pending) {
      live.add(p.rid);
      const d = deadlines.get(p.rid);
      if (!d) deadlines.set(p.rid, { end: now + p.expiresIn * 1000, total: Math.max(1, p.expiresIn) });
      else d.end = now + p.expiresIn * 1000;                  // trust the host's clock for the remaining time
    }
    for (const rid of [...deadlines.keys()]) if (!live.has(rid)) deadlines.delete(rid);
    const cur = vm.pending[0] || null;
    if (!cur) { closeModal(); return; }
    openModal(cur);
    $('reqQueue').hidden = vm.pending.length < 2;
    $('reqQueue').textContent = vm.pending.length > 1 ? (vm.pending.length - 1) + ' more waiting.' : '';
  }

  function openModal(p) {
    const changed = modalRid !== p.rid;
    if (modal.hidden) { lastFocus = document.activeElement; modal.hidden = false; tick = setInterval(updateCountdown, 250); }
    if (changed) {
      modalRid = p.rid;
      $('reqWho').textContent = p.name;
      $('reqSub').textContent = (p.ip && p.ip !== 'p2p' ? 'From ' + p.ip + '. ' : '') + 'Someone wants to use this device.';
      $('reqErr').textContent = '';
      const readOnly = vm.managed && isDesktop;
      $('reqAccept').disabled = readOnly; $('reqView').disabled = readOnly;
      // Only a request with a verified device key can be trusted (PROTOCOL_V2 B3b).
      $('reqDev').hidden = !p.deviceId;
      $('reqDev').textContent = p.deviceId ? 'Device ID ' + fmtHostId(p.deviceId) : '';
      const ts = $('reqTrust');
      ts.value = '0'; ts.dataset.prev = '0'; ts.disabled = readOnly;
      if (readOnly) $('reqErr').textContent = 'Service mode: accept in the MyDesk prompt on this PC. Here you can only reject.';
      $('reqReject').focus();
    }
    // re-checked on every poll: "Allow trusted devices" can be switched while the request is up
    const offer = trustOffer(vm.trust, p.deviceId, vm.managed);
    const row = $('reqTrustRow');
    if (offer !== 'offer' && !row.hidden) { $('reqTrust').value = '0'; $('reqTrust').dataset.prev = '0'; }
    row.hidden = offer !== 'offer';
    $('reqTrustOff').hidden = offer !== 'off' && offer !== 'prompt';
    $('reqTrustOff').textContent = offer === 'off' ? TRUST_OFF_HINT : offer === 'prompt' ? TRUST_PROMPT_HINT : '';
    updateCountdown();
  }
  function closeModal() {
    if (modal.hidden) return;
    modal.hidden = true; modalRid = '';
    clearInterval(tick); tick = 0;
    if (lastFocus && document.contains(lastFocus)) { try { lastFocus.focus(); } catch { /* ignore */ } }
    lastFocus = null;
  }
  function updateCountdown() {
    const d = deadlines.get(modalRid);
    if (!d) return;
    const left = countdownLeft(d.end, Date.now());
    $('reqLeft').textContent = left > 0 ? 'Expires in ' + fmtDuration(left) : 'Expired';
    $('reqBar').style.transform = 'scaleX(' + countdownFraction(left, d.total).toFixed(3) + ')';
    $('reqBar').parentNode.classList.toggle('low', left <= 10);
  }
  async function answer(action) {
    const rid = modalRid;
    if (!rid) return;
    $('reqErr').textContent = '';
    const p = vm.pending.find((x) => x.rid === rid);
    // trust_days only for Accept / View only, and only when the host verified a device key
    const days = action !== 'reject' && p && p.deviceId && !$('reqTrustRow').hidden ? normTrustDays($('reqTrust').value) : 0;
    try {
      await bridge.respond(rid, action, days);
      if (days !== 0) toast(trustedToast(days), true);
      deadlines.delete(rid);
      vm.pending = vm.pending.filter((p) => p.rid !== rid);
      if (vm.pending.length) { modalRid = ''; renderRequests(); } else closeModal();
      poll();
    } catch (e) {
      // the request stays up and answerable (e.g. the host refused the trust part)
      const msg = e && e.message ? e.message : String(e);
      $('reqErr').textContent = msg;
      toast(msg);
      poll();
    }
  }
  fillSelect($('reqTrust'), TRUST_REQUEST_CHOICES, 0);
  $('reqTrust').addEventListener('change', (e) => {
    const sel = e.target;
    if (sel.value === '-1') {
      const p = vm.pending.find((x) => x.rid === modalRid);
      if (!confirmAlways(p ? p.name : 'this device')) { sel.value = sel.dataset.prev || '0'; return; }
    }
    sel.dataset.prev = sel.value;
  });
  $('reqAccept').addEventListener('click', () => answer('accept'));
  $('reqView').addEventListener('click', () => answer('view'));
  $('reqReject').addEventListener('click', () => answer('reject'));
  document.addEventListener('keydown', (e) => {
    if (modal.hidden) return;
    // Escape on the trust list only closes that list; it must never reject the request by accident
    if (e.key === 'Escape' && e.target && e.target.tagName === 'SELECT') return;
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); answer('reject'); return; }
    if (e.key === 'Tab') {                                      // focus trap
      const items = [...modal.querySelectorAll('button, select')].filter((b) => !b.disabled && !b.closest('[hidden]'));
      if (!items.length) { e.preventDefault(); return; }
      const first = items[0], last = items[items.length - 1];
      if (!modal.contains(document.activeElement)) { e.preventDefault(); first.focus(); }
      else if (e.shiftKey && document.activeElement === first) { e.preventDefault(); last.focus(); }
      else if (!e.shiftKey && document.activeElement === last) { e.preventDefault(); first.focus(); }
    }
  }, true);
  document.addEventListener('focusin', (e) => {                 // keep focus inside while the modal is up
    if (!modal.hidden && !modal.contains(e.target)) { const b = $('reqReject'); if (b) b.focus(); }
  });

  // ------------------------------------------------------------ public
  start();
  return {
    /** Called by the shell whenever the visible tab changes. */
    setTab(name) {
      if (name === 'sessions') { unread = 0; hooks.onUnread(0); renderLive(); const l = $('hostChatLog'); l.scrollTop = l.scrollHeight; }
    },
    refresh: poll,
    fmtHostId,
    /** This device's own MyDesk ID and name (empty until the first poll). */
    self: () => ({ id: vm.id, name: vm.name }),
    history: () => vm.history,
    /** Wake a device in this device's own network, or null when this platform can't. */
    wake: can('wake') ? (mac) => bridge.wake(mac) : null,
    /** A fresh support code for this device; in service mode someone first answers the prompt. */
    async supportCode() {
      await bridge.support(true);
      for (let i = 0; i < 60; i++) {
        const s = viewModel(await bridge.getState()).support;
        if (s && s.code) return s.code;
        await new Promise((r) => setTimeout(r, 1000));
      }
      throw new Error('No support code was created.');
    },
    /** A phone hosts only while "Share this phone" is on. */
    sharing: () => !isAndroid || vm.platform.hosting,
    async startSharing() {
      await bridge.setHosting(true);
      for (let i = 0; i < 40; i++) {
        vm = viewModel(await bridge.getState());
        if (vm.platform.hosting && vm.online.kind === 'ok') return;
        await new Promise((r) => setTimeout(r, 500));
      }
      throw new Error('This phone could not go online. Check its internet connection.');
    },
    stopSharing: () => run(() => bridge.setHosting(false)),
    clearHistory: () => run(() => bridge.clearHistory(), 'History cleared'),
    setImmersive: (on) => { if (typeof bridge.setImmersive === 'function') bridge.setImmersive(on).catch(() => {}); },
    hasImmersive: () => typeof bridge.setImmersive === 'function',
  };
}
