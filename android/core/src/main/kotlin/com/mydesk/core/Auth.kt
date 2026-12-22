package com.mydesk.core

import org.json.JSONArray
import org.json.JSONObject
import java.net.InetAddress
import java.util.concurrent.locks.ReentrantLock
import kotlin.concurrent.withLock

/** Permissions of a session. Android never grants files. */
data class Perm(val input: Boolean, val clipboard: Boolean, val files: Boolean = false) {
    fun toJson(): JSONObject = JSONObject().put("input", input).put("clipboard", clipboard).put("files", files)
    fun covers(p: Perm) = (input || !p.input) && (clipboard || !p.clipboard) && (files || !p.files)
    /** Intersection: allowed only where both allow. */
    infix fun and(p: Perm) = Perm(input && p.input, clipboard && p.clipboard, files && p.files)

    companion object {
        val FULL = Perm(input = true, clipboard = true, files = false) // files is added while folders are shared
        val VIEW = Perm(input = false, clipboard = false, files = false)
        fun fromJson(o: JSONObject) = Perm(o.optBoolean("input"), o.optBoolean("clipboard"), o.optBoolean("files"))
    }
}

/**
 * Brute-force limits (host/auth.go): checks are serialized and every failure costs [failDelayMs], so the whole
 * host sees at most ~1 wrong password per second. Per IP (IPv6 grouped by /64): 5 failures -> 5 min lockout,
 * doubling up to 1 h. No global lockout (it would let an attacker lock the owner out).
 */
class AuthLimiter(
    private val now: () -> Long = System::currentTimeMillis,
    private val failDelayMs: Long = 1000,
    private val sleep: (Long) -> Unit = { Thread.sleep(it) },
) {
    private class Rec(var count: Int = 0, var first: Long = 0, var lockedUntil: Long = 0, var lockouts: Int = 0)

    private val loginLock = ReentrantLock()
    private val fails = HashMap<String, Rec>()

    /** Runs [block] with no sign-in check in progress (two-step settings change under it). */
    fun <T> locked(block: () -> T): T = loginLock.withLock(block)

    /** Returns (retryAfterMs, ok). */
    fun attempt(ip: String, check: () -> Boolean): Pair<Long, Boolean> = loginLock.withLock {
        val key = ipKey(ip)
        val t = now()
        val wait = lockedFor(key, t)
        if (wait > 0) return@withLock wait to false
        if (!check()) {
            recordFail(key, t)
            val w = lockedFor(key, t)
            sleep(failDelayMs)
            return@withLock w to false
        }
        fails.remove(key)
        0L to true
    }

    private fun lockedFor(key: String, t: Long): Long {
        val r = fails[key] ?: return 0
        return if (t < r.lockedUntil) r.lockedUntil - t else 0
    }

    private fun recordFail(key: String, t: Long) {
        if (fails.size >= MAX_IPS) gc(t)
        var r = fails[key]
        if (r == null || t - r.first > FAIL_WINDOW) {
            r = Rec(first = t, lockouts = r?.lockouts ?: 0)
            fails[key] = r
        }
        r.count++
        if (r.count >= MAX_FAILS) {
            r.lockouts++
            var d = BASE_LOCKOUT shl (r.lockouts - 1).coerceAtMost(20)
            if (d > MAX_LOCKOUT || d <= 0) d = MAX_LOCKOUT
            r.lockedUntil = t + d
            r.count = 0
            r.first = t
        }
    }

    private fun gc(t: Long) {
        fails.entries.removeIf { (_, r) -> t > r.lockedUntil && t - r.first > FAIL_WINDOW && (r.lockouts == 0 || t - r.lockedUntil > 24 * 3600_000L) }
        if (fails.size >= MAX_IPS) fails.clear()
    }

    companion object {
        const val MAX_FAILS = 5
        const val FAIL_WINDOW = 15 * 60_000L
        const val BASE_LOCKOUT = 5 * 60_000L
        const val MAX_LOCKOUT = 3600_000L
        const val MAX_IPS = 10000

        /** Groups IPv6 clients by /64 so rotating addresses can't dodge the limits. */
        fun ipKey(ip: String): String {
            if (!ip.contains(':')) return ip
            return try {
                val b = InetAddress.getByName(ip.substringBefore('%')).address // literal: no DNS lookup
                if (b.size != 16) ip else b.copyOf(8).joinToString("") { "%02x".format(it) } + "/64"
            } catch (e: Exception) { ip }
        }
    }
}

class ChatMsg(val n: Long, val sid: String, val name: String, val from: String, val text: String, val ts: Long) {
    fun toJson(): JSONObject = JSONObject().put("n", n).put("sid", sid).put("name", name).put("from", from).put("text", text).put("ts", ts)
}

class ChatHub {
    private val lock = Any()
    private var seq = 0L
    private val msgs = ArrayList<ChatMsg>()

    fun add(sid: String, name: String, from: String, text: String) = synchronized(lock) {
        seq++
        msgs.add(ChatMsg(seq, sid, name, from, text, System.currentTimeMillis() / 1000))
        while (msgs.size > KEEP) msgs.removeAt(0)
    }

    fun since(n: Long): List<ChatMsg> = synchronized(lock) { msgs.filter { it.n > n } }
    fun last(): Long = synchronized(lock) { seq }

    fun sinceJson(n: Long): String {
        val a = JSONArray()
        since(n).forEach { a.put(it.toJson()) }
        return JSONObject().put("messages", a).toString()
    }

    companion object { const val KEEP = 500 }
}

/** Strips control characters, trims, caps at 64 chars. */
fun cleanName(s: String): String {
    var r = s.filter { !Character.isISOControl(it) }.trim()
    if (r.codePointCount(0, r.length) > 64) r = r.substring(0, r.offsetByCodePoints(0, 64))
    return r.ifEmpty { "Unknown device" }
}
