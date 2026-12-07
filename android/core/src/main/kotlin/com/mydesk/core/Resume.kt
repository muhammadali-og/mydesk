package com.mydesk.core

import java.security.MessageDigest

/**
 * One successful password/interactive auth. Every ticket and session resumed from it shares the grant, which fixes
 * the name the host user approved, the resume rate limit and host-user revocation (PROTOCOL_V2 B3a).
 * Mutable state is guarded by the owning [ResumeStore] lock. [device] is the viewer device key verified at the
 * original auth (PROTOCOL_V2 B3b), so resumed sessions keep their device identity and trust state.
 */
/** How a grant's original sign-in happened. Resumes inherit it. */
enum class Lineage {
    PASSWORD, INTERACTIVE,
    /** Trusted-device sign-in whose entry was granted by the host user (Accept dialog or session card). */
    DEVICE,
    /** Trusted-device sign-in whose entry came from password + remember (or a card on a password session). */
    DEVICE_PASSWORD;

    /** Ultimately rests on the unattended password: anything it trusts must go when the password changes. */
    val passwordBased: Boolean get() = this == PASSWORD || this == DEVICE_PASSWORD
    val deviceSignIn: Boolean get() = this == DEVICE || this == DEVICE_PASSWORD
}

/**
 * [lineage]: how the original sign-in happened. [passHash]: the stored password hash at that sign-in, for
 * password-based lineages (a later password change makes it stale).
 */
class Grant(
    val name: String,
    val device: DeviceIdentity? = null,
    val lineage: Lineage = Lineage.INTERACTIVE,
    val passHash: String? = null,
) {
    internal var revoked = false
    internal val resumes = ArrayDeque<Long>()
    val isRevoked: Boolean get() = revoked
}

/** What a resume ticket points at: the session it was issued for. */
interface ResumeHandle {
    val sid: String
    val name: String
    val grant: Grant
    /** The session's CURRENT permissions (after any reduction by the host user). */
    val perm: Perm
    /** Freezes the permissions (later changes fail) and returns them. Idempotent. */
    fun freezePerm(): Perm
    /** Stops the session without a bye. Must be idempotent. */
    fun stop()
}

class Redeemed(val handle: ResumeHandle, val grant: Grant, val perm: Perm)

/**
 * In-memory session-resume ticket store. Keeps only SHA-256(ticket). A ticket is valid while its session runs
 * and for [ttlMs] after the session ended abnormally. Single use, capped at [cap] entries (oldest evicted).
 * [clock] must be monotonic (milliseconds).
 */
class ResumeStore(
    private val clock: () -> Long = { System.nanoTime() / 1_000_000L },
    private val ttlMs: Long = TTL_MS,
    private val cap: Int = CAP,
    private val maxResumesPerMin: Int = MAX_RESUMES_PER_MIN,
) {
    private class Entry(val handle: ResumeHandle) {
        /** 0 while the session is running, else the (monotonic) time it ended abnormally. */
        var endedAt = 0L
        var ended = false
    }

    private val lock = Any()
    private val entries = LinkedHashMap<String, Entry>() // insertion order = age

    /** Bumped by [clear]; an auth that began under an older epoch gets no ticket. */
    @Volatile var epoch = 0L
        private set

    private fun hashOf(ticket: ByteArray): String =
        MessageDigest.getInstance("SHA-256").digest(ticket).joinToString("") { "%02x".format(it) }

    /**
     * Issues a fresh 32-byte ticket for [h], or null if the store was cleared since [epochAtStart] or the grant
     * was revoked.
     */
    fun issue(h: ResumeHandle, epochAtStart: Long = epoch): ByteArray? {
        val t = Mdp.randomBytes(32)
        synchronized(lock) {
            if (epochAtStart != epoch || h.grant.revoked) return null
            purgeLocked()
            entries[hashOf(t)] = Entry(h)
            while (entries.size > cap) entries.remove(entries.keys.first())
        }
        return t
    }

    /**
     * Single-use redeem. Rejects unknown/expired tickets, revoked grants and grants over the rate limit (3/min).
     * On success the ticket is deleted and the old session's permissions are frozen and returned; the caller
     * must then stop the old session before sending auth_ok. [accept] is checked under the lock before anything is
     * consumed; a grant it refuses is revoked (e.g. a device-lineage grant whose trust is gone).
     */
    fun redeem(ticket: ByteArray, accept: (Grant) -> Boolean = { true }): Redeemed? = synchronized(lock) {
        purgeLocked()
        val key = hashOf(ticket)
        val e = entries[key] ?: return@synchronized null
        val g = e.handle.grant
        if (!g.revoked && !accept(g)) revokeLocked(g)
        if (g.revoked) { entries.remove(key); return@synchronized null }
        val now = clock()
        while (g.resumes.isNotEmpty() && now - g.resumes.first() >= 60_000L) g.resumes.removeFirst()
        if (g.resumes.size >= maxResumesPerMin) return@synchronized null
        g.resumes.addLast(now)
        entries.remove(key)
        Redeemed(e.handle, g, e.handle.freezePerm())
    }

    /**
     * Runs [register] under the store lock if [grant] is not revoked, so a host-user Disconnect either sees the
     * registered session or makes this return false. Returns whether it ran.
     */
    fun admit(grant: Grant, register: () -> Unit): Boolean = synchronized(lock) {
        if (grant.revoked) return@synchronized false
        register()
        true
    }

    /** The session ended. Abnormal ends keep their tickets for [ttlMs]; normal ends revoke them. */
    fun sessionEnded(sid: String, abnormal: Boolean) {
        if (!abnormal) { revokeSession(sid); return }
        val now = clock()
        synchronized(lock) {
            entries.values.filter { it.handle.sid == sid }.forEach { if (!it.ended) { it.ended = true; it.endedAt = now } }
        }
    }

    /** Revokes every ticket of a session (client bye). */
    fun revokeSession(sid: String) {
        synchronized(lock) { entries.values.removeIf { it.handle.sid == sid } }
    }

    /** Host-user Disconnect: revokes the whole grant and all its tickets. Call before sending bye. */
    fun revokeGrant(grant: Grant) {
        synchronized(lock) { revokeLocked(grant) }
    }

    /**
     * Revokes every grant matching [pred], among stored tickets and the grants of [live] sessions (which keep
     * running but can no longer be resumed). Returns how many grants were revoked.
     */
    fun revokeWhere(live: Collection<Grant>, pred: (Grant) -> Boolean): Int = synchronized(lock) {
        val hit = (live + entries.values.map { it.handle.grant }).filter { !it.revoked && pred(it) }.distinct()
        hit.forEach { revokeLocked(it) }
        hit.size
    }

    private fun revokeLocked(grant: Grant) {
        grant.revoked = true
        entries.values.removeIf { it.handle.grant === grant }
    }

    fun clear() = synchronized(lock) { entries.clear(); epoch++ }

    /** Names of sessions that ended abnormally and can still be resumed (oldest first, distinct by session). */
    fun waiting(): List<String> = synchronized(lock) {
        purgeLocked()
        entries.values.filter { it.ended }.distinctBy { it.handle.sid }.map { it.handle.grant.name }
    }

    /** Millis until the last-expiring waiting ticket expires, or null if none is waiting. */
    fun msUntilAllExpired(): Long? = synchronized(lock) {
        purgeLocked()
        val last = entries.values.filter { it.ended }.maxOfOrNull { it.endedAt } ?: return@synchronized null
        maxOf(0L, last + ttlMs - clock())
    }

    val size: Int get() = synchronized(lock) { entries.size }

    private fun purgeLocked() {
        val now = clock()
        entries.values.removeIf { it.ended && now - it.endedAt >= ttlMs }
    }

    companion object {
        const val TTL_MS = 120_000L
        const val CAP = 32
        const val MAX_RESUMES_PER_MIN = 3
    }
}
