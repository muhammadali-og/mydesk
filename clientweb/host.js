// "This device" host panels. Only started when a HostBridge exists (see hostbridge.js).
// Security: every host/remote-provided string reaches the DOM through textContent (util.el), never innerHTML.
import { $, el, toast, ask, copyText, whole } from './util.js';
import { scene, words } from './place.js';
import { sunrise } from './stage.js';
import { icon } from './icons.js';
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
 * @param {{isSessionsTabOpen:()=>boolean}} hooks
 */
export function initHost(bridge, hooks) {
  let vm = viewModel(null);
  let polling = false, timer = 0, tick = 0;
  let sessSig = '', lanSig = '';
  let chatLast = 0, chatFetching = false;
  const news = () => chat.filter((m) => m.fresh);        // what came in while Sessions was not open
  const chat = [];
  const deadlines = new Map();       // rid -> {end, total}
  let modalRid = '';
  const dirty = { settings: false };
  const isAndroid = bridge.kind === 'android';
  const isDesktop = bridge.kind === 'desktop';

  // ------------------------------------------------------------ small helpers
  const fail = (e) => toast(e && e.message ? e.message : String(e));
  async function run(fn, okMsg) {
    try { const r = await fn(); if (okMsg) toast(okMsg, true); poll(); return r; } catch (e) { fail(e); poll(); return null; }
  }
  // Android: when sharing is off the phone is only a client; "Offline"/"Connecting…" would be misleading
  const pillState = () => (isAndroid && !vm.platform.hosting ? { kind: 'off', text: 'Not shared' } : vm.online);
  const MARK = { ok: 'on', warn: 'ask', off: 'off', bad: 'off' };
  function setPill(node, st) {
    const text = st.text.replace('…', '');
    if (node.dataset.is === st.kind + text) return;              // it is read out when it changes
    node.dataset.is = st.kind + text;
    node.replaceChildren(el('span', { class: 'mark ' + MARK[st.kind], 'aria-hidden': 'true' }), document.createTextNode(text));
  }
  const can = (name) => typeof bridge[name] === 'function';
  function fillSelect(sel, choices, value) {
    sel.textContent = '';
    for (const c of choices) sel.appendChild(el('option', { value: String(c.days), text: c.label }));
    sel.value = String(value);
  }
  /** "Always" trust needs a second, explicit yes (PROTOCOL_V2 B3b). */
  const confirmAlways = (name) => ask('Trust ' + name + ' with no expiry?\n\n' + TRUST_ALWAYS_WARNING, 'Trust for good', true);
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
      const st = { kind: 'bad', text: 'Not running' };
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
    const ways = whoCanGetIn(), open = !ways[0].startsWith('Nobody');
    $('noSessNote').textContent = ways.join(' ');
    if ($('acSum').dataset.is !== ways.join()) {
      $('acSum').dataset.is = ways.join();
      $('acSum').replaceChildren(...ways.map((t) => (t.startsWith('The screen') ? el('li', { class: 'but', text: t }) : el('li', null, [el('span', { class: 'mark ' + (open ? 'on' : 'off'), 'aria-hidden': 'true' }), el('span', { text: t })]))));
    }
    if (typeof hooks.onState === 'function') hooks.onState(vm);
  }

  /** What all the switches together mean, a sentence for each way in. */
  function whoCanGetIn() {
    if (isAndroid && !vm.platform.hosting) return ['Nobody can reach this phone: it is not shared.'];
    const out = [], n = vm.trust.enabled ? vm.trusted.length : 0;
    if (vm.interactive) out.push('Whoever has the ID can ask, and someone here says yes or no.');
    if (vm.passwordSet) out.push('With the password' + (vm.totp && vm.totp.enabled ? ' and a two-step code' : '') + ' they get in without asking.');
    if (n) out.push(n === 1 ? vm.trusted[0].name + ' gets in without asking and without a password.' : n + ' trusted devices get in without asking and without a password.');
    if (vm.support && vm.support.code) out.push('One person gets in without asking with the support code on Home.');
    if (out.length && vm.platform && vm.platform.has.includes('captureMode') && vm.platform.captureMode !== 'always') out.push('The screen is shown only after someone allows it on this phone, because unattended access is off. Whoever connects while it is shown sees it too.');
    return out.length ? out : ['Nobody can get in: requests are off and no password is set.'];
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
      $('updGet').textContent = us.busy ? (us.progress ? 'Downloading, ' + us.progress + '%' : 'Downloading') : 'Update now';
      if (updAsked >= 0 && us.checked !== updAsked) {
        updAsked = -1;
        $('hsUpdCheck').disabled = false;
        $('hsUpdTxt').textContent = us.checkError || (up ? isThere(up.version) : newest());
      }
    }
    if (!up) return;
    $('updTxt').textContent = 'MyDesk ' + up.version + ' is ready to install';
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
    b.textContent = 'Downloading';
    await run(() => bridge.installUpdate(), 'Windows now asks for permission to install the update');
    b.disabled = false;
    b.textContent = 'Update now';
  });

  /** What a visitor can do. Never a sentence that begins with the name, which they chose: "Nobody can see this PC". */
  const doing = (perm) => 'can see ' + (perm.input ? 'and control ' : '') + 'this ' + (isAndroid ? 'phone' : 'PC');
  const quoted = (name) => '“' + name + '”';
  // "Someone is on this device": on every page but Sessions, which says it itself. The number on the tab: visitors, nothing else.
  function renderLive() {
    const n = vm.sessions.length;
    const badge = $('navBadge');
    badge.hidden = n === 0;
    badge.textContent = String(n);
    badge.setAttribute('aria-label', n + ' connected');
    const one = n === 1 ? vm.sessions[0] : null, fresh = news(), last = fresh[fresh.length - 1];
    $('connBanner').hidden = n === 0 || hooks.isSessionsTabOpen();
    // who is here stays readable, whatever they write
    $('connBannerTxt').textContent = !n ? '' : (one ? 'Someone ' + doing(one.perm) + ': ' + quoted(one.name) : n + ' devices are connected to this one: ' + vm.sessions.map((x) => quoted(x.name)).join(', '));
    $('connBannerMsg').textContent = last ? (fresh.length > 1 ? fresh.length + ' new messages, the last' : 'Message') + (one ? '' : ' from ' + quoted(last.name)) + ': ' + last.text.slice(0, 140) : '';
    const at = one ? hooks.placeOf(one.deviceId) : null, pic = $('connBannerPic');
    pic.hidden = !at || !at.fp;                          // only a device from the address book has a view here; a name proves nothing
    if (!pic.hidden && pic.dataset.fp !== at.fp) { pic.dataset.fp = at.fp; pic.innerHTML = scene(at.fp, 72, 56); }
    $('connBannerTime').textContent = one ? 'Connected for ' + fmtDuration(Date.now() / 1000 - one.since) : '';
    $('connBannerOpen').textContent = last ? 'Answer' : 'Show';
    $('connBannerEnd').hidden = !one;
  }
  $('connBannerOpen').addEventListener('click', () => document.querySelector('.tab[data-tab="sessions"]').click());
  $('connBannerEnd').addEventListener('click', async () => {
    const x = vm.sessions[0];
    if (vm.sessions.length !== 1) return;
    const trusted = !!trustKeyFor(x.deviceId);
    if (await ask(disconnectPrompt(x.name, trusted), 'Disconnect', true)) run(() => bridge.disconnect(x.sid, false), trusted ? 'Disconnected. It is still trusted.' : 'Disconnected');
  });

  // This device's own view: by day while it can be reached.
  let ownLook = '', ownDay = false;
  const tiny = matchMedia('(max-width: 699px)');
  function renderOwn(awake, shared) {
    const fp = shared ? vm.fingerprint : '', w = tiny.matches ? 104 : 136, h = tiny.matches ? 128 : 148, look = fp + w;
    if (look === ownLook && awake === ownDay) return;
    const pic = $('ownPlace'), draw = scene(fp, w, h, { night: !awake });
    if (look === ownLook && awake && pic.lastElementChild) {
      const old = pic.lastElementChild;
      old.insertAdjacentHTML('afterend', draw);
      sunrise(old.nextElementSibling, () => old.remove());
    } else pic.innerHTML = draw;
    ownLook = look; ownDay = awake;
    pic.disabled = !fp;
    $('selfPic').innerHTML = scene(vm.fingerprint, 440, 172);
    $('setMePic').innerHTML = scene(fp, 272, 104, { night: !awake });
    $('selfWords').textContent = words(vm.fingerprint);
  }
  $('ownPlace').addEventListener('click', () => $('selfDlg').showModal());

  function renderCard() {
    const shared = !isAndroid || vm.platform.hosting;
    renderOwn(shared && vm.online.kind === 'ok', shared);
    $('hostWhat').textContent = shared ? vm.name : 'Nobody can reach this phone';
    $('hostId').hidden = !shared;
    $('hostId').textContent = vm.idText || '—';
    $('hostCopy').disabled = $('hostLink').disabled = !vm.id;
    $('hostName').textContent = vm.name;
    $('hostFp').textContent = vm.fingerprint || '—';
    $('hostPw').textContent = vm.passwordSet ? 'Set' : 'Not set';
    setPill($('hostPill'), pillState());
    const err = $('hostErr');
    err.hidden = !(vm.serverError && vm.online.kind !== 'ok');
    err.textContent = vm.serverError;

    const sup = vm.support;
    const code = !!(sup && sup.code) && shared;
    $('supOn').hidden = !code;
    $('supOff').hidden = !shared;
    $('supNew').hidden = !sup || code;               // the ID is needed with the code too
    if (sup) {
      $('supCode').textContent = sup.code ? fmtSupportCode(sup.code) : '';
      $('supLeft').textContent = 'It lets one person in and ends in ' + fmtDuration(sup.expiresIn);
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
        ? 'The screen stays ready, so you can get in when nobody is at the phone.'
        : 'The screen is shown only while someone is connected, and you confirm it here each time.';
      if (always) stat('stCapture', p.capture, 'Ready', 'Needed', typeof bridge.requestCapture === 'function');
      else stat('stCapture', p.capture, 'Sharing now', vm.sessions.length ? 'Waiting for you' : 'When someone connects', vm.sessions.length > 0 && typeof bridge.requestCapture === 'function');
      stat('stAccess', p.accessibility, 'On', p.controllable ? 'Off, others can only watch' : 'This version can’t be controlled, only watched', typeof bridge.openAccessibilitySettings === 'function');
      $('stAccessBtn').textContent = p.controllable ? 'Turn on' : 'Get it';
      $('hostSwitchNote').textContent = 'Whoever you let in can see ' + (p.controllable ? 'and control ' : '') + 'this screen.';
      stat('stBattery', p.batteryExempt, 'On', 'Android may put MyDesk to sleep', typeof bridge.requestBatteryExemption === 'function');
      stat('stNotif', p.notifications, 'On', 'Off, so you miss requests', typeof bridge.openNotificationSettings === 'function');
      if (!p.has.includes('notifications')) $('stNotif').hidden = true;
    }
  }
  function stat(id, ok, yes, no, canAct) {
    const li = $(id);
    li.className = 'st';
    li.hidden = ok || !canAct;                     // only what still has to be done
    li.querySelector('.st-v').textContent = ok ? yes : no;
    li.querySelector('button').hidden = !canAct;
  }

  async function copy(text, okMsg) { if (await copyText(text)) toast(okMsg, true); else toast('Could not copy. Select the text and copy it yourself.'); }
  $('supCopy').addEventListener('click', () => { const s = $('supCode').textContent; if (s) copy(s, 'Code copied'); });
  $('hostCopy').addEventListener('click', () => { if (vm.id) copy(vm.id, 'ID copied'); });
  // Only the ID, never a support code: a message can be passed on.
  $('hostLink').addEventListener('click', () => {
    if (vm.id) copy('https://muhammadali-og.github.io/mydesk/#connect=' + vm.id, 'Link copied. Send it to the person who should connect. You are asked before they get in.');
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
  }

  function sessionCard(x) {
    const dur = el('span', { 'data-since': String(x.since) });
    const sub = el('p', { class: 'sess-can' });
    sub.append('It ' + doing(x.perm) + ', connected for ', dur, (x.ip === 'p2p' ? '' : ', from ' + (x.ip || 'an unknown address')) + (x.relay ? ', through a relay server' : '') + (x.deviceId ? ', ' + whole('ID ' + fmtHostId(x.deviceId)) : ''));
    const dc = el('button', { type: 'button', class: 'btn danger', text: 'Disconnect' });
    const wasTrusted = !!trustKeyFor(x.deviceId);
    dc.addEventListener('click', async () => {
      if (await ask(disconnectPrompt(x.name, wasTrusted), 'Disconnect', true)) run(() => bridge.disconnect(x.sid, false), wasTrusted ? 'Disconnected. It is still trusted.' : 'Disconnected');
    });
    const pic = el('div', { class: 'pic', 'aria-hidden': 'true' });
    pic.innerHTML = scene(hooks.placeOf(x.deviceId).fp, 88, 64);
    const head = el('div', { class: 'sess-head' }, [pic, el('div', { class: 'sess-who' }, [el('h2', { class: 'sess-name', text: x.name }), sub]), dc]);
    const perms = el('div', { class: 'perms' });
    const defs = [['input', 'Use mouse and keyboard', 'keyboard'], ['clipboard', 'Use the clipboard', 'clip'], ['files', 'Send and fetch files', 'files']];
    if (vm.admin !== null) defs.push(['admin', 'Use Windows as administrator', 'shield']);
    for (const [key, label, pic] of defs) {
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
      perms.appendChild(el('label', { class: 'switch-row opt' }, [el('i', { class: 'tile' }, [icon(pic)]), text, cb, el('span', { class: 'switch', 'aria-hidden': 'true' })]));
    }
    const card = el('article', { class: 'card', 'aria-label': 'Session with ' + x.name }, [head]);
    const trust = trustBlock(x);
    if (x.offer && typeof hooks.onSwitch === 'function') {
      const go = el('button', { type: 'button', class: 'btn primary', text: 'See their screen' });
      go.addEventListener('click', async () => {
        await run(() => bridge.disconnect(x.sid, false));
        hooks.onSwitch(x.offer.id, x.offer.code);
      });
      card.appendChild(el('div', { class: 'notice' }, [el('span', { text: x.name + ' wants to show you their screen. This session ends first.', class: 'notice-t' }), go]));
    }
    card.appendChild(perms);
    if (trust) card.appendChild(trust);
    if (wasTrusted) {
      const forget = el('button', { type: 'button', class: 'btn plain danger', text: 'Disconnect and ask me next time' });
      forget.addEventListener('click', async () => {
        if (await ask(disconnectPrompt(x.name, true, true), 'Disconnect', true)) run(() => bridge.disconnect(x.sid, true), 'Disconnected. That device is no longer trusted.');
      });
      card.appendChild(forget);
    }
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
      const box = el('div', { class: 'trust-line' }, [el('span', null, [document.createTextNode('Trusted: gets in without asking. '), exp])]);
      const key = trustKeyFor(x.deviceId);
      if (key && can('untrust')) {
        const rm = el('button', { type: 'button', class: 'btn', text: 'Remove trust', 'aria-label': 'Remove trust for ' + x.name });
        rm.addEventListener('click', () => run(() => bridge.untrust(key), x.name + ' is no longer trusted'));
        box.appendChild(rm);
      }
      return box;
    }
    const offer = trustOffer(vm.trust, x.deviceId, vm.managed);
    if (offer === 'off') return el('p', { class: 'note', text: TRUST_OFF_HINT });   // hosts refuse grants while switched off
    if (offer === 'prompt') return el('p', { class: 'note', text: TRUST_PROMPT_HINT }); // service mode: no card trust
    if (offer !== 'offer' || !can('trustSession')) return null;
    const open = el('button', { type: 'button', class: 'btn', text: 'Let it in without asking from now on', 'aria-expanded': 'false' });
    const sel = el('select', { 'aria-label': 'Trust ' + x.name + ' for' });
    fillSelect(sel, TRUST_SESSION_CHOICES, 7);
    const ok = el('button', { type: 'button', class: 'btn primary', text: 'Trust' });
    const cancel = el('button', { type: 'button', class: 'btn', text: 'Cancel' });
    const row = el('div', { class: 'trust-row' }, [sel, ok, cancel]);
    row.hidden = true;
    const toggle = (on) => {
      row.hidden = !on; open.hidden = on; open.setAttribute('aria-expanded', String(on));
      (on ? sel : open).focus();
    };
    open.addEventListener('click', () => toggle(true));
    cancel.addEventListener('click', () => toggle(false));
    ok.addEventListener('click', async () => {
      const days = normTrustDays(sel.value);
      if (days === 0) return;
      if (days === -1 && !await confirmAlways(x.name)) return;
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
      key: d.key, name: d.name, until: d.until, at: hooks.placeOf(d.id),
      sub: [d.id ? 'Device ' + whole('ID ' + fmtHostId(d.id)) : '', fmtExpiry(d.until), fmtLastUsed(d.lastUsed)].filter(Boolean),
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
      const main = el('div', { class: 'bmeta' }, [
        el('span', { class: 'bname', text: r.name }),
        el('span', { class: 'bsub' }, [...r.sub, r.chips.join(', '), r.via].filter(Boolean).map((t) => el('span', { text: t }))),
      ]);
      const pic = el('div', { class: 'pic', 'aria-hidden': 'true' }), acts = el('div', { class: 'row acts' }), row = el('div', { class: 'rowbox', role: 'listitem' }, [pic, main, acts]);
      pic.innerHTML = scene(r.at.fp, 72, 56, r.at);              // our own drawing, made of numbers from the fingerprint
      const choices = can('retrust') ? retimeChoices(r.until, vm.managed) : [];
      if (choices.length) {
        const sel = el('select', { 'aria-label': 'Change how long ' + r.name + ' may connect without asking' });
        sel.appendChild(el('option', { value: '', text: 'Change time' }));
        for (const c of choices) sel.appendChild(el('option', { value: String(c.days), text: c.days < 0 ? 'Always' : c.label + ' from now' }));
        sel.addEventListener('change', async () => {
          const days = normTrustDays(sel.value);
          sel.value = '';
          if (days === 0 || (days === -1 && !await confirmAlways(r.name))) return;
          run(() => bridge.retrust(r.key, days), trustedToast(days));
        });
        acts.appendChild(sel);
      }
      if (canRemove) {
        const rm = el('button', { type: 'button', class: 'btn danger', text: 'Remove', 'aria-label': 'Remove ' + r.name + ' from trusted devices' });
        rm.addEventListener('click', () => run(() => bridge.untrust(r.key), r.name + ' is no longer trusted'));
        acts.appendChild(rm);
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
    hooks.openSettings('accessCard');
  });
  $('tdClear').addEventListener('click', async () => {
    const n = vm.trusted.length;
    if (!n) return;
    if (!await ask('Remove all ' + n + ' trusted device' + (n === 1 ? '' : 's') + '?\n\nThey will need someone to accept, or the password, to connect again. ' +
      'Devices connected now stay connected until you disconnect them.', 'Remove all', true)) return;
    run(() => bridge.clearTrusted(), 'All trusted devices removed');
  });

  function renderChatTargets() {
    const sel = $('hostChatTo');
    const prev = sel.value;
    sel.textContent = '';
    for (const x of vm.sessions) sel.appendChild(el('option', { value: x.sid, text: x.name }));
    if (vm.sessions.some((x) => x.sid === prev)) sel.value = prev;
    const none = vm.sessions.length === 0;
    sel.hidden = vm.sessions.length < 2;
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
        chat.push({ n, sid: String(m.sid || ''), name: typeof m.name === 'string' ? m.name : '', from: m.from === 'local' ? 'local' : 'remote', text: m.text.slice(0, 4000), fresh: m.from !== 'local' && !hooks.isSessionsTabOpen() });
        added++;
      }
      while (chat.length > CHAT_KEEP) chat.shift();
      if (added) { renderChat(); renderLive(); }
    } catch { /* retried on the next poll */ } finally { chatFetching = false; }
  }

  function renderChat() {
    const log = $('hostChatLog');
    const stick = log.scrollTop + log.clientHeight >= log.scrollHeight - 24;
    log.textContent = '';
    for (const m of chat) {
      const many = vm.sessions.length > 1;
      const who = m.from === 'local' ? 'You' + (many && m.name ? ' to ' + m.name : '') : (m.name || 'They');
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
      const rm = el('button', { type: 'button', class: 'btn', text: 'Stop sharing', 'aria-label': 'Stop sharing ' + name });
      rm.addEventListener('click', () => run(() => bridge.removeFolder(name), name + ' is no longer shared'));
      box.appendChild(el('div', { class: 'rowbox' }, [el('span', { class: 'bmeta' }, [el('span', { class: 'bname', text: name })]), rm]));
    }
  }
  $('fdAdd').addEventListener('click', () => run(() => bridge.pickFolder()));

  function renderSettings() {
    $('hostSettings').hidden = $('accessCard').hidden = false;
    const locked = lockedSettings(), up = can('openUpdate') && vm.update;
    $('setMe').hidden = false;
    $('setMeName').textContent = vm.name;
    setPill($('setMeState'), pillState());
    const say = (id, t) => { $(id).dataset.sub = t; };
    say('accessCard', [vm.interactive && 'Requests', vm.passwordSet && 'password', vm.trust.enabled && vm.trusted.length && vm.trusted.length + ' trusted'].filter(Boolean).join(', ').replace(/^p/, 'P') || 'Nobody');
    say('hostSettings', vm.name);
    say('folderCard', vm.folders && vm.folders.length ? vm.folders.length + ' shared' : 'None');
    say('updCard', up ? up.version + ' is ready' : vm.version);
    say('svcCard', isDesktop && vm.serviceSwitch.available ? 'Service mode ' + (vm.managed ? 'on' : 'off') : '');
    $('updVer').textContent = 'MyDesk ' + vm.version;
    if (!$('hsUpdTxt').textContent && up) $('hsUpdTxt').textContent = isThere(up.version);
    $('hsService').hidden = !(vm.managed || locked);
    $('hsServiceAsk').hidden = !vm.elevate;
    $('hsServiceCli').hidden = !!vm.elevate;
    $('hsName').disabled = locked; $('hsInteractive').disabled = locked; $('hsSave').disabled = locked;
    $('pwNew').disabled = locked; $('pwConfirm').disabled = locked; $('pwSave').disabled = locked;
    if (document.activeElement !== $('hsInteractive')) $('hsInteractive').checked = vm.interactive;
    $('hsSave').hidden = !dirty.settings;
    if (!dirty.settings) {
      if (document.activeElement !== $('hsName')) $('hsName').value = vm.name;
    }
    const upd = $('hsUpdate');
    $('hsUpdRow').hidden = $('hsUpdNow').hidden = vm.updateCheck === null || !can('checkUpdate');
    if (document.activeElement !== upd) upd.checked = vm.updateCheck !== false;
    upd.disabled = locked;
    $('updCard').hidden = $('hsUpdRow').hidden;
    $('aboutVer').hidden = !$('updCard').hidden;            // it stands there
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
    $('pwState').textContent = vm.passwordSet ? 'Set' : 'Not set';
    $('pwSave').textContent = vm.passwordSet ? 'Change password' : 'Set password';
    renderServiceMode();
    $('svcCard').hidden = $('smRow').hidden && $('exitRow').hidden;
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
    if (!await ask(on ? SERVICE_ON_CONFIRM : SERVICE_OFF_CONFIRM, on ? 'Turn on' : 'Turn off')) return;
    $('smErr').textContent = '';
    try {
      await bridge.setServiceMode(on);
      if (!on) smAskedAt = Date.now(); // "on" reports its progress in the state (busy, error)
      renderServiceMode();
    } catch (e) { $('smErr').textContent = e.message || String(e); }
  });
  $('exitRow').hidden = !can('exitApp');
  $('exitBtn').addEventListener('click', async () => {
    if (!await ask('Exit MyDesk?\n\nNobody can connect to this PC, trusted devices neither, until MyDesk is opened here again.' +
      (vm.platform.autostart ? '\n\nStart with Windows is on, so MyDesk also starts the next time you sign in.' : '') +
      (vm.sessions.length ? '\n\nA device is connected right now. It is disconnected and can’t come back by itself.' : ''), 'Exit MyDesk', true)) return;
    $('exitBtn').disabled = true;
    try { await bridge.exitApp(); } catch (e) { fail(e); }
    $('exitBtn').disabled = false;
  });
  $('hsName').addEventListener('input', () => { dirty.settings = true; $('hsSave').hidden = false; });
  $('hsInteractive').addEventListener('change', (e) => run(() => bridge.saveSettings({ interactive: e.target.checked })));
  $('hsSave').addEventListener('click', async () => {
    $('hsErr').textContent = '';
    const name = $('hsName').value.trim();
    if (!name) { $('hsErr').textContent = 'Give this device a name.'; return; }
    try {
      await bridge.saveSettings({ name: name.slice(0, 64) });
      dirty.settings = false;
      toast('Name saved', true);
      poll();
    } catch (e) { $('hsErr').textContent = e.message || String(e); }
  });
  $('hsUpdCheck').addEventListener('click', async () => {
    const b = $('hsUpdCheck'), say = (t) => { $('hsUpdTxt').textContent = t; };
    b.disabled = true;
    say('Looking');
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
  $('hsAdmin').addEventListener('change', async (e) => {
    const on = e.target.checked;
    if (!on && !await ask('Switch this off?\n\nFrom far away you can’t switch it back on.', 'Switch off', true)) { e.target.checked = true; return; }
    run(() => bridge.saveSettings({ unattended_admin: on })).then((r) => { if (!r) e.target.checked = !on; });
  });

  $('hsAudio').addEventListener('change', (e) => run(() => bridge.saveSettings({ audio: e.target.checked })));

  // Two-step codes. The secret and the backup codes only exist in this panel, until it is closed.
  let tfStep = '';                                   // '' | 'setup' | 'backup'
  function renderTotp(locked) {
    const t = vm.totp;
    $('tfBox').hidden = !t;
    if (!t) return;
    $('tfVal').textContent = t.enabled ? 'On' : 'Off';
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
      $('tfCopyCodes').focus();
    });
  });
  $('tfOff').addEventListener('click', async () => {
    if (await ask('Turn off two-step codes?\n\nThe password alone is then enough to connect. Your backup codes stop working.', 'Turn off', true)) tfRun(() => bridge.totp('disable'));
  });
  $('tfCancel').addEventListener('click', () => { $('tfErr').textContent = ''; tfShow(''); });
  $('tfDone').addEventListener('click', () => tfShow(''));
  $('tfCopy').addEventListener('click', () => copy($('tfKey').textContent.replace(/ /g, ''), 'Key copied'));
  $('tfCopyCodes').addEventListener('click', () => copy([...$('tfCodes').children].map((n) => n.textContent).join('\n'), 'Codes copied'));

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
      $('pwFold').open = false;
      toast('Password saved', true);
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
    const cur = vm.pending.find((p) => p.rid === modalRid) || vm.pending[0] || null;     // the list comes in any order: the one on screen stays
    if (!cur) { closeModal(); return; }
    openModal(cur);
    const more = vm.pending.length > 1;
    if ($('reqQueue').hidden === more) shownAt = Date.now();      // the line moves the buttons: the moment of safety starts again
    $('reqQueue').hidden = !more;
    $('reqQueue').textContent = vm.pending.length > 1 ? (vm.pending.length - 1) + ' more waiting after this one' : '';
  }

  let shownAt = 0;
  function openModal(p) {
    if (!modal.open) { modal.showModal(); clearInterval(tick); tick = setInterval(updateCountdown, 250); }
    if (modalRid !== p.rid) {
      modalRid = p.rid;
      shownAt = Date.now();
      // In service mode only the prompt on this PC's own screen may let someone in: no dead buttons here.
      const readOnly = vm.managed && isDesktop;
      $('reqWho').textContent = p.name;
      $('reqSub').textContent = ['They chose this name themselves', p.deviceId ? whole('ID ' + fmtHostId(p.deviceId)) : 'a browser without an ID', p.ip && p.ip !== 'p2p' ? 'from ' + p.ip : ''].filter(Boolean).join(', ');
      $('reqWas').textContent = readOnly ? 'To let them in, answer in the window “MyDesk - incoming connection” on this PC. Here you can only reject.'
        : p.deviceId && trustKeyFor(p.deviceId) ? 'It is on your list of trusted devices' + (vm.trust.enabled ? '' : ', but Settings say that they have to ask too') : '';
      $('reqWarn').hidden = readOnly;
      $('reqErr').textContent = '';
      $('reqAccept').hidden = $('reqView').hidden = readOnly;
      const ts = $('reqTrust');
      ts.value = '0'; ts.dataset.prev = '0';
      $('reqTrustRow').open = false;
      $('reqReject').focus();
    }
    // re-checked on every poll: "Allow trusted devices" can be switched while the request is up
    const offer = trustOffer(vm.trust, p.deviceId, vm.managed);
    const row = $('reqTrustRow');
    if (offer !== 'offer' && !row.hidden) { $('reqTrust').value = '0'; $('reqTrust').dataset.prev = '0'; }
    row.hidden = offer !== 'offer';
    updateCountdown();
  }
  function closeModal() {
    if (!modal.open) return;
    modal.close(); modalRid = '';                 // the focus goes back to where it was
    clearInterval(tick); tick = 0;
  }
  function updateCountdown() {
    const d = deadlines.get(modalRid);
    if (!d) return;
    const left = countdownLeft(d.end, Date.now());
    $('reqLeft').textContent = left > 0 ? 'Rejected automatically in ' + fmtDuration(left) : 'Too late';
    $('reqBar').style.transform = 'scaleX(' + countdownFraction(left, d.total).toFixed(3) + ')';
    $('reqBar').parentNode.classList.toggle('low', left <= 10);
  }
  let answering = false;
  async function answer(action) {
    const rid = modalRid;
    if (!rid || answering) return;
    answering = true;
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
    } finally { answering = false; }
  }
  fillSelect($('reqTrust'), TRUST_REQUEST_CHOICES, 0);
  $('reqTrust').addEventListener('change', async (e) => {
    const sel = e.target;
    if (sel.value === '-1') {
      const p = vm.pending.find((x) => x.rid === modalRid);
      if (!await confirmAlways(p ? p.name : 'this device')) { sel.value = sel.dataset.prev || '0'; return; }
    }
    sel.dataset.prev = sel.value;
  });
  // A click meant for what was there before (the remote picture, the request before this one) lets nobody in.
  const allow = (how) => { if (Date.now() - shownAt >= 700) answer(how); };
  $('reqAccept').addEventListener('click', () => allow('accept'));
  $('reqView').addEventListener('click', () => allow('view'));
  $('reqReject').addEventListener('click', () => answer('reject'));
  modal.addEventListener('cancel', (e) => { e.preventDefault(); answer('reject'); });   // Escape

  // ------------------------------------------------------------ public
  start();
  return {
    /** Called by the shell whenever the visible tab changes. */
    setTab(name) {
      renderLive();
      if (name === 'sessions') { for (const m of chat) m.fresh = false; renderLive(); const l = $('hostChatLog'); l.scrollTop = l.scrollHeight; }
    },
    refresh: poll,
    fmtHostId,
    /** This device's own MyDesk ID and name (empty until the first poll). */
    self: () => ({ id: vm.id, name: vm.name, fp: vm.fingerprint }),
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
    clearHistory: () => run(() => bridge.clearHistory(), 'The list is empty now'),
    setImmersive: (on, night) => { if (typeof bridge.setImmersive === 'function') bridge.setImmersive(on, night ? 'night' : window.mydeskLook.get()).catch(() => {}); },
    /** What lies around the page goes with Settings > Look: the title bar of the window, the bars of the phone. */
    showLook() { if (bridge.setFrame) bridge.setFrame(window.mydeskLook.get()).catch(() => {}); else this.setImmersive(false); },
    hasImmersive: () => typeof bridge.setImmersive === 'function',
  };
}
