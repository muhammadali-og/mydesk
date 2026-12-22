package com.mydesk.core

import java.nio.ByteBuffer
import javax.crypto.Mac
import javax.crypto.spec.SecretKeySpec

/**
 * Two-step codes for the unattended password (PROTOCOL_V2 B3c, port of host/totp.go): the 6-digit code of an
 * authenticator app (RFC 6238, SHA-1, 30 s) or a one-time backup code.
 */
object Totp {
    const val STEP = 30L
    const val BACKUP_CODES = 8
    /** No 0/O, 1/I/L (also the support code's alphabet). */
    const val ALPHABET = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
    private const val BASE32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"

    fun code(secret: ByteArray, step: Long): String {
        val m = Mac.getInstance("HmacSHA1")
        m.init(SecretKeySpec(secret, "HmacSHA1"))
        val h = m.doFinal(ByteBuffer.allocate(8).putLong(step).array())
        val n = ByteBuffer.wrap(h, h.last().toInt() and 0xf, 4).int and 0x7fffffff
        return (n % 1_000_000).toString().padStart(6, '0')
    }

    /** The step [code] belongs to (now or one either side, later than [last] = used already), or -1. */
    fun match(secret: ByteArray, code: String, nowSeconds: Long, last: Long): Long {
        var found = -1L
        val cur = nowSeconds / STEP
        for (s in cur - 1..cur + 1) {
            if (Mdp.sha256(code(secret, s).toByteArray()).contentEquals(Mdp.sha256(code.toByteArray())) && s > last) found = s
        }
        return found
    }

    fun base32(b: ByteArray): String {
        val out = StringBuilder()
        var buf = 0
        var bits = 0
        for (x in b) {
            buf = (buf shl 8) or (x.toInt() and 0xff)
            bits += 8
            while (bits >= 5) { bits -= 5; out.append(BASE32[(buf shr bits) and 31]) }
        }
        if (bits > 0) out.append(BASE32[(buf shl (5 - bits)) and 31])
        return out.toString()
    }

    /** Go's url.PathEscape. */
    private fun pathEscape(s: String): String = s.toByteArray(Charsets.UTF_8).joinToString("") {
        val c = (it.toInt() and 0xff).toChar()
        if (c in 'a'..'z' || c in 'A'..'Z' || c in '0'..'9' || c in "-_.~\$&+:=@") c.toString() else "%%%02X".format(c.code)
    }

    /** What the authenticator app reads from the QR code. The name is cut so the text always fits the QR size. */
    fun uri(secret: ByteArray, name: String): String {
        var n = name
        while (n.isNotEmpty() && pathEscape(n).length > 48) n = n.substring(0, n.offsetByCodePoints(n.length, -1))
        return "otpauth://totp/MyDesk:${pathEscape(n)}?secret=${base32(secret)}&issuer=MyDesk"
    }

    fun random(n: Int): String = String(CharArray(n) { ALPHABET[Mdp.rng.nextInt(ALPHABET.length)] })

    /** Drops the spaces and dashes people type. */
    fun clean(s: String): String = s.replace(" ", "").replace("-", "").uppercase()

    fun backupHash(cleanCode: String): String = Mdp.sha256(cleanCode.toByteArray()).joinToString("") { "%02x".format(it) }
}
