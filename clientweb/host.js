// "This device" host panels. Only started when a HostBridge exists (see hostbridge.js).
// Security: every host/remote-provided string reaches the DOM through textContent (util.el), never innerHTML.
import { $, el, toast } from './util.js';
import {
  viewModel, fmtDuration, countdownLeft, countdownFraction, permSummary, validatePassword, fmtHostId,
} from './hostbridge.js';

const POLL_MS = 1000;
const CHAT_KEEP = 200;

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
    renderRequests();
    $('navStatus').hidden = false;
    setPill($('navPill'), pillState());
    const n = vm.sessions.length;
    $('navBadge').hidden = unread === 0;
    $('navBadge').textContent = unread > 99 ? '99+' : String(unread);
    $('hostCard').hidden = false;
    $('aboutVer').textContent = vm.version ? 'MyDesk ' + vm.version : '';
    $('noSessions').hidden = n > 0;
    if (typeof hooks.onState === 'function') hooks.onState(vm);
  }

  function renderCard() {
    $('hostId').textContent = vm.idText || '—';
    $('hostCopy').disabled = !vm.id;
    $('hostName').textContent = vm.name;
    $('hostFp').textContent = vm.fingerprint || '—';
    $('hostPw').textContent = vm.passwordSet ? 'Set' : 'Not set. Others need your approval.';
    setPill($('hostPill'), pillState());
    const err = $('hostErr');
    err.hidden = !(vm.serverError && vm.online.kind !== 'ok');
    err.textContent = vm.serverError;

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
      stat('stAccess', p.accessibility, 'On', 'Off (view only)', typeof bridge.openAccessibilitySettings === 'function');
      stat('stBattery', p.batteryExempt, 'Unrestricted', 'Restricted', typeof bridge.requestBatteryExemption === 'function');
    }
  }
  function stat(id, ok, yes, no, canAct) {
    const li = $(id);
    li.className = 'st ' + (ok ? 'ok' : 'bad');
    li.querySelector('.st-v').textContent = ok ? yes : no;
    li.querySelector('button').hidden = ok || !canAct;
  }

  $('hostCopy').addEventListener('click', async () => {
    const text = vm.id;
    if (!text) return;
    try { await navigator.clipboard.writeText(text); toast('ID copied', true); return; } catch { /* fall back */ }
    try {
      const r = document.createRange(); r.selectNodeContents($('hostId'));
      const s = getSelection(); s.removeAllRanges(); s.addRange(r);
      toast(document.execCommand('copy') ? 'ID copied' : 'Select the ID and copy it', true);
    } catch { toast('Select the ID and copy it'); }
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

  // ------------------------------------------------------------ sessions + chat
  function renderSessions() {
    const sig = vm.sessions.map((x) => [x.sid, x.name, x.ip, x.since, x.relay ? 1 : 0, +x.perm.input, +x.perm.clipboard, +x.perm.files].join('~')).join('|') + '#' + vm.managed;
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
    dc.addEventListener('click', () => { if (confirm('Disconnect ' + x.name + '?')) run(() => bridge.disconnect(x.sid), 'Disconnected'); });
    const head = el('div', { class: 'sess-head' }, [
      el('div', { class: 'sess-who' }, [el('span', { class: 'sess-name', text: x.name }), sub]),
      dc,
    ]);
    const perms = el('div', { class: 'perms' });
    const defs = [['input', 'Control mouse and keyboard'], ['clipboard', 'Clipboard'], ['files', 'File transfer']];
    for (const [key, label] of defs) {
      const cb = el('input', { type: 'checkbox', role: 'switch' });
      cb.checked = !!x.perm[key];
      if (isAndroid && key === 'files') { cb.disabled = true; }
      cb.addEventListener('change', () => {
        const next = Object.assign({}, x.perm, { [key]: cb.checked });
        run(() => bridge.setPerm(x.sid, next));
      });
      const sm = isAndroid && key === 'files' ? el('small', { text: 'Not available on Android yet.' }) : null;
      const text = el('span', { class: 'switch-text' }, [el('b', { text: label })].concat(sm ? [sm] : []));
      perms.appendChild(el('label', { class: 'switch-row' }, [text, cb, el('span', { class: 'switch', 'aria-hidden': 'true' })]));
    }
    const card = el('article', { class: 'sess', 'aria-label': 'Session with ' + x.name }, [head, perms]);
    card.appendChild(el('p', { class: 'note', text: permSummary(x.perm).join(', ') }));
    return card;
  }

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
  const lockedSettings = () => vm.managed || vm.platform.service;
  function renderSettings() {
    $('hostSettings').hidden = false;
    const locked = lockedSettings();
    $('hsService').hidden = !locked;
    $('hsName').disabled = locked; $('hsInteractive').disabled = locked; $('hsSave').disabled = locked;
    $('pwNew').disabled = locked; $('pwConfirm').disabled = locked; $('pwSave').disabled = locked;
    if (!dirty.settings) {
      if (document.activeElement !== $('hsName')) $('hsName').value = vm.name;
      $('hsInteractive').checked = vm.interactive;
    }
    const auto = $('hsAutostart');
    $('hsAutoRow').hidden = !(isDesktop && typeof bridge.setAutostart === 'function');
    if (document.activeElement !== auto) auto.checked = vm.platform.autostart;
    auto.disabled = locked && !vm.platform.has.includes('autostart');
    $('pwState').textContent = vm.passwordSet
      ? 'A password is set. Setting a new one replaces it.'
      : 'No password set. Every connection needs someone here to accept it.';
    $('pwSave').textContent = vm.passwordSet ? 'Change password' : 'Set password';
  }
  for (const id of ['hsName', 'hsInteractive']) $(id).addEventListener('input', () => { dirty.settings = true; });
  $('hsSave').addEventListener('click', async () => {
    $('hsErr').textContent = '';
    const name = $('hsName').value.trim();
    if (!name) { $('hsErr').textContent = 'Give this device a name.'; return; }
    try {
      await bridge.saveSettings({ name: name.slice(0, 64), interactive: $('hsInteractive').checked });
      dirty.settings = false;
      toast('Device settings saved', true);
      poll();
    } catch (e) { $('hsErr').textContent = e.message || String(e); }
  });
  $('hsAutostart').addEventListener('change', async (e) => {
    try { await bridge.setAutostart(e.target.checked); toast(e.target.checked ? 'MyDesk will start with Windows' : 'Autostart off', true); } catch (err) { fail(err); }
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
      if (readOnly) $('reqErr').textContent = 'Service mode: accept in the MyDesk prompt on this PC. Here you can only reject.';
      $('reqReject').focus();
    }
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
    try {
      await bridge.respond(rid, action);
      deadlines.delete(rid);
      vm.pending = vm.pending.filter((p) => p.rid !== rid);
      if (vm.pending.length) { modalRid = ''; renderRequests(); } else closeModal();
      poll();
    } catch (e) { $('reqErr').textContent = e.message || String(e); poll(); }
  }
  $('reqAccept').addEventListener('click', () => answer('accept'));
  $('reqView').addEventListener('click', () => answer('view'));
  $('reqReject').addEventListener('click', () => answer('reject'));
  document.addEventListener('keydown', (e) => {
    if (modal.hidden) return;
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); answer('reject'); return; }
    if (e.key === 'Tab') {                                      // focus trap
      const items = [...modal.querySelectorAll('button')].filter((b) => !b.disabled);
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
      if (name === 'sessions') { unread = 0; hooks.onUnread(0); $('navBadge').hidden = true; const l = $('hostChatLog'); l.scrollTop = l.scrollHeight; }
    },
    refresh: poll,
    fmtHostId,
    /** This device's own MyDesk ID and name (empty until the first poll). */
    self: () => ({ id: vm.id, name: vm.name }),
    history: () => vm.history,
    clearHistory: () => run(() => bridge.clearHistory(), 'History cleared'),
    setImmersive: (on) => { if (typeof bridge.setImmersive === 'function') bridge.setImmersive(on).catch(() => {}); },
    hasImmersive: () => typeof bridge.setImmersive === 'function',
  };
}
