package com.mydesk.core

import org.json.JSONArray
import org.json.JSONObject
import java.io.IOException
import java.util.concurrent.CompletableFuture
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.ExecutorService
import java.util.concurrent.Executors
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger

val DEFAULT_BROKERS = listOf(
    "wss://broker.emqx.io:8084/mqtt",
    "wss://broker.hivemq.com:8884/mqtt",
    "wss://test.mosquitto.org:8081/mqtt",
)
val DEFAULT_STUN = listOf(
    "stun:stun.l.google.com:19302",
    "stun:stun.cloudflare.com:3478",
    "stun:stun1.l.google.com:19302",
)

/**
 * Host side of MyDesk's serverless protocol (PROTOCOL_P2P.md + MDP): presence and signaling over public MQTT
 * brokers, WebRTC data channel via [RtcFactory], MDP E2E channel, password/interactive auth, screen session.
 *
 * Store keys: pass_hash, pass_salt (base64), pass_iter, no_interactive ("1"), brokers (newline list),
 * stun_servers (newline list), turn_servers (JSON array of {urls,username,credential}).
 * history (JSON array of incoming connections, newest first, max 30).
 *
 * Threading: all methods are thread-safe; callbacks to [HostUi]/[InputSink]/[ClipboardSink] come from core
 * worker threads (never the Android main thread).
 */
class MyDeskHost(
    private val store: Store,
    private val identity: IdentityKey,
    private val rtc: RtcFactory,
    internal val screen: ScreenSource,
    private val jpeg: JpegEncoder,
    internal val input: InputSink,
    internal val clipboard: ClipboardSink?,
    private val ui: HostUi,
    internal val deviceName: () -> String,
) {
    /** Derived 10-digit device ID (costs one 100k-iteration PBKDF2 on first use). */
    val id: String by lazy { Mdp.deriveId(identity.spki) }
    val fingerprint: String get() = Mdp.fingerprint(identity.spki)

    internal val chat = ChatHub()
    internal val limiter = AuthLimiter()
    private val resume = ResumeStore()
    private val sessions = ConcurrentHashMap<String, Session>()
    private val pending = ConcurrentHashMap<String, PendingAsk>()
    private val asksLock = Any()
    private val recentAsks = HashMap<String, MutableList<Long>>()
    private val globalAsks = ArrayList<Long>()

    @Volatile private var running = false
    private var pool: ExecutorService? = null
    private var encPool: ExecutorService? = null
    private val brokerOnline = ConcurrentHashMap<String, Boolean>()
    @Volatile private var lastErr = ""
    private val incoming = AtomicInteger(0)

    // signaling state
    private val plock = Any()
    private val pendingSigs = HashMap<String, Pending>()
    private val recentSids = HashMap<String, Long>()
    private val hellos = ArrayList<Long>()

    private class PendingAsk(val rid: String, val name: String, val ip: String, val expires: Long) {
        val answer = LinkedBlockingQueue<String>(1)
    }

    private class Pending(val sid: ByteArray, val broker: MqttClient, val reply: String) {
        val inbox = LinkedBlockingQueue<ByteArray>(16)
    }

    internal fun log(s: String) = try { ui.log(s) } catch (_: Exception) {}
    internal fun changed() = try { ui.changed() } catch (_: Exception) {}

    // ------------------------------------------------------------------ lifecycle

    @Synchronized fun start() {
        if (running) return
        running = true
        val tf = { n: String -> java.util.concurrent.ThreadFactory { r -> Thread(r, n).apply { isDaemon = true } } }
        val p = Executors.newCachedThreadPool(tf("mydesk-core"))
        pool = p
        encPool = Executors.newFixedThreadPool(minOf(4, Runtime.getRuntime().availableProcessors()).coerceAtLeast(1), tf("mydesk-jpeg"))
        val urls = brokers()
        brokerOnline.clear()
        for (u in urls) {
            brokerOnline[u] = false
            p.execute { brokerLoop(u) }
        }
        changed()
    }

    @Synchronized fun stop() {
        if (!running) return
        running = false
        resume.clear()
        sessions.values.forEach { it.stop() }
        pool?.shutdownNow()
        encPool?.shutdownNow()
        pool = null
        encPool = null
        synchronized(plock) { pendingSigs.clear() }
        pending.values.forEach { it.answer.offer("reject") }
        brokerOnline.replaceAll { _, _ -> false }
        changed()
    }

    // ------------------------------------------------------------------ settings

    private fun brokers(): List<String> = store.get("brokers")?.lines()?.map { it.trim() }?.filter { it.isNotEmpty() }?.takeIf { it.isNotEmpty() } ?: DEFAULT_BROKERS

    private fun iceServers(): List<IceServer> {
        val stun = store.get("stun_servers")?.lines()?.map { it.trim() }?.filter { it.isNotEmpty() }?.takeIf { it.isNotEmpty() } ?: DEFAULT_STUN
        val out = ArrayList<IceServer>()
        out.add(IceServer(stun))
        try {
            val a = JSONArray(store.get("turn_servers") ?: "[]")
            for (i in 0 until a.length()) {
                val o = a.getJSONObject(i)
                val u = o.getJSONArray("urls")
                out.add(IceServer((0 until u.length()).map { u.getString(it) }, o.optString("username").ifEmpty { null }, o.optString("credential").ifEmpty { null }))
            }
        } catch (_: Exception) {}
        return out
    }

    private fun hasPassword() = !store.get("pass_hash").isNullOrEmpty() && !store.get("pass_salt").isNullOrEmpty()
    private val interactiveOn get() = store.get("no_interactive") != "1"

    private fun authInfo(): AuthInfo {
        val pw = hasPassword()
        return AuthInfo(pw, interactiveOn, if (pw) Mdp.unb64(store.get("pass_salt")!!) else null, store.get("pass_iter")?.toIntOrNull() ?: PBKDF2_ITER, resume = true)
    }

    /** Sets the unattended password (min 10 bytes). PBKDF2-SHA256, 210000 iterations, 16-byte salt. */
    fun setPassword(pw: String) {
        val b = pw.toByteArray(Charsets.UTF_8)
        require(b.size >= 10) { "password must be at least 10 characters" }
        val salt = Mdp.randomBytes(16)
        val h = Mdp.pbkdf2(b, salt, PBKDF2_ITER, 32)
        store.put("pass_hash", Mdp.b64(h))
        store.put("pass_salt", Mdp.b64(salt))
        store.put("pass_iter", PBKDF2_ITER.toString())
        resume.clear()
        changed()
    }

    fun clearPassword() {
        store.put("pass_hash", null); store.put("pass_salt", null); store.put("pass_iter", null)
        resume.clear()
        changed()
    }

    fun setInteractive(on: Boolean) {
        store.put("no_interactive", if (on) null else "1")
        resume.clear()
        changed()
    }

    // ------------------------------------------------------------------ incoming connection history

    private val historyLock = Any()

    private fun loadHistory(): List<HistoryEntry> = History.parse(store.get("history"))

    /** Records a successful incoming connection. [from] is the client's UNVERIFIED claimed ID (see [History.parseFrom]). */
    internal fun recordHistory(from: String?, name: String, mode: String, viewOnly: Boolean) {
        val e = HistoryEntry(History.parseFrom(from), name, System.currentTimeMillis() / 1000, mode, viewOnly)
        synchronized(historyLock) {
            store.put("history", History.toJsonArray(History.add(loadHistory(), e)).toString())
        }
    }

    fun clearHistory() {
        synchronized(historyLock) { store.put("history", null) }
        changed()
    }

    // ------------------------------------------------------------------ state for the UI

    fun stateJson(): String {
        val on = brokerOnline.values.count { it }
        val total = brokerOnline.size
        val pend = JSONArray()
        val now = System.currentTimeMillis()
        pending.values.forEach {
            pend.put(JSONObject().put("rid", it.rid).put("name", it.name).put("ip", it.ip).put("expires_in", maxOf(0L, (it.expires - now) / 1000)))
        }
        val sess = JSONArray()
        sessions.values.sortedBy { it.since }.forEach {
            sess.put(JSONObject().put("sid", it.sid).put("name", it.name).put("ip", it.ip).put("since", it.since)
                .put("relay", false).put("resumed", it.resumed).put("perm", it.perm.toJson()))
        }
        val waiting = resume.waiting()
        return JSONObject()
            .put("version", "android-1")
            .put("id", id).put("server_id", "").put("name", deviceName()).put("fingerprint", fingerprint)
            .put("server", JSONObject().put("url", "").put("connected", on > 0).put("error", if (on > 0) "" else lastErr).put("key_set", false))
            .put("password_set", hasPassword()).put("interactive", interactiveOn).put("managed", false)
            .put("lan", JSONObject().put("enabled", false).put("urls", JSONArray()))
            .put("pending", pend).put("sessions", sess).put("chat_seq", chat.last())
            .put("resuming", waiting.size).put("resuming_name", waiting.firstOrNull() ?: "")
            .put("history", synchronized(historyLock) { History.toJsonArray(loadHistory()) })
            .put("p2p", JSONObject().put("brokers", on).put("total", total))
            .toString()
    }

    fun chatSince(n: Long): String = chat.sinceJson(n)

    /** [action]: accept | view | reject. Returns false if the request no longer exists. */
    fun respond(rid: String, action: String): Boolean {
        val p = pending[rid] ?: return false
        p.answer.offer(if (action == "accept" || action == "view") action else "reject")
        return true
    }

    fun setPerm(sid: String, perm: Perm): Boolean {
        val s = sessions[sid] ?: return false
        s.setPerm(perm)
        return true
    }

    /** [permJson] is `{"input":bool,"clipboard":bool}` (files is always false on Android). */
    fun setPerm(sid: String, permJson: String): Boolean = setPerm(sid, Perm.fromJson(JSONObject(permJson)))

    fun disconnect(sid: String): Boolean {
        val s = sessions[sid] ?: return false
        s.markNormalEnd()
        resume.revokeGrant(s.grant) // whole lineage, under the store lock, before the bye goes out
        s.sendJson(JSONObject().put("t", "bye").put("reason", "disconnected by host"))
        s.stop()
        return true
    }

    fun sendChat(sid: String, text: String): Boolean {
        val s = sessions[sid] ?: return false
        var t = text
        if (t.isBlank()) return false
        if (t.codePointCount(0, t.length) > 4000) t = t.substring(0, t.offsetByCodePoints(0, 4000))
        s.sendJson(JSONObject().put("t", "chat").put("text", t))
        chat.add(sid, s.name, "local", t)
        changed()
        return true
    }

    // ------------------------------------------------------------------ broker loop

    private fun topicInbox() = "mydesk/v1/h/$id"
    private fun topicPresence() = "mydesk/v1/p/$id"

    private fun brokerLoop(url: String) {
        var backoff = 2000L
        while (running) {
            val start = System.currentTimeMillis()
            try {
                brokerSession(url)
            } catch (e: InterruptedException) {
                return
            } catch (e: Throwable) {
                lastErr = (e.message ?: e.javaClass.simpleName).take(120)
            }
            brokerOnline[url] = false
            changed()
            if (!running) return
            if (System.currentTimeMillis() - start > 60_000) backoff = 2000
            try { Thread.sleep(backoff) } catch (e: InterruptedException) { return }
            backoff = minOf(backoff * 2, 60_000)
        }
    }

    private fun brokerSession(url: String) {
        val c = MqttClient.dial(url, MqttWill(topicPresence(), "0".toByteArray(), true))
        try {
            c.subscribe(topicInbox())
            c.publish(topicPresence(), "1".toByteArray(), true)
            brokerOnline[url] = true
            changed()
            while (running) {
                val m = c.messages.poll(500, TimeUnit.MILLISECONDS)
                if (m == null) {
                    if (c.isClosed) throw c.error ?: IOException("broker connection lost")
                    continue
                }
                if (m.topic == topicInbox()) onEnvelope(c, m.payload)
            }
        } finally {
            // a clean disconnect discards the will, so say goodbye ourselves
            try { c.publish(topicPresence(), "0".toByteArray(), true) } catch (_: Exception) {}
            c.close()
        }
    }

    private fun hex(b: ByteArray) = b.joinToString("") { "%02x".format(it) }

    /** Routes `sid(16) || replyLen(1) || replyTopic || record` messages. */
    internal fun onEnvelope(c: MqttClient, b: ByteArray) {
        if (b.size < 18 || b.size > 64 shl 10) return
        val sid = b.copyOfRange(0, 16)
        val rl = b[16].toInt() and 0xff
        if (b.size < 17 + rl + 1) return
        val reply = String(b, 17, rl, Charsets.US_ASCII)
        val rec = b.copyOfRange(17 + rl, b.size)
        if (!REPLY_TOPIC.matches(reply)) return
        val key = hex(sid)
        val pd: Pending
        synchronized(plock) {
            val ex = pendingSigs[key]
            if (ex != null) {
                if (ex.broker === c) ex.inbox.offer(rec) // copies via other brokers are duplicates
                return
            }
            if (rec[0].toInt() != Mdp.REC_HELLO_C || pendingSigs.size >= MAX_PENDING || !allowHello(key)) return
            pd = Pending(sid, c, reply)
            pd.inbox.offer(rec)
            pendingSigs[key] = pd
        }
        val p = pool ?: return
        try { p.execute { serve(pd) } } catch (e: Exception) { forget(pd) }
    }

    /** Replay window + global HELLO_C rate limit. Called with plock held. */
    private fun allowHello(key: String): Boolean {
        val now = System.currentTimeMillis()
        val t = recentSids[key]
        if (t != null && now - t < RECENT_SIDS_MS) return false
        if (recentSids.size > 2000) recentSids.entries.removeIf { now - it.value >= RECENT_SIDS_MS }
        hellos.removeIf { now - it >= 60_000 }
        if (hellos.size >= HELLO_PER_MIN) return false
        hellos.add(now)
        recentSids[key] = now
        return true
    }

    private fun forget(pd: Pending) = synchronized(plock) {
        val k = hex(pd.sid)
        if (pendingSigs[k] === pd) pendingSigs.remove(k)
    }

    private class MqttSigPipe(val pd: Pending) : RecordPipe {
        override fun read(timeoutMs: Long): ByteArray {
            val deadline = System.nanoTime() + timeoutMs * 1_000_000
            while (true) {
                val left = deadline - System.nanoTime()
                val r = pd.inbox.poll(minOf(maxOf(left, 0L), 200_000_000L), TimeUnit.NANOSECONDS)
                if (r != null) return r
                if (pd.broker.isClosed) throw IOException("broker connection lost")
                if (left <= 0) throw PipeTimeoutException()
            }
        }
        override fun write(rec: ByteArray) = pd.broker.publish(pd.reply, pd.sid + rec, false)
        override fun close() {}
    }

    // ------------------------------------------------------------------ one incoming connection

    private fun serve(pd: Pending) {
        var rtcSession: RtcSession? = null
        var dc: DcPipe? = null
        val t0 = System.currentTimeMillis()
        fun elapsed() = System.currentTimeMillis() - t0
        try {
            val ai = authInfo()
            val (ch, th, hc) = hostHandshake(MqttSigPipe(pd), identity, id, deviceName(), ai, HELLO_TTL_MS)
            val (inner, data) = ch.recv(maxOf(1L, HELLO_TTL_MS - elapsed()))
            val offer = try { Json.parseObjectSafe(data) } catch (e: Exception) { return }
            if (inner != Mdp.INNER_JSON || offer.optString("t") != "rtc_offer") return
            val sdp = offer.optString("sdp")
            if (sdp.isEmpty() || sdp.length > 32 shl 10) return

            val future = CompletableFuture<DcPipe>()
            val holder = arrayOfNulls<RtcSession>(1)
            val events = object : RtcEvents {
                override fun onChannelOpen(ch: DataChannelLike) {
                    future.complete(DcPipe(ch) { try { holder[0]?.close() } catch (_: Exception) {} })
                }
                override fun onClosed() { future.completeExceptionally(IOException("closed")) }
            }
            val sess = rtc.answer(sdp, iceServers(), events)
            holder[0] = sess
            rtcSession = sess
            ch.sendJson(JSONObject().put("t", "rtc_answer").put("sdp", sess.answerSdp))

            dc = try { future.get(maxOf(1L, HANDSHAKE_TTL_MS - elapsed()), TimeUnit.MILLISECONDS) } catch (e: Exception) {
                log("p2p: direct connection to ${cleanName(hc.name)} could not be established")
                return
            }
            forget(pd) // signaling done; nothing more goes over MQTT
            if (incoming.incrementAndGet() > MAX_INCOMING) { incoming.decrementAndGet(); return }
            try {
                ch.rebind(dc)
                val ip = dc.remoteIp?.takeIf { it.isNotBlank() } ?: "p2p"
                log("p2p: direct connection with ${cleanName(hc.name)} ($ip)")
                authAndServe(ch, th, cleanName(hc.name), ip, ai, dc)
            } finally { incoming.decrementAndGet() }
        } catch (e: InterruptedException) {
            // stopping
        } catch (e: Throwable) {
            log("p2p: ${e.message ?: e.javaClass.simpleName}")
        } finally {
            forget(pd)
            dc?.close()
            try { rtcSession?.close() } catch (_: Exception) {}
        }
    }

    // ------------------------------------------------------------------ auth (host/incoming.go authAndServe)

    internal fun authAndServe(ch: SecureChannel, th: ByteArray, name: String, ip: String, ai: AuthInfo, pipe: RecordPipe) {
        val (inner, data) = ch.recv(3 * 60_000L) // the user may be typing
        val am = try { Json.parseObjectSafe(data) } catch (e: Exception) { return }
        if (inner != Mdp.INNER_JSON || am.optString("t") != "auth") return
        fun fail(reason: String, retryMs: Long) {
            try {
                ch.sendJson(JSONObject().put("t", "auth_fail").put("reason", reason).put("retry_after", (retryMs + 999) / 1000))
            } catch (_: Exception) {}
            try { Thread.sleep(200) } catch (_: InterruptedException) {}
            pipe.close()
        }

        val epoch0 = resume.epoch // tickets cleared after this point must not be re-issued to this auth
        val granted: Perm
        var grant: Grant? = null
        when (am.optString("mode")) {
            "password" -> {
                val proof = try { Mdp.unb64(am.optString("proof")) } catch (e: Exception) { null }
                if (!ai.password || proof == null) { fail("unavailable", 0); return }
                val (wait, ok) = limiter.attempt(ip) {
                    val h = store.get("pass_hash")?.let { Mdp.unb64(it) } ?: ByteArray(0)
                    Mdp.checkPasswordProof(h, th, proof)
                }
                if (!ok) {
                    log("password FAILED from $name ($ip)")
                    fail(if (wait > 0) "locked" else "wrong_password", wait)
                    return
                }
                granted = Perm.FULL
            }
            "interactive" -> {
                if (!ai.interactive) { fail("unavailable", 0); return }
                granted = when (askUser(name, ip)) {
                    "accept" -> Perm.FULL
                    "view" -> Perm.VIEW
                    else -> { log("request from $name ($ip) rejected"); fail("rejected", 0); return }
                }
            }
            "resume" -> {
                // not counted by the password limiter: 256-bit tickets can't be guessed
                val ticket = try { Mdp.unb64(am.optString("ticket")) } catch (e: Exception) { null }
                val red = if (ticket != null && ticket.size == 32) resume.redeem(ticket) else null
                if (red == null) {
                    logResumeFailed(name, ip)
                    fail("resume_failed", 0)
                    return
                }
                granted = red.perm // frozen permissions of the superseded session
                grant = red.grant
                red.handle.stop() // no bye; stopped before auth_ok; its end handler finds no tickets left
                log("resume accepted: ${red.grant.name} ($ip)")
            }
            else -> { fail("unavailable", 0); return }
        }
        val resumed = am.optString("mode") == "resume"
        val g = grant ?: Grant(name)
        val effName = g.name // a resumed session keeps the name the host user approved
        (pipe as? DcPipe)?.authed()
        val s = Session(this, ch, pipe, SessionInfo(effName, ip, granted, g, resumed))
        // re-check revocation under the store lock right before registering (host-user Disconnect may have raced us)
        if (!resume.admit(g) { sessions[s.sid] = s }) {
            log("session aborted (disconnected by host): $effName ($ip)")
            fail("resume_failed", 0)
            return
        }
        try {
            val ticket = resume.issue(s, epoch0)
            try {
                val ok = JSONObject().put("t", "auth_ok").put("perm", granted.toJson()).put("id", id).put("host", deviceName())
                if (ticket != null) ok.put("resume", Mdp.b64(ticket))
                ch.sendJson(ok)
            } catch (e: Throwable) {
                resume.revokeSession(s.sid) // no zombie ticket for a client that never got it
                throw e
            }
            try { recordHistory(am.optString("from"), effName, am.optString("mode"), !granted.input) } catch (_: Exception) {}
            log("session start: $effName ($ip) perm=${granted.toJson()}")
            changed()
            s.run()
        } finally {
            sessions.remove(s.sid)
            val abnormal = !s.endedNormally && running
            resume.sessionEnded(s.sid, abnormal)
            if (abnormal) scheduleResumeExpiryCheck()
            log("session end: $effName ($ip)")
            changed()
        }
    }

    private val resumeFailLog = HashMap<String, Long>()

    /** Logs a failed resume at most once per minute per address. */
    private fun logResumeFailed(name: String, ip: String) {
        val now = System.nanoTime() / 1_000_000L
        val doLog = synchronized(resumeFailLog) {
            if (resumeFailLog.size > 1000) resumeFailLog.clear()
            val last = resumeFailLog[ip]
            if (last != null && now - last < 60_000L) false else { resumeFailLog[ip] = now; true }
        }
        if (doLog) log("resume FAILED from $name ($ip)")
    }

    /** Revokes the resume tickets of one session (client bye, host disconnect). */
    internal fun revokeResume(sid: String) = resume.revokeSession(sid)

    /** Fires [changed] once the last waiting resume ticket has expired so the UI can stop keeping capture alive. */
    private fun scheduleResumeExpiryCheck() {
        val p = pool ?: return
        if (!expiryTimerOn.compareAndSet(false, true)) return // a single sleeper handles all drops
        try {
            p.execute {
                try {
                    while (running) {
                        val left = resume.msUntilAllExpired() ?: break
                        if (left <= 0) break
                        Thread.sleep(left + 100)
                    }
                } catch (_: InterruptedException) {
                } finally {
                    expiryTimerOn.set(false)
                }
                changed()
                // a drop may have happened after the last check but before the flag was released
                if (running && resume.msUntilAllExpired() != null) scheduleResumeExpiryCheck()
            }
        } catch (_: Exception) { expiryTimerOn.set(false) }
    }

    private val expiryTimerOn = AtomicBoolean(false)

    /** Shows the request to the device owner and waits (30 s). Returns accept | view | reject. */
    private fun askUser(name: String, ip: String): String {
        val now = System.currentTimeMillis()
        val p: PendingAsk
        synchronized(asksLock) {
            val recent = recentAsks.getOrPut(ip) { ArrayList() }
            recent.removeIf { now - it >= 60_000 }
            globalAsks.removeIf { now - it >= 60_000 }
            if (pending.size >= MAX_PENDING_ASKS || recent.size >= ASK_PER_MIN || globalAsks.size >= ASK_GLOBAL_PER_MIN) return "reject"
            if (recentAsks.size > 1000) recentAsks.clear()
            recentAsks.getOrPut(ip) { ArrayList() }.add(now)
            globalAsks.add(now)
            p = PendingAsk(hex(Mdp.randomBytes(9)), name, ip, now + APPROVAL_TIMEOUT_MS)
            pending[p.rid] = p
        }
        try {
            log("access request from $name ($ip)")
            changed()
            try { ui.askUser(name, ip) { ans -> respond(p.rid, ans) } } catch (e: Exception) { log("askUser: ${e.message}") }
            return p.answer.poll(APPROVAL_TIMEOUT_MS, TimeUnit.MILLISECONDS) ?: "reject"
        } finally {
            pending.remove(p.rid)
            changed()
        }
    }

    // ------------------------------------------------------------------ JPEG

    internal fun encodeRects(frame: ScreenFrame, rects: List<Rect>, quality: Int): List<ByteArray> {
        val ep = encPool
        if (ep == null || rects.size == 1) return rects.map { jpeg.encode(frame, it.x, it.y, it.w, it.h, quality) }
        val futures = rects.map { r -> ep.submit<ByteArray> { jpeg.encode(frame, r.x, r.y, r.w, r.h, quality) } }
        return futures.map { it.get() }
    }

    companion object {
        const val PBKDF2_ITER = 210_000
        const val MAX_PENDING = 8
        const val HELLO_TTL_MS = 10_000L
        const val HANDSHAKE_TTL_MS = 60_000L
        const val HELLO_PER_MIN = 30
        const val RECENT_SIDS_MS = 2 * 60_000L
        const val MAX_INCOMING = 8
        const val MAX_PENDING_ASKS = 3
        const val ASK_PER_MIN = 3
        const val ASK_GLOBAL_PER_MIN = 8
        const val APPROVAL_TIMEOUT_MS = 30_000L
        private val REPLY_TOPIC = Regex("^mydesk/v1/c/[0-9a-f]{32}$")
    }
}
