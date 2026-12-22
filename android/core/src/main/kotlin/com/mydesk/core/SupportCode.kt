package com.mydesk.core

/** The hello's support offer: PBKDF2 parameters while a code can be used. */
class SupportOffer(val salt: ByteArray, val iter: Int)

/**
 * Support code ("Get help", PROTOCOL_V2 B3d, port of host/support.go): lets one helper connect once. In memory
 * only, for [TTL_MS]. [now] is a monotonic clock in milliseconds.
 */
internal class SupportCode(private val now: () -> Long) {
    private var code = ""
    private var key: ByteArray? = null
    private var salt = ByteArray(0)
    private var expires = 0L
    private var fails = 0

    /** Replaces the current code. */
    fun issue() {
        val c = Totp.random(LEN)
        val s = Mdp.randomBytes(16)
        val k = Mdp.pbkdf2(c.toByteArray(), s, MyDeskHost.PBKDF2_ITER, 32) // slow: not under the lock
        synchronized(this) { code = c; salt = s; key = k; expires = now() + TTL_MS; fails = 0 }
    }

    @Synchronized fun clear() { code = ""; key = null }

    private fun live() = key != null && now() < expires

    /** (code, milliseconds left), or ("", 0). */
    @Synchronized fun current(): Pair<String, Long> = if (live()) code to expires - now() else "" to 0L

    /** The hello's part: the salt while a code can be used. */
    @Synchronized fun offer(): SupportOffer? = if (live()) SupportOffer(salt, MyDeskHost.PBKDF2_ITER) else null

    /** Uses the code up. Too many wrong ones end it early. */
    @Synchronized fun redeem(th: ByteArray, proof: ByteArray): Boolean {
        val k = key
        if (k == null || !live()) return false
        val ok = Mdp.checkPasswordProof(k, th, proof)
        if (!ok) fails++
        if (ok || fails >= MAX_FAILS) clear()
        return ok
    }

    companion object {
        const val TTL_MS = 10 * 60_000L
        const val LEN = 8
        const val MAX_FAILS = 50 // guesses are rate limited; a low number lets a stranger kill every code
    }
}
