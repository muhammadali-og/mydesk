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
 * trusted (JSON array of trusted devices, see [TrustStore]), trust_off ("1"), trust_remember ("1"),
 * trust_remember_days (7|30|90|0), totp_secret (base64), totp_backup (JSON array of SHA-256 hex),
 * idle_minutes (0|5|15|30|60|240), lock_on_end ("1").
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

    /** The owner's shared folders; null = no file transfer. Set before [start]. */
    var files: FileStore? = null
    /** Label/value pairs about this device for "sysinfo"; null = not offered. */
    var sysinfo: (() -> List<Pair<String, String>>)? = null
    /** False where the device's sound can never be captured (Android below 10). */
    var soundSupported = true
    internal val board = DrawBoard()
    internal var wakeTargets: () -> List<java.net.InetAddress> = Wake::broadcasts
    internal var wakePort = 9

    internal val chat = ChatHub()
    internal val limiter = AuthLimiter()
    /** Monotonic milliseconds (idle timeout, support code); tests replace these clocks and delays. */
    internal var clock: () -> Long = { System.nanoTime() / 1_000_000L }
    /** Wall clock of the two-step codes. */
    internal var wallClock: () -> Long = System::currentTimeMillis
    internal var idleTickMs = 1000L
    internal var lockDelayMs = ResumeStore.TTL_MS + 5000
    private val support = SupportCode { clock() }
    private var totpNew: ByteArray? = null // guarded by the limiter's lock, like totpLast
    private var totpLast = 0L // last two-step time step used: each code works once
    @Volatile private var stops = 0 // cancels pending locks: whoever switched sharing off is at the phone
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

    /** Trusted devices (PROTOCOL_V2 B3b). */
    internal val trust = TrustStore(store)
    /** Number of device ID derivations (tests check none happen before the rate limits / password check). */
    internal val deviceIdDerivations = AtomicInteger(0)
    /** base64 SPKI -> derived device ID (deriveId costs a 100k-iteration PBKDF2). */
    private val deviceIds = object : LinkedHashMap<String, String>(16, 0.75f, true) {
        override fun removeEldestEntry(eldest: MutableMap.MutableEntry<String, String>?) = size > 64
    }

    /** The host user's answer: accept | view | reject, plus a trust duration (0 = don't trust). */
    private class Answer(val action: String, val trustDays: Int)

    private class PendingAsk(val rid: String, val name: String, val ip: String, val expires: Long, val device: DeviceIdentity?) {
        val answer = LinkedBlockingQueue<Answer>(1)
    }

    private class Pending(val sid: ByteArray, val broker: MqttClient, val reply: String) {
        val inbox = LinkedBlockingQueue<ByteArray>(16)
    }

    internal fun log(s: String) = try { ui.log(s) } catch (_: Exception) {}
    internal fun changed() = try { ui.changed() } catch (_: Exception) {}
    internal fun chatted(name: String, text: String) = try { ui.chat(name, text) } catch (_: Exception) {}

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
        support.clear()
        endSessions() // before the pool goes: it runs the sessions
        pool?.shutdownNow()
        encPool?.shutdownNow()
        pool = null
        encPool = null
        synchronized(plock) { pendingSigs.clear() }
        pending.values.forEach { it.answer.offer(Answer("reject", 0)) }
        brokerOnline.replaceAll { _, _ -> false }
        changed()
    }

    /** The phone's user ended everything: no session can be resumed, and sharing stays as it is. Takes up to [BYE_MS]. */
    fun endSessions() {
        resume.revokeWhere(sessions.values.map { it.grant }) { true }
        resume.clear()
        stops++
        val all = sessions.values.toList()
        all.forEach { it.markNormalEnd(); it.markEndedByHost() }
        bye(all, "ended on the phone")
        changed()
    }

    /** Says why and ends [list]. The bye gets the time to leave, but a dead link can't hold this up. */
    private fun bye(list: List<Session>, reason: String) {
        val until = System.nanoTime() + BYE_MS * 1_000_000
        list.map { s ->
            Thread({
                s.sendJson(JSONObject().put("t", "bye").put("reason", reason))
                try { s.flush(BYE_MS) } catch (_: InterruptedException) {}
            }, "mydesk-bye").apply { isDaemon = true; start() }
        }.forEach { it.join(maxOf(1L, (until - System.nanoTime()) / 1_000_000)) }
        list.forEach { it.stop() }
    }

    // ------------------------------------------------------------------ settings

    /** "Share this device's sound" (default on). */
    val soundOn: Boolean get() = soundSupported && store.get("audio_off") != "1"

    fun setSound(on: Boolean) {
        store.put("audio_off", if (on) null else "1")
        changed()
    }

    internal val filesShared: Boolean get() = try { files?.roots()?.isNotEmpty() == true } catch (e: Exception) { false }

    /** Call after a folder was shared or removed. Running sessions lose file access with the last folder. */
    fun foldersChanged() {
        sessions.values.forEach { it.foldersChanged() }
        changed()
    }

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

    /** An unreadable two-step secret switches the password off: the password alone must not be enough. */
    private fun hasPassword() = !store.get("pass_hash").isNullOrEmpty() && !store.get("pass_salt").isNullOrEmpty() &&
        (store.get("totp_secret") == null || totpSecret() != null)
    private val interactiveOn get() = store.get("no_interactive") != "1"

    /** "Allow trusted devices" (default on). */
    val trustEnabled: Boolean get() = store.get("trust_off") != "1"
    /** "Devices that sign in with the password may remember themselves" (default off). */
    val trustRemember: Boolean get() = store.get("trust_remember") == "1"
    /** Remember duration in days: 7, 30, 90 or 0 = no expiry (default 30). */
    val trustRememberDays: Int get() = store.get("trust_remember_days")?.toIntOrNull()?.takeIf { it in REMEMBER_DAYS } ?: 30

    internal fun authInfo(): AuthInfo {
        val pw = hasPassword()
        return AuthInfo(pw, interactiveOn, if (pw) Mdp.unb64(store.get("pass_salt")!!) else null, store.get("pass_iter")?.toIntOrNull() ?: PBKDF2_ITER,
            resume = true, device = true, remember = trustEnabled && trustRemember,
            totp = pw && totpSecret() != null, support = support.offer())
    }

    /** Sets the unattended password (min 10 bytes, not [WeakPassword]). PBKDF2-SHA256, 210000 iterations, 16-byte salt. */
    fun setPassword(pw: String) {
        val b = pw.toByteArray(Charsets.UTF_8)
        require(b.size >= 10) { "password must be at least 10 characters" }
        require(!WeakPassword.isWeak(pw)) { WeakPassword.MESSAGE }
        // a broken two-step secret goes now, or it would keep the new password switched off
        if (store.get("totp_secret") != null && totpSecret() == null) removeTotp()
        val salt = Mdp.randomBytes(16)
        val h = Mdp.pbkdf2(b, salt, PBKDF2_ITER, 32)
        store.put("pass_hash", Mdp.b64(h))
        store.put("pass_salt", Mdp.b64(salt))
        store.put("pass_iter", PBKDF2_ITER.toString())
        resume.clear()
        dropPasswordTrust()
        changed()
    }

    fun clearPassword() {
        store.put("pass_hash", null); store.put("pass_salt", null); store.put("pass_iter", null)
        resume.clear()
        dropPasswordTrust()
        changed()
    }

    /** Setting, changing or clearing the password removes every device that remembered itself with it. */
    private fun dropPasswordTrust() {
        val gone = trust.removeVia("password")
        pushTrustAll()
        if (gone.isNotEmpty()) log("password changed: removed ${gone.size} remembered device(s)")
    }

    /** Updates the trust settings; null leaves a value unchanged. [rememberDays]: 7, 30, 90 or 0 (no expiry). */
    fun setTrustSettings(enabled: Boolean?, remember: Boolean?, rememberDays: Int?) {
        require(rememberDays == null || rememberDays in REMEMBER_DAYS) { "invalid remember duration" }
        if (enabled != null) store.put("trust_off", if (enabled) null else "1")
        if (remember != null) store.put("trust_remember", if (remember) "1" else null)
        if (rememberDays != null) store.put("trust_remember_days", rememberDays.toString())
        if (enabled == false) revokeDeviceGrants { true } // off is fully off: trusted sign-ins can't be resumed
        if (enabled != null) pushTrustAll() // off is fully off: live trusted sessions are told -1 (and their until when back on)
        changed()
    }

    // ------------------------------------------------------------------ trusted devices (PROTOCOL_V2 B3b)

    private val trustPushLock = Any()

    /** The trust a device has right now: its until (0 = no expiry), or -1 if untrusted or trust is switched off. */
    private fun effectiveUntil(dev: DeviceIdentity): Long =
        if (trustEnabled) trust.lookup(dev.spki)?.until ?: -1L else -1L

    /**
     * Revokes the resume grants of trusted-device sign-ins whose device matches [which] (live sessions keep
     * running but can't be resumed; waiting tickets die).
     */
    private fun revokeDeviceGrants(which: (DeviceIdentity) -> Boolean) {
        val n = resume.revokeWhere(sessions.values.map { it.grant }) { g ->
            val d = g.device
            g.lineage.deviceSignIn && d != null && which(d)
        }
        if (n > 0) log("trust removed: $n trusted-device sign-in(s) can no longer be resumed")
    }

    /** Sends `{"t":"trusted","until":N}` to [s] if its effective trust differs from what it was last told. */
    private fun pushTrustLocked(s: Session) {
        if (!s.trustReady) return // still before auth_ok; the auth path re-checks right after sending it
        val dev = s.grant.device ?: return
        val eff = effectiveUntil(dev)
        if (eff == s.trustTold) return
        s.trustTold = eff
        s.sendJson(JSONObject().put("t", "trusted").put("until", eff))
    }

    /** Re-evaluates trust for every live session (grant, removal, password change, switch flipped). */
    private fun pushTrustAll() = synchronized(trustPushLock) { sessions.values.forEach { pushTrustLocked(it) } }

    /**
     * "Trust this device" on a running session: [days] is 1, 7, 30, 90 or -1 (no expiry). Stored permissions are
     * the session's current ones. Returns null on success or an error message.
     */
    fun trustSession(sid: String, days: Int): String? {
        if (!TrustStore.validDays(days)) return "invalid trust duration"
        if (!trustEnabled) return TRUST_OFF_MSG
        val s = sessions[sid] ?: return "no such session"
        val g = s.grant
        val dev = g.device ?: return "this viewer did not prove a device key"
        // A session that rests on the password (password sign-in, a device sign-in remembered via the password, or a
        // resume of either) may only mint trust that a password change revokes, and only under the same password.
        val passwordBased = g.lineage.passwordBased
        val via = if (passwordBased) "password" else "session"
        val stillValid: () -> Boolean =
            if (passwordBased) { { g.passHash != null && store.get("pass_hash") == g.passHash } } else { { true } }
        val e = try {
            trust.grant(dev, s.name, s.perm, days, via, keepPasswordVia = true, stillValid = stillValid)
        } catch (e: TrustRefusedException) { return e.message }
        log("trusted device: ${e.name} (${e.id}) from its session, via ${e.via}")
        pushTrustAll()
        changed()
        return null
    }

    /** Removes one trusted device by its key. Its live sessions are told but not disconnected. */
    fun untrust(key: String): Boolean {
        if (!TrustStore.validKey(key)) return false
        val e = trust.remove(key) ?: return false
        log("trust removed: ${e.name} (${e.id})")
        revokeDeviceGrants { e.matches(it.spki) }
        pushTrustAll()
        changed()
        return true
    }

    /** Changes how long one trusted device may connect without asking. Returns null on success or an error message. */
    fun retrust(key: String, days: Int): String? {
        if (!TrustStore.validDays(days)) return "invalid trust duration"
        val e = (if (TrustStore.validKey(key)) trust.retime(key, days) else null) ?: return "no such trusted device"
        log("trusted device: ${e.name} (${e.id}) now until ${e.until}")
        pushTrustAll()
        changed()
        return null
    }

    fun clearTrusted() {
        val gone = trust.clear()
        revokeDeviceGrants { true }
        pushTrustAll()
        if (gone.isNotEmpty()) log("trust removed from all ${gone.size} device(s)")
        changed()
    }

    private fun deviceIdOf(spki: ByteArray): String {
        val k = Mdp.b64(spki) // the full key: the 64-bit TrustStore.keyOf prefix could collide
        synchronized(deviceIds) { deviceIds[k]?.let { return it } }
        deviceIdDerivations.incrementAndGet()
        val id = Mdp.deriveId(spki)
        synchronized(deviceIds) { deviceIds[k] = id }
        return id
    }

    private sealed class DeviceProof {
        object None : DeviceProof()
        object Bad : DeviceProof()
        class Ok(val spki: ByteArray) : DeviceProof()
    }

    /** Checks the optional dpub/dsig of an auth message against this handshake's [th]. */
    private fun checkDeviceProof(am: JSONObject, th: ByteArray): DeviceProof {
        if (!am.has("dpub") && !am.has("dsig")) return DeviceProof.None
        val dpub = am.opt("dpub") as? String
        val dsig = am.opt("dsig") as? String
        if (dpub == null || dsig == null || dpub.length > 256 || dsig.length > 128) return DeviceProof.Bad
        val spki = try { Mdp.unb64(dpub) } catch (e: Exception) { return DeviceProof.Bad }
        val sig = try { Mdp.unb64(dsig) } catch (e: Exception) { return DeviceProof.Bad }
        return if (Mdp.verifyDeviceProof(spki, th, sig)) DeviceProof.Ok(spki) else DeviceProof.Bad
    }

    fun setInteractive(on: Boolean) {
        store.put("no_interactive", if (on) null else "1")
        resume.clear()
        changed()
    }

    // ------------------------------------------------------------------ two-step codes (PROTOCOL_V2 B3c)

    private fun totpSecret(): ByteArray? = store.get("totp_secret")?.let {
        try { Mdp.unb64(it).takeIf { b -> b.size >= 10 } } catch (e: IllegalArgumentException) { null }
    }

    private fun backupHashes(): List<String> = try {
        val a = JSONArray(store.get("totp_backup") ?: "[]")
        (0 until a.length()).map { a.getString(it) }
    } catch (e: org.json.JSONException) { emptyList() }

    private fun removeTotp() { store.put("totp_secret", null); store.put("totp_backup", null) }

    /** Starts the setup: a new secret, and the URI the authenticator app reads. */
    fun totpBegin(): JSONObject = limiter.locked {
        require(hasPassword()) { TOTP_NEEDS_PASSWORD }
        val secret = Mdp.randomBytes(20).also { totpNew = it }
        JSONObject().put("secret", Totp.base32(secret)).put("uri", Totp.uri(secret, deviceName()))
    }

    /** Switches two-step codes on once [code] proves the app has the secret; returns the backup codes to show once. */
    fun totpEnable(code: String): List<String> = limiter.locked {
        val secret = requireNotNull(totpNew) { "Start the setup again." }
        val step = Totp.match(secret, Totp.clean(code), wallClock() / 1000, 0)
        require(step >= 0) { "That code doesn't match. Make sure the clock is right on both devices, then try the newest code." }
        require(hasPassword()) { TOTP_NEEDS_PASSWORD }
        val codes = List(Totp.BACKUP_CODES) { Totp.random(10) }
        store.put("totp_backup", JSONArray(codes.map { Totp.backupHash(it) }).toString())
        store.put("totp_secret", Mdp.b64(secret))
        totpLast = step
        totpNew = null
        resume.clear()
        log("two-step codes switched on")
        changed()
        codes.map { it.take(5) + "-" + it.drop(5) }
    }

    fun totpDisable() {
        limiter.locked { removeTotp() }
        resume.clear()
        log("two-step codes switched off")
        changed()
    }

    /** A code typed next to a correct password. Call with the limiter's lock held: it makes each code work once. */
    private fun checkSecondStep(code: String): Boolean {
        val secret = totpSecret() ?: return false
        val c = Totp.clean(code)
        if (c.length == 6) {
            val step = Totp.match(secret, c, wallClock() / 1000, totpLast)
            if (step >= 0) totpLast = step
            return step >= 0
        }
        val h = Totp.backupHash(c)
        val left = backupHashes()
        if (h !in left) return false
        store.put("totp_backup", JSONArray(left - h).toString())
        log("a two-step backup code was used")
        return true
    }

    // ------------------------------------------------------------------ support code (PROTOCOL_V2 B3d)

    /**
     * Makes a code that lets one helper connect once within 10 minutes. False while someone is connected: they could
     * read it off the screen and come back with full permissions.
     */
    fun newSupportCode(): Boolean {
        if (sessions.isNotEmpty()) return false
        support.issue()
        log("support code created")
        changed()
        return true
    }

    fun cancelSupportCode() {
        support.clear()
        changed()
    }

    // ------------------------------------------------------------------ forgotten sessions (idle timeout, lock on end)

    /** Minutes without activity after which a session ends (0 = never). */
    val idleMinutes: Int get() = store.get("idle_minutes")?.toIntOrNull()?.takeIf { it in IDLE_CHOICES } ?: 0
    val lockOnEnd: Boolean get() = store.get("lock_on_end") == "1"

    /** null leaves a value unchanged. */
    fun setSessionSettings(idle: Int?, lock: Boolean?) {
        require(idle == null || idle in IDLE_CHOICES) { IDLE_MSG }
        if (idle != null) store.put("idle_minutes", idle.toString())
        if (lock != null) store.put("lock_on_end", if (lock) "1" else null)
        changed()
    }

    /** Ends [s] for good: the resume lineage dies before the bye goes out. */
    internal fun end(s: Session, reason: String) {
        s.markNormalEnd()
        resume.revokeGrant(s.grant)
        bye(listOf(s), reason)
    }

    /**
     * Locks the phone after a session that could control it. A dropped connection may still be resumed, so that
     * waits until resuming is impossible. Never while another session is live.
     */
    private fun lockAfter(s: Session, resumable: Boolean) {
        if (!lockOnEnd || !s.perm.input || s.endedByHost) return
        val gen = stops
        fun lock() {
            if (stops != gen || sessions.isNotEmpty()) return
            log("locking this phone: the remote session ended")
            if (!input.lock()) log("could not lock this phone (accessibility service off, or Android below 9)")
        }
        if (s.endedNormally || !resumable) lock()
        else Thread({ try { Thread.sleep(lockDelayMs); lock() } catch (_: InterruptedException) {} }, "mydesk-lock")
            .apply { isDaemon = true }.start()
    }

    // ------------------------------------------------------------------ notices

    private val guessNotices = HashMap<String, Long>()

    private fun notice(title: String, text: String) = try { ui.notice(title, text) } catch (_: Exception) {}

    /** Sign-in was locked after repeated wrong passwords or codes: with an ID alone anyone can try. */
    private fun guessNotice(ip: String) {
        if (!allow(guessNotices, ip, 10 * 60_000L)) return
        notice("MyDesk: wrong passwords", "Someone keeps trying to connect with a wrong password or code, so MyDesk is blocking them for a while. " +
            "If it wasn't you, set a new password and turn on two-step codes in Settings.")
    }

    /** Nobody clicked Accept for these, so the phone's user must at least see that a session began. */
    private fun connectNotice(mode: String, name: String, perm: Perm) {
        val how = when (mode) {
            "device" -> "Trusted device: nobody had to accept. "
            "password" -> "Signed in with the password. "
            "support" -> "Signed in with your support code, which no longer works. "
            else -> return // a resume was announced already, an interactive session was just accepted
        }
        // the name comes from the viewer: a long one must not push "connected" out of sight
        val short = if (name.codePointCount(0, name.length) > 40) name.substring(0, name.offsetByCodePoints(0, 39)) + "…" else name
        val access = if (perm.input) "full control" else "view only"
        notice("MyDesk: a device connected", "“$short” is connected ($access). ${how}Open MyDesk to see or end the session.")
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
            pend.put(JSONObject().put("rid", it.rid).put("name", it.name).put("ip", it.ip).put("expires_in", maxOf(0L, (it.expires - now) / 1000))
                .put("device_id", it.device?.id ?: ""))
        }
        val trusted = trust.list()
        val trustedByKey = trusted.associateBy { it.key }
        val sess = JSONArray()
        sessions.values.sortedBy { it.since }.forEach {
            val dev = it.grant.device
            val o = JSONObject().put("sid", it.sid).put("name", it.name).put("ip", it.ip).put("since", it.since)
                .put("relay", false).put("resumed", it.resumed).put("perm", it.perm.toJson()).put("device_id", dev?.id ?: "")
            if (trustEnabled) dev?.let { d -> trustedByKey[d.key]?.takeIf { e -> e.matches(d.spki) } }?.let { e -> o.put("trusted_until", e.until) } // absent = not trusted
            it.offer?.let { (id, code) -> o.put("offer", JSONObject().put("id", id).put("code", code)) }
            sess.put(o)
        }
        val trustedArr = JSONArray()
        trusted.forEach { trustedArr.put(it.toUiJson()) }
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
            .put("trust", JSONObject().put("enabled", trustEnabled).put("remember", trustRemember).put("remember_days", trustRememberDays))
            .put("trusted", trustedArr)
            .put("idle_minutes", idleMinutes).put("lock_on_end", lockOnEnd)
            .put("audio", if (soundSupported) soundOn else JSONObject.NULL)
            .put("folders", JSONArray(try { files?.roots()?.map { it.name } ?: emptyList() } catch (e: Exception) { emptyList<String>() }))
            .put("totp", (totpSecret() != null).let { on -> JSONObject().put("enabled", on).put("backup_left", if (on) backupHashes().size else 0) })
            .put("support", support.current().let { (code, left) -> JSONObject().put("code", code).put("expires_in", left / 1000) })
            .toString()
    }

    fun chatSince(n: Long): String = chat.sinceJson(n)

    /** [action]: accept | view | reject. Returns false if the request no longer exists. */
    fun respond(rid: String, action: String): Boolean = respond(rid, action, 0) == null

    /**
     * Answers a pending request. [trustDays]: 0 (don't trust), 1, 7, 30, 90 or -1 (no expiry); ignored for reject
     * and when the request has no verified device. Returns null on success or an error message; on error the
     * request stays pending so the host user can answer again.
     */
    fun respond(rid: String, action: String, trustDays: Int): String? {
        val p = pending[rid] ?: return "request expired"
        val act = if (action == "accept" || action == "view") action else "reject"
        var days = 0
        if (act != "reject" && trustDays != 0) {
            if (!TrustStore.validDays(trustDays)) return "invalid trust duration"
            val dev = p.device
            if (dev != null) {
                if (!trustEnabled) return TRUST_OFF_MSG
                if (!trust.canGrant(dev.spki)) return if (trust.byKey(dev.key) != null) TrustStore.CLASH_MSG else TrustStore.FULL_MSG
                days = trustDays
            }
        }
        p.answer.offer(Answer(act, days))
        return null
    }

    fun setPerm(sid: String, perm: Perm): Boolean {
        val s = sessions[sid] ?: return false
        s.setPerm(perm)
        return true
    }

    /** [permJson] is `{"input":bool,"clipboard":bool,"files":bool}`; files needs a shared folder. */
    fun setPerm(sid: String, permJson: String): Boolean = setPerm(sid, Perm.fromJson(JSONObject(permJson)))

    enum class Disconnect { NO_SESSION, DISCONNECTED, UNTRUSTED }

    /**
     * Host-user Disconnect. Revokes the session's whole resume lineage. With [untrust], a trusted verified device
     * also loses its trust (any via) in the same action: [Disconnect.UNTRUSTED]; without it the trust stays and the
     * device can connect again. A viewer bye never untrusts.
     */
    fun disconnect(sid: String, untrust: Boolean = false): Disconnect {
        val s = sessions[sid] ?: return Disconnect.NO_SESSION
        s.markNormalEnd()
        s.markEndedByHost()
        resume.revokeGrant(s.grant) // whole lineage, under the store lock, before the bye goes out
        val removed = if (untrust) s.grant.device?.let { trust.removeDevice(it.spki) } else null
        if (removed != null) {
            log("trust removed on disconnect: ${removed.name} (${removed.id})")
            revokeDeviceGrants { removed.matches(it.spki) }
            // tell this viewer before the bye (as the Windows host does), so it forgets the trust at once
            s.sendJson(JSONObject().put("t", "trusted").put("until", -1))
        }
        bye(listOf(s), "disconnected by host")
        if (removed != null) pushTrustAll() // other live sessions of the same device
        changed()
        return if (removed != null) Disconnect.UNTRUSTED else Disconnect.DISCONNECTED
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
            c.subscribe(topicInbox(), topicPresence())
            var said = System.nanoTime()
            fun online() { c.publish(topicPresence(), "1".toByteArray(), true); said = System.nanoTime() }
            online()
            var wrong = false // the broker tells others that this phone is offline, e.g. the will of a connection that broke before
            brokerOnline[url] = true
            changed()
            while (running) {
                val m = c.messages.poll(500, TimeUnit.MILLISECONDS)
                val quiet = TimeUnit.NANOSECONDS.toSeconds(System.nanoTime() - said)
                if (quiet >= PRESENCE_AGAIN_S || wrong && quiet >= PRESENCE_FIX_GAP_S) { online(); wrong = false }
                if (m == null) {
                    if (c.isClosed) throw c.error ?: IOException("broker connection lost")
                    continue
                }
                if (m.topic == topicInbox()) onEnvelope(c, m.payload)
                else if (m.topic == topicPresence()) wrong = String(m.payload) != "1"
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
        override val isPublic get() = true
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
                authAndServe(ch, th, cleanName(hc.name), ip, ai, dc, sess.video, sess.sound)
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

    internal fun authAndServe(
        ch: SecureChannel, th: ByteArray, name: String, ip: String, ai: AuthInfo, pipe: RecordPipe,
        video: VideoOut? = null, sound: SoundOut? = null,
    ) {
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
        val mode = am.optString("mode")
        val granted: Perm
        var grant: Grant? = null
        var dev: DeviceIdentity? = null
        var lineage = Lineage.INTERACTIVE
        var passHash: String? = null

        // B3b: a device proof (required for "device", optional on password/interactive) is verified first
        var devSpki: ByteArray? = null
        if (mode == "password" || mode == "interactive" || mode == "device") {
            when (val dp = checkDeviceProof(am, th)) {
                is DeviceProof.Ok -> devSpki = dp.spki
                DeviceProof.Bad -> { logLimited(deviceFailLog, ip, "device proof INVALID from $name ($ip)"); fail("bad_device", 0); return }
                DeviceProof.None -> if (mode == "device") {
                    logLimited(deviceFailLog, ip, "device proof MISSING from $name ($ip)")
                    fail("bad_device", 0)
                    return
                }
            }
        }

        when (mode) {
            "password" -> {
                val proof = try { Mdp.unb64(am.optString("proof")) } catch (e: Exception) { null }
                if (!ai.password || proof == null) { fail("unavailable", 0); return }
                val code = am.optString("code")
                // a viewer from before two-step codes, or they were just switched on: not a lockout strike
                if (code.isEmpty() && store.get("totp_secret") != null) { fail("code_required", 0); return }
                // the hash checked is the one a remember grant is bound to (a concurrent password change voids it)
                val passSnap = store.get("pass_hash")
                val (wait, ok) = limiter.attempt(ip) {
                    val h = passSnap?.let { Mdp.unb64(it) } ?: ByteArray(0)
                    // a wrong code answers like a wrong password: it must not tell a guesser which one was right
                    Mdp.checkPasswordProof(h, th, proof) && (store.get("totp_secret") == null || checkSecondStep(code))
                }
                if (!ok) {
                    if (wait > 0) guessNotice(ip)
                    log("password FAILED from $name ($ip)")
                    fail(if (wait > 0) "locked" else "wrong_password", wait)
                    return
                }
                granted = fullPerm()
                lineage = Lineage.PASSWORD
                passHash = passSnap
                if (devSpki != null) {
                    val d = DeviceIdentity(devSpki, deviceIdOf(devSpki)) // derived only after a correct password
                    dev = d
                    // remember: viewer-requested, honoured only with the host setting on (a leaked password alone
                    // should not mint lasting access)
                    if (am.opt("remember") == true && trustEnabled && trustRemember) {
                        val days = trustRememberDays.let { if (it == 0) TrustStore.FOREVER else it }
                        try {
                            trust.grant(d, name, granted, days, "password", stillValid = { store.get("pass_hash") == passSnap })
                            log("trusted device: $name (${d.id}) remembered after password sign-in")
                        } catch (e: TrustRefusedException) {
                            log("remember refused for $name (${d.id}): ${e.message}")
                        }
                    }
                }
            }
            "support" -> {
                val proof = try { Mdp.unb64(am.optString("proof")) } catch (e: Exception) { null }
                if (ai.support == null || proof == null) { fail("unavailable", 0); return }
                val (wait, ok) = limiter.attempt(ip) { support.redeem(th, proof) }
                if (!ok) {
                    if (wait > 0) guessNotice(ip)
                    log("support code FAILED from $name ($ip)")
                    fail(if (wait > 0) "locked" else "wrong_code", wait)
                    return
                }
                granted = fullPerm() // the phone's user made the code for this
            }
            "interactive" -> {
                if (!ai.interactive) { fail("unavailable", 0); return }
                val ask = askUser(name, ip, devSpki) // derives the device ID only once the ask limits pass
                val d = ask.device
                dev = d
                lineage = Lineage.INTERACTIVE
                val ans = ask.answer
                granted = when (ans.action) {
                    "accept" -> fullPerm()
                    "view" -> Perm.VIEW
                    else -> { log("request from $name ($ip) rejected"); fail("rejected", 0); return }
                }
                if (d != null && ans.trustDays != 0 && trustEnabled) { // may have been switched off meanwhile
                    try {
                        trust.grant(d, name, granted, ans.trustDays, "interactive")
                        log("trusted device: $name (${d.id}) on accept")
                    } catch (e: TrustRefusedException) {
                        log("trust refused for $name (${d.id}): ${e.message}")
                    }
                }
            }
            "device" -> {
                // not a password-lockout strike: device keys can't be guessed
                val spki = devSpki!!
                val e = if (trustEnabled) trust.lookup(spki) else null // full-key match
                if (e == null) {
                    logLimited(deviceFailLog, ip, "trusted-device sign-in REFUSED from $name ($ip): not trusted")
                    fail("not_trusted", 0)
                    return
                }
                val d = DeviceIdentity(spki, e.id) // the stored ID: no PBKDF2 for device sign-ins
                dev = d
                granted = e.perm and hostLimits()
                // its key says who it is: it may have been given a new name since
                val now = if (name == cleanName("")) e.name else name
                grant = if (e.via == "password") Grant(now, d, Lineage.DEVICE_PASSWORD, store.get("pass_hash"))
                else Grant(now, d, Lineage.DEVICE)
                trust.touch(e.key, now)
                log("trusted device accepted: ${if (now == e.name) now else "$now, before ${e.name}"} (${e.id}, $ip)")
            }
            "resume" -> {
                // not counted by the password limiter: 256-bit tickets can't be guessed
                val ticket = try { Mdp.unb64(am.optString("ticket")) } catch (e: Exception) { null }
                // a trusted-device lineage resumes only while that trust still stands
                val red = if (ticket != null && ticket.size == 32) resume.redeem(ticket) { g ->
                    val d = g.device
                    !g.lineage.deviceSignIn || (d != null && trustEnabled && trust.lookup(d.spki) != null)
                } else null
                if (red == null) {
                    logResumeFailed(name, ip)
                    fail("resume_failed", 0)
                    return
                }
                granted = red.perm and hostLimits() // frozen permissions of the superseded session
                grant = red.grant
                red.handle.stop() // no bye; stopped before auth_ok; its end handler finds no tickets left
                log("resume accepted: ${red.grant.name} ($ip)")
            }
            else -> { fail("unavailable", 0); return }
        }
        val resumed = mode == "resume"
        val g = grant ?: Grant(name, dev, lineage, passHash)
        val effName = g.name // a resumed session keeps the name the host user approved
        (pipe as? DcPipe)?.authed()
        val s = Session(this, ch, pipe, SessionInfo(effName, ip, granted, g, resumed, video, sound))
        // re-check revocation under the store lock right before registering (host-user Disconnect may have raced us)
        if (!resume.admit(g) { sessions[s.sid] = s }) {
            log("session aborted (disconnected by host): $effName ($ip)")
            fail("resume_failed", 0)
            return
        }
        support.clear() // it may be on the screen this session sees
        var started = false
        var resumable = false
        try {
            val ticket = resume.issue(s, epoch0)
            resumable = ticket != null
            try {
                val ok = JSONObject().put("t", "auth_ok").put("perm", granted.toJson()).put("id", id).put("host", deviceName())
                if (ticket != null) ok.put("resume", Mdp.b64(ticket))
                // present only if this device is trusted now (a resumed session's device comes from its grant)
                val te = g.device?.let { d -> if (trustEnabled) trust.lookup(d.spki) else null }
                if (te != null) ok.put("trusted", JSONObject().put("until", te.until))
                synchronized(trustPushLock) { s.trustTold = te?.until ?: -1L }
                ch.sendJson(ok)
            } catch (e: Throwable) {
                resume.revokeSession(s.sid) // no zombie ticket for a client that never got it
                throw e
            }
            // pushes are held back until auth_ok is out; catch up on any trust change made in between
            synchronized(trustPushLock) { s.trustReady = true; pushTrustLocked(s) }
            try { recordHistory(am.optString("from"), effName, if (mode == "device") "trusted" else mode, !granted.input) } catch (_: Exception) {}
            log("session start: $effName ($ip) perm=${granted.toJson()}")
            changed()
            connectNotice(mode, effName, granted)
            started = true
            s.run()
        } finally {
            sessions.remove(s.sid)
            val abnormal = !s.endedNormally && running
            resume.sessionEnded(s.sid, abnormal)
            if (abnormal) scheduleResumeExpiryCheck()
            if (started) lockAfter(s, resumable)
            log("session end: $effName ($ip)")
            changed()
        }
    }

    private val resumeFailLog = HashMap<String, Long>()
    private val deviceFailLog = HashMap<String, Long>()

    /** Logs a failed resume at most once per minute per address. */
    private fun logResumeFailed(name: String, ip: String) = logLimited(resumeFailLog, ip, "resume FAILED from $name ($ip)")

    /** Logs [msg] at most once per minute per address, tracked in [seen]. */
    private fun logLimited(seen: HashMap<String, Long>, ip: String, msg: String) {
        if (allow(seen, ip, 60_000L)) log(msg)
    }

    /** True at most once per [gapMs] per address, tracked in [seen]. */
    private fun allow(seen: HashMap<String, Long>, ip: String, gapMs: Long): Boolean = synchronized(seen) {
        val now = System.nanoTime() / 1_000_000L
        if (seen.size > 1000) seen.clear()
        val last = seen[ip]
        if (last != null && now - last < gapMs) false else { seen[ip] = now; true }
    }

    /** Host-wide limits that stored (trusted device, resumed) permissions are intersected with. */
    private fun hostLimits() = Perm(input = true, clipboard = true, files = filesShared)

    private fun fullPerm() = hostLimits()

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

    private class Asked(val answer: Answer, val device: DeviceIdentity?)

    /**
     * Shows the request to the device owner and waits (30 s). [deviceSpki]: the verified viewer device key, if any;
     * its (costly) device ID is derived only once the ask rate limits have passed.
     */
    private fun askUser(name: String, ip: String, deviceSpki: ByteArray?): Asked {
        val now = System.currentTimeMillis()
        val p: PendingAsk
        val rejected = Asked(Answer("reject", 0), null)
        synchronized(asksLock) {
            val recent = recentAsks.getOrPut(ip) { ArrayList() }
            recent.removeIf { now - it >= 60_000 }
            globalAsks.removeIf { now - it >= 60_000 }
            if (pending.size >= MAX_PENDING_ASKS || recent.size >= ASK_PER_MIN || globalAsks.size >= ASK_GLOBAL_PER_MIN) return rejected
            if (recentAsks.size > 1000) recentAsks.clear()
            recentAsks.getOrPut(ip) { ArrayList() }.add(now)
            globalAsks.add(now)
            val device = deviceSpki?.let { DeviceIdentity(it, deviceIdOf(it)) }
            p = PendingAsk(hex(Mdp.randomBytes(9)), name, ip, now + APPROVAL_TIMEOUT_MS, device)
            pending[p.rid] = p
        }
        try {
            log("access request from $name ($ip)")
            changed()
            try { ui.askUser(name, ip) { ans -> respond(p.rid, ans) } } catch (e: Exception) { log("askUser: ${e.message}") }
            return Asked(p.answer.poll(APPROVAL_TIMEOUT_MS, TimeUnit.MILLISECONDS) ?: Answer("reject", 0), p.device)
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
        /** "Online" is said again this often, as a public broker may forget it, and this soon after a broker said otherwise. */
        private const val PRESENCE_AGAIN_S = 180L
        private const val PRESENCE_FIX_GAP_S = 5L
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
        const val BYE_MS = 1000L
        const val TRUST_OFF_MSG = "Trusted devices are switched off in Settings"
        /** Allowed idle timeouts in minutes (0 = never). */
        val IDLE_CHOICES = setOf(0, 5, 15, 30, 60, 240)
        const val IDLE_MSG = "idle_minutes must be 0 (never), 5, 15, 30, 60 or 240"
        private const val TOTP_NEEDS_PASSWORD = "Set an unattended password first: the code is asked for together with it."
        /** Allowed "remember" durations in days (0 = no expiry). */
        val REMEMBER_DAYS = setOf(7, 30, 90, 0)
        private val REPLY_TOPIC = Regex("^mydesk/v1/c/[0-9a-f]{32}$")
    }
}
