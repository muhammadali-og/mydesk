package com.mydesk.core

import org.json.JSONArray
import org.json.JSONObject
import java.security.MessageDigest

/** A viewer device key whose proof verified in this handshake (PROTOCOL_V2 B3b). */
class DeviceIdentity(val spki: ByteArray, val id: String) {
    /** First 16 hex characters of SHA-256(SPKI): the handle the UI uses for removal. */
    val key: String = TrustStore.keyOf(spki)
}

/** One trusted device. [until] is unix seconds, 0 = no expiry. [via]: interactive | password | session. */
data class TrustedDevice(
    val pub: String,
    val id: String,
    val name: String,
    val perm: Perm,
    val added: Long,
    val until: Long,
    val lastUsed: Long,
    val via: String,
) {
    val key: String = TrustStore.keyOf(Mdp.unb64(pub))

    fun expired(now: Long) = until != 0L && now >= until

    /** Whether this entry is for exactly [spki] (the 64-bit [key] alone could collide). */
    fun matches(spki: ByteArray): Boolean = MessageDigest.isEqual(Mdp.unb64(pub), spki)

    fun toStoreJson(): JSONObject = JSONObject().put("pub", pub).put("id", id).put("name", name).put("perm", perm.toJson())
        .put("added", added).put("until", until).put("last_used", lastUsed).put("via", via)

    /** Host UI bridge shape: the SPKI is replaced by [key]. */
    fun toUiJson(): JSONObject = JSONObject().put("key", key).put("id", id).put("name", name).put("perm", perm.toJson())
        .put("added", added).put("until", until).put("last_used", lastUsed).put("via", via)
}

/** A grant was refused; [message] is shown to the host user. */
open class TrustRefusedException(msg: String) : IllegalStateException(msg)
class TrustFullException : TrustRefusedException(TrustStore.FULL_MSG)

/**
 * Persistent trusted-device list (PROTOCOL_V2 B3b), stored as a JSON array under [STORE_KEY]. Capped at [CAP]
 * entries; expiry uses the wall clock [clock] (unix seconds) so it survives restarts, and expired entries are
 * dropped on load and on every lookup. All methods are thread-safe.
 */
class TrustStore(
    private val store: Store,
    private val clock: () -> Long = { System.currentTimeMillis() / 1000 },
) {
    private val lock = Any()
    private var loaded = false
    private val entries = LinkedHashMap<String, TrustedDevice>() // key -> entry, oldest first
    /** last_used value most recently written to [store], per key (writes are throttled). */
    private val persistedUse = HashMap<String, Long>()

    /** Live entries, oldest first. */
    fun list(): List<TrustedDevice> = synchronized(lock) {
        loadLocked()
        purgeLocked()
        entries.values.toList()
    }

    /** The live entry for exactly this device key [spki], or null if unknown, expired or only a key-prefix match. */
    fun lookup(spki: ByteArray): TrustedDevice? = synchronized(lock) {
        loadLocked()
        purgeLocked()
        entries[keyOf(spki)]?.takeIf { it.matches(spki) }
    }

    /** The live entry listed under the UI handle [key] (removal and tests; device matching uses [lookup]). */
    fun byKey(key: String): TrustedDevice? = synchronized(lock) {
        loadLocked()
        purgeLocked()
        entries[key]
    }

    /** Whether a grant for [spki] would fit (re-trusting a listed device always does; a key-prefix clash never does). */
    fun canGrant(spki: ByteArray): Boolean = synchronized(lock) {
        loadLocked()
        purgeLocked()
        val e = entries[keyOf(spki)]
        if (e != null) e.matches(spki) else entries.size < CAP
    }

    /**
     * Trusts [dev] for [days] (1, 7, 30, 90 or [FOREVER]), replacing any entry for the same device.
     * [keepPasswordVia]: re-trusting an entry stored via "password" keeps "password" (it still goes on a password
     * change). [stillValid] is re-checked under the store lock right before writing (e.g. "the password has not
     * changed since the sign-in"). Throws [IllegalArgumentException] for bad durations and [TrustRefusedException]
     * when the list is full, another device's key has the same [DeviceIdentity.key], or [stillValid] fails.
     */
    fun grant(
        dev: DeviceIdentity, name: String, perm: Perm, days: Int, via: String,
        keepPasswordVia: Boolean = false, stillValid: () -> Boolean = { true },
    ): TrustedDevice {
        require(validDays(days)) { "invalid trust duration" }
        require(via in VIA) { "invalid trust source" }
        synchronized(lock) {
            loadLocked()
            purgeLocked()
            val old = entries[dev.key]
            if (old != null && !old.matches(dev.spki)) throw TrustRefusedException(CLASH_MSG)
            if (old == null && entries.size >= CAP) throw TrustFullException()
            if (!stillValid()) throw TrustRefusedException(STALE_MSG)
            val effVia = if (keepPasswordVia && old?.via == "password") "password" else via
            val now = clock()
            val e = TrustedDevice(Mdp.b64(dev.spki), dev.id, cleanName(name), perm, now, untilFor(days, now), now, effVia)
            entries.remove(dev.key) // re-insert: a replaced entry counts as new
            entries[dev.key] = e
            saveLocked()
            return e
        }
    }

    /** Lets the device listed under [key] in for [days] from now; returns its new entry or null. */
    fun retime(key: String, days: Int): TrustedDevice? = synchronized(lock) {
        require(validDays(days)) { "invalid trust duration" }
        loadLocked()
        purgeLocked()
        val e = entries[key]?.copy(until = untilFor(days, clock())) ?: return@synchronized null
        entries[key] = e
        saveLocked()
        e
    }

    /** Removes the entry for exactly this device key [spki]; returns it or null. */
    fun removeDevice(spki: ByteArray): TrustedDevice? = synchronized(lock) {
        loadLocked()
        val e = entries[keyOf(spki)]?.takeIf { it.matches(spki) } ?: return@synchronized null
        entries.remove(e.key)
        saveLocked()
        e
    }

    /** Removes one device by its UI handle; returns the removed entry or null. */
    fun remove(key: String): TrustedDevice? = synchronized(lock) {
        loadLocked()
        val e = entries.remove(key) ?: return@synchronized null
        saveLocked()
        e
    }

    /** Removes every device; returns what was removed. */
    fun clear(): List<TrustedDevice> = synchronized(lock) {
        loadLocked()
        val all = entries.values.toList()
        entries.clear()
        saveLocked()
        all
    }

    /** Removes every entry granted [via] a given path (password set/change/clear drops "password"). */
    fun removeVia(via: String): List<TrustedDevice> = synchronized(lock) {
        loadLocked()
        val gone = entries.values.filter { it.via == via }
        if (gone.isNotEmpty()) {
            gone.forEach { entries.remove(it.key) }
            saveLocked()
        }
        gone
    }

    /** Records a use, and what the device calls itself now. Kept in memory at once; persisted at most every [TOUCH_PERSIST_S] per device, a new name at once. */
    fun touch(key: String, name: String? = null) = synchronized(lock) {
        loadLocked()
        val e = entries[key] ?: return@synchronized
        val now = clock()
        entries[key] = e.copy(lastUsed = now, name = name ?: e.name)
        if (entries[key]!!.name != e.name || now - (persistedUse[key] ?: e.lastUsed) >= TOUCH_PERSIST_S) saveLocked()
    }

    private fun loadLocked() {
        if (loaded) return
        loaded = true
        entries.clear()
        parse(store.get(STORE_KEY)).forEach { entries[it.key] = it }
        persistedUse.clear()
        entries.values.forEach { persistedUse[it.key] = it.lastUsed }
        purgeLocked()
    }

    private fun purgeLocked() {
        val now = clock()
        if (entries.values.removeIf { it.expired(now) }) saveLocked()
    }

    private fun saveLocked() {
        val a = JSONArray()
        entries.values.forEach { a.put(it.toStoreJson()) }
        store.put(STORE_KEY, if (a.length() == 0) null else a.toString())
        persistedUse.clear()
        entries.values.forEach { persistedUse[it.key] = it.lastUsed }
    }

    companion object {
        const val CAP = 20
        const val STORE_KEY = "trusted"
        /** Duration value meaning "no expiry" (stored as until = 0). */
        const val FOREVER = -1
        const val FULL_MSG = "Remove a trusted device first"
        const val CLASH_MSG = "Another trusted device has the same key ID; remove it first"
        const val STALE_MSG = "The password changed since this viewer signed in"
        const val TOUCH_PERSIST_S = 60L
        private const val DAY_S = 86_400L
        private val DURATIONS = setOf(1, 7, 30, 90)
        private val VIA = setOf("interactive", "password", "session")
        private val ID_RE = Regex("^[1-9][0-9]{9}$")
        private val KEY_RE = Regex("^[0-9a-f]{16}$")

        /** Test hook: replaces [keyOf] to simulate 64-bit key collisions. Never set in production. */
        @Volatile internal var keyOfOverride: ((ByteArray) -> String)? = null

        fun keyOf(spki: ByteArray): String =
            keyOfOverride?.invoke(spki) ?: Mdp.sha256(spki).copyOf(8).joinToString("") { "%02x".format(it) }
        fun validDays(days: Int) = days == FOREVER || days in DURATIONS
        fun validKey(key: String) = KEY_RE.matches(key)
        fun untilFor(days: Int, now: Long): Long = if (days == FOREVER) 0L else now + days * DAY_S

        /** Defensive parse of the stored list: corrupt input yields an empty list, bad items are skipped. */
        fun parse(s: String?): List<TrustedDevice> {
            if (s.isNullOrEmpty()) return emptyList()
            return try {
                Json.checkShape(s)
                val arr = JSONArray(s)
                val out = LinkedHashMap<String, TrustedDevice>()
                for (i in 0 until arr.length()) {
                    val o = arr.optJSONObject(i) ?: continue
                    val pub = o.optString("pub")
                    val spki = try { Mdp.unb64(pub) } catch (e: Exception) { continue }
                    if (Mdp.p256FromSpki(spki) == null) continue
                    val id = o.optString("id")
                    val via = o.optString("via")
                    val until = o.optLong("until", -1)
                    if (!ID_RE.matches(id) || via !in VIA || until < 0) continue
                    val perm = o.optJSONObject("perm")?.let { Perm.fromJson(it) } ?: Perm.VIEW
                    val e = TrustedDevice(Mdp.b64(spki), id, cleanName(o.optString("name")), perm,
                        o.optLong("added"), until, o.optLong("last_used"), via)
                    out.remove(e.key)
                    out[e.key] = e
                }
                out.values.toList().takeLast(CAP)
            } catch (e: Exception) {
                emptyList()
            }
        }
    }
}
