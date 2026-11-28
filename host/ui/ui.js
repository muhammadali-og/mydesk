"use strict";
(function () {
  var $ = function (id) { return document.getElementById(id); };

  // ---------- token ----------
  var token = "";
  try {
    var qt = new URLSearchParams(location.search).get("t");
    if (qt) {
      try { sessionStorage.setItem("mydesk_ui_token", qt); } catch (e) { /* ignore */ }
      token = qt;
      history.replaceState(null, "", location.pathname);
    } else {
      try { token = sessionStorage.getItem("mydesk_ui_token") || ""; } catch (e) { /* ignore */ }
    }
  } catch (e) { /* ignore */ }

  var expired = false;
  var state = null;
  var chatLast = 0;
  var chatFirstLoad = true;
  var chatFetching = false;
  var unread = 0;
  var settingsDirty = false;
  var pwFocusRid = null;
  var deadlines = {}; // rid -> {end, total}
  var sessSig = "";
  var audioCtx = null;
  var seenRids = {};
  var firstState = true;

  // ---------- helpers ----------
  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined && text !== null) e.textContent = text;
    return e;
  }

  function toast(msg, info) {
    var t = el("div", "toast" + (info ? " info" : ""), String(msg));
    $("toasts").appendChild(t);
    setTimeout(function () { if (t.parentNode) t.parentNode.removeChild(t); }, 4500);
  }

  function markExpired() {
    expired = true;
    $("expired").hidden = false;
  }

  function api(method, path, body) {
    var opts = { method: method, headers: { "X-MyDesk-UI": token }, cache: "no-store" };
    if (body !== undefined) {
      opts.headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(body);
    }
    return fetch("/ui/api" + path, opts).then(function (r) {
      if (r.status === 401 || r.status === 403) {
        markExpired();
        throw new Error("Session expired");
      }
      return r.json().catch(function () { return {}; }).then(function (j) {
        if (!r.ok || (j && j.error)) throw new Error((j && j.error) || ("HTTP " + r.status));
        return j;
      });
    });
  }

  // run an action, toast errors, refresh state afterwards
  function act(method, path, body, okMsg) {
    return api(method, path, body).then(function (j) {
      if (okMsg) toast(okMsg, true);
      refresh();
      return j;
    }, function (e) {
      if (!expired) toast(e.message || String(e));
      refresh();
      return null;
    });
  }

  function fmtId(id) {
    var s = String(id || "").replace(/\s+/g, "");
    if (s.length === 10) return s.replace(/^(\d)(\d{3})(\d{3})(\d{3})$/, "$1 $2 $3 $4"); // 1 234 567 890
    return s.replace(/(\d{3})(?=\d)/g, "$1 ");
  }

  function fmtDur(sec) {
    sec = Math.max(0, Math.floor(sec));
    var h = Math.floor(sec / 3600), m = Math.floor((sec % 3600) / 60), s = sec % 60;
    var p = function (n) { return n < 10 ? "0" + n : String(n); };
    return (h ? h + ":" + p(m) : m) + ":" + p(s);
  }

  function chime() {
    try {
      var AC = window.AudioContext || window.webkitAudioContext;
      if (!AC) return;
      if (!audioCtx) audioCtx = new AC();
      if (audioCtx.state === "suspended") audioCtx.resume();
      [660, 880].forEach(function (f, i) {
        var o = audioCtx.createOscillator(), g = audioCtx.createGain();
        var t0 = audioCtx.currentTime + i * 0.18;
        o.type = "sine"; o.frequency.value = f;
        g.gain.setValueAtTime(0.0001, t0);
        g.gain.exponentialRampToValueAtTime(0.25, t0 + 0.02);
        g.gain.exponentialRampToValueAtTime(0.0001, t0 + 0.16);
        o.connect(g); g.connect(audioCtx.destination);
        o.start(t0); o.stop(t0 + 0.18);
      });
    } catch (e) { /* audio not allowed */ }
  }

  // ---------- state polling ----------
  var polling = false;
  function refresh() {
    if (expired || polling) return Promise.resolve();
    polling = true;
    return api("GET", "/state").then(function (s) {
      state = s;
      render(s);
      if (typeof s.chat_seq === "number" && s.chat_seq > chatLast) fetchChat();
    }).catch(function (e) {
      if (!expired) setPill("bad", "UI offline");
    }).then(function () { polling = false; });
  }

  function loop() {
    refresh().then(function () { if (!expired) setTimeout(loop, 1000); });
  }

  // ---------- render ----------
  function setPill(kind, text) {
    var p = $("status-pill");
    p.className = "pill " + kind;
    p.textContent = text;
  }

  function render(s) {
    $("dev-id").textContent = s.id ? fmtId(s.id) : "—";
    $("copy-id").disabled = !s.id;
    $("dev-name").textContent = s.name || "—";
    $("fingerprint").textContent = s.fingerprint || "—";
    $("version").textContent = s.version ? "v" + s.version : "";

    var srv = s.server || {};
    var errBox = $("server-err");
    if (srv.connected) setPill("ok", "Online ✓");
    else if (srv.error) setPill("bad", "Offline");
    else if (!srv.url) setPill("bad", "Offline");
    else setPill("warn", "Connecting…");
    errBox.hidden = !srv.error;
    errBox.textContent = srv.error || "";

    $("pw-state").textContent = s.password_set ? "(set)" : "(not set)";
    if (!settingsDirty) {
      $("interactive").checked = !!s.interactive;
      if (document.activeElement !== $("set-name")) $("set-name").value = s.name || "";
      if (document.activeElement !== $("set-url")) $("set-url").value = srv.url || "";
      $("set-key").placeholder = srv.key_set ? "unchanged" : "Server key";
    }

    var lan = s.lan || {};
    var urls = lan.urls || [];
    $("lan").hidden = !(lan.enabled && urls.length);
    var ul = $("lan-urls");
    var lanSig = urls.join("|");
    if (ul.dataset.sig !== lanSig) {
      ul.dataset.sig = lanSig;
      ul.textContent = "";
      urls.forEach(function (u) { ul.appendChild(el("li", null, u)); });
    }

    renderSessions(s.sessions || []);
    renderPending(s.pending || []);
  }

  function renderSessions(list) {
    var banner = $("share-banner");
    banner.hidden = list.length === 0;
    if (list.length) banner.textContent = "Your screen is being shared with " + list.length + " session(s)";
    $("no-sessions").hidden = list.length > 0;

    var sig = list.map(function (x) {
      var p = x.perm || {};
      return [x.sid, x.name, x.ip, x.since, +!!p.input, +!!p.clipboard, +!!p.files].join("~");
    }).join("|");
    if (sig === sessSig) { tickDurations(); return; }
    sessSig = sig;

    var box = $("sessions");
    box.textContent = "";
    list.forEach(function (x) {
      var perm = x.perm || {};
      var card = el("div", "sess");
      var head = el("div", "sess-head");
      head.appendChild(el("span", "sess-name", x.name || "Unknown"));
      var sub = el("span", "sess-sub");
      sub.appendChild(document.createTextNode((x.ip || "") + " · "));
      var dur = el("span", "dur", "");
      dur.dataset.since = String(x.since || 0);
      sub.appendChild(dur);
      head.appendChild(sub);
      card.appendChild(head);

      var perms = el("div", "perms");
      var boxes = {};
      [["input", "Input"], ["clipboard", "Clipboard"], ["files", "Files"]].forEach(function (pp) {
        var lab = el("label");
        var cb = document.createElement("input");
        cb.type = "checkbox";
        cb.checked = !!perm[pp[0]];
        boxes[pp[0]] = cb;
        cb.addEventListener("change", function () {
          act("POST", "/sessions/" + encodeURIComponent(x.sid) + "/perm", {
            input: boxes.input.checked, clipboard: boxes.clipboard.checked, files: boxes.files.checked
          });
        });
        lab.appendChild(cb);
        lab.appendChild(document.createTextNode(pp[1]));
        perms.appendChild(lab);
      });
      card.appendChild(perms);

      var foot = el("div", "sess-foot");
      var bt = el("button", "btn danger small", "Disconnect");
      bt.type = "button";
      bt.setAttribute("aria-label", "Disconnect " + (x.name || "session"));
      bt.addEventListener("click", function () {
        act("POST", "/sessions/" + encodeURIComponent(x.sid) + "/disconnect", {});
      });
      foot.appendChild(bt);
      card.appendChild(foot);
      box.appendChild(card);
    });
    tickDurations();

    // chat target select
    var sel = $("chat-sid");
    var prev = sel.value;
    sel.textContent = "";
    list.forEach(function (x) {
      var o = el("option", null, x.name || x.sid);
      o.value = x.sid;
      sel.appendChild(o);
    });
    if (!list.length) {
      var o = el("option", null, "No session");
      o.value = "";
      sel.appendChild(o);
    } else if (prev && list.some(function (x) { return x.sid === prev; })) {
      sel.value = prev;
    }
  }

  function tickDurations() {
    var now = Date.now() / 1000;
    var nodes = document.querySelectorAll(".dur");
    for (var i = 0; i < nodes.length; i++) {
      nodes[i].textContent = fmtDur(now - Number(nodes[i].dataset.since));
    }
  }

  // ---------- pending requests ----------
  function renderPending(list) {
    var now = Date.now();
    var live = {};
    list.forEach(function (p) {
      live[p.rid] = true;
      var d = deadlines[p.rid];
      var exp = Math.max(0, Number(p.expires_in) || 0);
      if (!d) { d = deadlines[p.rid] = { total: Math.max(exp, 1) }; }
      d.end = now + exp * 1000;
      if (!seenRids[p.rid]) {
        seenRids[p.rid] = true;
        chime();
        try { window.focus(); } catch (e) { /* ignore */ }
      }
    });
    Object.keys(deadlines).forEach(function (k) { if (!live[k]) delete deadlines[k]; });

    var modal = $("modal");
    var cur = list[0];
    if (!cur) { modal.hidden = true; pwFocusRid = null; return; }
    var wasHidden = modal.hidden;
    modal.hidden = false;
    $("req-name").textContent = cur.name || "Unknown device";
    $("req-ip").textContent = cur.ip || "";
    var cnt = $("req-count");
    cnt.hidden = list.length < 2;
    cnt.textContent = "Request 1 of " + list.length;
    modal.dataset.rid = cur.rid;
    tickCountdown();
    if (wasHidden || pwFocusRid !== cur.rid) {
      pwFocusRid = cur.rid;
      $("req-reject").focus();
    }
  }

  function tickCountdown() {
    var modal = $("modal");
    if (modal.hidden) return;
    var d = deadlines[modal.dataset.rid];
    if (!d) return;
    var left = Math.max(0, (d.end - Date.now()) / 1000);
    $("req-time").textContent = "Expires in " + Math.ceil(left) + " s";
    $("req-bar").style.width = Math.min(100, (left / d.total) * 100) + "%";
  }

  function answer(action) {
    var rid = $("modal").dataset.rid;
    if (!rid) return;
    $("modal").hidden = true; // optimistic; next poll corrects
    act("POST", "/pending/" + encodeURIComponent(rid), { action: action });
  }

  $("req-accept").addEventListener("click", function () { answer("accept"); });
  $("req-view").addEventListener("click", function () { answer("view"); });
  $("req-reject").addEventListener("click", function () { answer("reject"); });
  // keep keyboard focus inside the dialog
  $("modal").addEventListener("keydown", function (e) {
    if (e.key === "Escape") { e.preventDefault(); answer("reject"); return; }
    if (e.key !== "Tab") return;
    var btns = [$("req-accept"), $("req-view"), $("req-reject")];
    var i = btns.indexOf(document.activeElement);
    e.preventDefault();
    if (e.shiftKey) i = i <= 0 ? btns.length - 1 : i - 1;
    else i = i < 0 || i >= btns.length - 1 ? 0 : i + 1;
    btns[i].focus();
  });

  // ---------- chat ----------
  function fetchChat() {
    if (chatFetching || expired) return;
    chatFetching = true;
    api("GET", "/chat?since=" + chatLast).then(function (j) {
      var msgs = (j && j.messages) || [];
      var log = $("chat-log");
      var stick = log.scrollTop + log.clientHeight >= log.scrollHeight - 24;
      msgs.forEach(function (m) {
        if (typeof m.n !== "number" || m.n <= chatLast) return;
        chatLast = m.n;
        var d = el("div", "msg" + (m.from === "local" ? " local" : ""));
        d.appendChild(el("span", "who", (m.from === "local" ? "You → " : "") + (m.name || m.sid || "")));
        d.appendChild(document.createTextNode(m.text || ""));
        log.appendChild(d);
        if (m.from !== "local" && !chatFirstLoad) {
          unread++;
        }
      });
      if (stick) log.scrollTop = log.scrollHeight;
      if (state && typeof state.chat_seq === "number" && state.chat_seq > chatLast && !msgs.length) {
        chatLast = state.chat_seq; // avoid refetch loops on gaps
      }
      chatFirstLoad = false;
      updateUnread();
    }).catch(function (e) {
      if (!expired) toast(e.message || String(e));
    }).then(function () { chatFetching = false; });
  }

  function updateUnread() {
    var b = $("chat-unread");
    b.hidden = unread <= 0;
    b.textContent = String(unread);
    b.setAttribute("aria-label", unread + " unread messages");
    document.title = unread > 0 ? "(" + unread + ") MyDesk" : "MyDesk";
  }
  function clearUnread() { if (unread) { unread = 0; updateUnread(); } }
  $("chat-log").addEventListener("click", clearUnread);
  $("chat-text").addEventListener("focus", clearUnread);
  window.addEventListener("focus", function () {
    if (document.activeElement === $("chat-text")) clearUnread();
  });

  $("chat-form").addEventListener("submit", function (e) {
    e.preventDefault();
    var sid = $("chat-sid").value;
    var inp = $("chat-text");
    var text = inp.value.trim();
    if (!text) return;
    if (!sid) { toast("No active session to send to"); return; }
    api("POST", "/chat", { sid: sid, text: text }).then(function () {
      inp.value = "";
      refresh();
    }).catch(function (er) { if (!expired) toast(er.message || String(er)); });
  });

  // ---------- remote open ----------
  $("open-form").addEventListener("submit", function (e) {
    e.preventDefault();
    var id = $("remote-id").value.replace(/\D+/g, "");
    if (!id) { toast("Enter the remote device ID"); return; }
    api("POST", "/open", { id: id }).then(function () {
      toast("Opening in browser…", true);
    }).catch(function (er) { if (!expired) toast(er.message || String(er)); });
  });
  $("remote-id").addEventListener("input", function (e) {
    var pos = e.target.selectionStart;
    var before = e.target.value.length;
    e.target.value = fmtId(e.target.value.replace(/\D+/g, ""));
    var np = pos + (e.target.value.length - before);
    try { e.target.setSelectionRange(np, np); } catch (x) { /* ignore */ }
  });

  // ---------- copy ----------
  $("copy-id").addEventListener("click", function () {
    if (!state || !state.id) return;
    var txt = fmtId(state.id);
    var done = function () { toast("ID copied", true); };
    var fallback = function () {
      var ta = document.createElement("textarea");
      ta.value = txt; ta.style.position = "fixed"; ta.style.opacity = "0";
      document.body.appendChild(ta); ta.select();
      try { document.execCommand("copy"); done(); } catch (e) { toast("Copy failed"); }
      document.body.removeChild(ta);
    };
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(txt).then(done, fallback);
    } else fallback();
  });

  // ---------- settings ----------
  ["interactive", "set-name", "set-url", "set-key"].forEach(function (id) {
    $(id).addEventListener("input", function () { settingsDirty = true; });
    $(id).addEventListener("change", function () { settingsDirty = true; });
  });

  $("set-form").addEventListener("submit", function (e) {
    e.preventDefault();
    if (!state) return;
    var key = $("set-key").value;
    var body = {
      name: $("set-name").value.trim(),
      interactive: $("interactive").checked,
      server_url: $("set-url").value.trim(),
      server_key: key ? key : null
    };
    if (!body.name) { toast("Device name cannot be empty"); return; }
    api("POST", "/settings", body).then(function () {
      settingsDirty = false;
      $("set-key").value = "";
      toast("Settings saved", true);
      refresh();
    }).catch(function (er) { if (!expired) toast(er.message || String(er)); });
  });

  $("pw-form").addEventListener("submit", function (e) {
    e.preventDefault();
    var a = $("pw1").value, b = $("pw2").value;
    if (a.length < 10) { toast("Password must be at least 10 characters"); return; }
    if (a !== b) { toast("Passwords do not match"); return; }
    api("POST", "/password", { password: a }).then(function () {
      $("pw1").value = ""; $("pw2").value = "";
      toast("Password updated", true);
      refresh();
    }).catch(function (er) { if (!expired) toast(er.message || String(er)); });
  });

  // ---------- go ----------
  setInterval(function () { tickCountdown(); tickDurations(); }, 250);
  if (!token) markExpired(); else loop();
})();
