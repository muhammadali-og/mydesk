package com.mydesk.core

import java.io.ByteArrayOutputStream
import java.math.BigInteger
import java.security.AlgorithmParameters
import java.security.KeyFactory
import java.security.KeyPair
import java.security.KeyPairGenerator
import java.security.MessageDigest
import java.security.SecureRandom
import java.security.Signature
import java.security.interfaces.ECPrivateKey
import java.security.interfaces.ECPublicKey
import java.security.spec.ECGenParameterSpec
import java.security.spec.ECParameterSpec
import java.security.spec.ECPoint
import java.security.spec.ECPrivateKeySpec
import java.security.spec.ECPublicKeySpec
import java.security.spec.PKCS8EncodedKeySpec
import java.security.spec.X509EncodedKeySpec
import java.util.Base64
import javax.crypto.Cipher
import javax.crypto.KeyAgreement
import javax.crypto.Mac
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec

/** MDP v1 primitives (docs/PROTOCOL_V2.md section B, PROTOCOL_P2P.md section 1). JCA only. */
object Mdp {
    const val REC_HELLO_C = 0x01
    const val REC_HELLO_H = 0x02
    const val REC_SEALED = 0x10
    const val INNER_JSON = 0x01
    const val INNER_FRAME = 0x02
    const val INNER_CHUNK = 0x03
    const val MAX_RECORD = 8 shl 20

    val rng = SecureRandom()
    private val b64e = Base64.getEncoder()
    private val b64d = Base64.getDecoder()
    fun b64(b: ByteArray): String = b64e.encodeToString(b)
    fun unb64(s: String): ByteArray = b64d.decode(s)

    fun randomBytes(n: Int): ByteArray = ByteArray(n).also { rng.nextBytes(it) }
    fun sha256(vararg parts: ByteArray): ByteArray {
        val md = MessageDigest.getInstance("SHA-256")
        for (p in parts) md.update(p)
        return md.digest()
    }

    fun hmacSha256(key: ByteArray, vararg parts: ByteArray): ByteArray {
        val m = Mac.getInstance("HmacSHA256")
        m.init(SecretKeySpec(key, "HmacSHA256"))
        for (p in parts) m.update(p)
        return m.doFinal()
    }

    /** RFC 5869 HKDF-SHA256. */
    fun hkdf(ikm: ByteArray, salt: ByteArray, info: ByteArray, len: Int): ByteArray {
        val prk = hmacSha256(if (salt.isEmpty()) ByteArray(32) else salt, ikm)
        val out = ByteArrayOutputStream()
        var t = ByteArray(0)
        var i = 1
        while (out.size() < len) {
            t = hmacSha256(prk, t, info, byteArrayOf(i.toByte()))
            out.write(t)
            i++
        }
        return out.toByteArray().copyOf(len)
    }

    /** PBKDF2-HMAC-SHA256 over a raw byte password (Java's PBEKeySpec only takes char[]). */
    fun pbkdf2(password: ByteArray, salt: ByteArray, iter: Int, dkLen: Int): ByteArray {
        require(iter >= 1 && password.isNotEmpty())
        val mac = Mac.getInstance("HmacSHA256")
        mac.init(SecretKeySpec(password, "HmacSHA256"))
        val out = ByteArray(dkLen)
        var block = 1
        var pos = 0
        while (pos < dkLen) {
            mac.update(salt)
            mac.update(byteArrayOf((block ushr 24).toByte(), (block ushr 16).toByte(), (block ushr 8).toByte(), block.toByte()))
            var u = mac.doFinal()
            val t = u.copyOf()
            for (i in 1 until iter) {
                u = mac.doFinal(u)
                for (j in t.indices) t[j] = (t[j].toInt() xor u[j].toInt()).toByte()
            }
            val n = minOf(32, dkLen - pos)
            System.arraycopy(t, 0, out, pos, n)
            pos += n
            block++
        }
        return out
    }

    private val MOD = BigInteger.valueOf(9_000_000_000L)

    /** 10-digit serverless device ID (PROTOCOL_P2P.md section 1). */
    fun deriveId(spki: ByteArray): String {
        val k = pbkdf2(spki, "mydesk-id-v1".toByteArray(), 100000, 8)
        return BigInteger(1, k).mod(MOD).add(BigInteger.valueOf(1_000_000_000L)).toString()
    }

    /** "9D1C B523 D069 F7FE 7C11": first 10 bytes of SHA-256(SPKI), 5 groups of 4 hex digits. */
    fun fingerprint(spki: ByteArray): String {
        val h = sha256(spki)
        val s = h.copyOf(10).joinToString("") { "%02X".format(it) }
        return (0 until 5).joinToString(" ") { s.substring(it * 4, it * 4 + 4) }
    }

    fun transcriptHash(ephC: ByteArray, ephH: ByteArray, nonceC: ByteArray, nonceH: ByteArray, spki: ByteArray): ByteArray =
        sha256("MDP1".toByteArray(), ephC, ephH, nonceC, nonceH, sha256(spki))

    /** Returns (k_c2h, k_h2c). */
    fun deriveKeys(shared: ByteArray, th: ByteArray): Pair<ByteArray, ByteArray> {
        val okm = hkdf(shared, th, "MDP1 keys".toByteArray(), 64)
        return okm.copyOfRange(0, 32) to okm.copyOfRange(32, 64)
    }

    fun passwordProof(pwKey: ByteArray, th: ByteArray): ByteArray = hmacSha256(pwKey, "MDP1 auth".toByteArray(), th)
    fun checkPasswordProof(pwKey: ByteArray, th: ByteArray, proof: ByteArray): Boolean =
        pwKey.isNotEmpty() && MessageDigest.isEqual(passwordProof(pwKey, th), proof)

    // ---- ECDSA / ECDH helpers ----

    val p256: ECParameterSpec by lazy {
        val ap = AlgorithmParameters.getInstance("EC")
        ap.init(ECGenParameterSpec("secp256r1"))
        ap.getParameterSpec(ECParameterSpec::class.java)
    }

    private fun fixed32(v: BigInteger): ByteArray {
        val b = v.toByteArray()
        val out = ByteArray(32)
        if (b.size > 32) System.arraycopy(b, b.size - 32, out, 0, 32) else System.arraycopy(b, 0, out, 32 - b.size, b.size)
        return out
    }

    /** ASN.1 DER ECDSA signature -> raw r||s (64 bytes). */
    fun derToRaw(der: ByteArray): ByteArray {
        var i = 0
        require(der[i++].toInt() == 0x30)
        val l0 = der[i++].toInt() and 0xff
        if (l0 and 0x80 != 0) i += l0 and 0x7f
        require(der[i++].toInt() == 0x02)
        val rl = der[i++].toInt() and 0xff
        val r = BigInteger(1, der.copyOfRange(i, i + rl)); i += rl
        require(der[i++].toInt() == 0x02)
        val sl = der[i++].toInt() and 0xff
        val s = BigInteger(1, der.copyOfRange(i, i + sl))
        return fixed32(r) + fixed32(s)
    }

    /** Raw r||s -> ASN.1 DER. */
    fun rawToDer(raw: ByteArray): ByteArray {
        require(raw.size == 64)
        fun int(b: ByteArray): ByteArray {
            val v = BigInteger(1, b).toByteArray()
            return byteArrayOf(0x02, v.size.toByte()) + v
        }
        val body = int(raw.copyOfRange(0, 32)) + int(raw.copyOfRange(32, 64))
        return if (body.size < 128) byteArrayOf(0x30, body.size.toByte()) + body
        else byteArrayOf(0x30, 0x81.toByte(), body.size.toByte()) + body
    }

    fun verifyRaw(spki: ByteArray, msg: ByteArray, sig: ByteArray): Boolean {
        if (sig.size != 64) return false
        return try {
            val pk = KeyFactory.getInstance("EC").generatePublic(X509EncodedKeySpec(spki))
            val v = Signature.getInstance("SHA256withECDSA")
            v.initVerify(pk)
            v.update(msg)
            v.verify(rawToDer(sig))
        } catch (e: Exception) { false }
    }

    /** DER prefix of a named-curve P-256 SubjectPublicKeyInfo (the form WebCrypto exports), before the 65-byte point. */
    private val P256_SPKI_PREFIX = byteArrayOf(
        0x30, 0x59, 0x30, 0x13, 0x06, 0x07, 0x2a, 0x86.toByte(), 0x48, 0xce.toByte(), 0x3d, 0x02, 0x01,
        0x06, 0x08, 0x2a, 0x86.toByte(), 0x48, 0xce.toByte(), 0x3d, 0x03, 0x01, 0x07, 0x03, 0x42, 0x00,
    )
    const val P256_SPKI_LEN = 91

    /**
     * Parses a canonical P-256 SPKI (named curve, uncompressed, on-curve point) or returns null. Other curves,
     * algorithms and encodings are rejected so one key has exactly one byte form (device IDs and keys hash it).
     */
    fun p256FromSpki(spki: ByteArray): ECPublicKey? {
        if (spki.size != P256_SPKI_LEN) return null
        for (i in P256_SPKI_PREFIX.indices) if (spki[i] != P256_SPKI_PREFIX[i]) return null
        return try { decodePoint(spki.copyOfRange(P256_SPKI_PREFIX.size, spki.size)) } catch (e: Exception) { null }
    }

    /** Message a viewer device key signs (PROTOCOL_V2 B3b): ascii("MDP1 device") || TH. */
    fun deviceProofMessage(th: ByteArray): ByteArray = "MDP1 device".toByteArray(Charsets.US_ASCII) + th

    /** Verifies a B3b device proof: [dsig] is raw r||s ECDSA-P256-SHA256 over [deviceProofMessage] by the P-256 key [spki]. */
    fun verifyDeviceProof(spki: ByteArray, th: ByteArray, dsig: ByteArray): Boolean {
        if (dsig.size != 64) return false
        val pk = p256FromSpki(spki) ?: return false
        return try {
            val v = Signature.getInstance("SHA256withECDSA")
            v.initVerify(pk)
            v.update(deviceProofMessage(th))
            v.verify(rawToDer(dsig))
        } catch (e: Exception) { false }
    }

    fun encodePoint(pub: ECPublicKey): ByteArray = byteArrayOf(4) + fixed32(pub.w.affineX) + fixed32(pub.w.affineY)

    /** Decode and validate (on-curve) an uncompressed P-256 point. */
    fun decodePoint(b: ByteArray): ECPublicKey {
        require(b.size == 65 && b[0].toInt() == 4) { "bad point" }
        val x = BigInteger(1, b.copyOfRange(1, 33))
        val y = BigInteger(1, b.copyOfRange(33, 65))
        val p = BigInteger("ffffffff00000001000000000000000000000000ffffffffffffffffffffffff", 16)
        val bb = BigInteger("5ac635d8aa3a93e7b3ebbd55769886bc651d06b0cc53b0f63bce3c3e27d2604b", 16)
        require(x < p && y < p) { "bad point" }
        val lhs = y.multiply(y).mod(p)
        val rhs = x.multiply(x).multiply(x).subtract(x.multiply(BigInteger.valueOf(3))).add(bb).mod(p)
        require(lhs == rhs) { "point not on curve" }
        return KeyFactory.getInstance("EC").generatePublic(ECPublicKeySpec(ECPoint(x, y), p256)) as ECPublicKey
    }

    fun generateEphemeral(): KeyPair {
        val g = KeyPairGenerator.getInstance("EC")
        g.initialize(ECGenParameterSpec("secp256r1"), rng)
        return g.generateKeyPair()
    }

    fun privateFromScalar(scalar: ByteArray): ECPrivateKey =
        KeyFactory.getInstance("EC").generatePrivate(ECPrivateKeySpec(BigInteger(1, scalar), p256)) as ECPrivateKey

    /** 32-byte X coordinate. */
    fun ecdh(priv: java.security.PrivateKey, peer: ECPublicKey): ByteArray {
        val ka = KeyAgreement.getInstance("ECDH")
        ka.init(priv)
        ka.doPhase(peer, true)
        return ka.generateSecret()
    }

    // ---- sealed records ----

    fun sealNonce(ctr: Long): ByteArray {
        val n = ByteArray(12)
        for (i in 0 until 8) n[11 - i] = (ctr ushr (8 * i)).toByte()
        return n
    }

    private fun gcm(mode: Int, key: ByteArray, ctr: Long, aad: ByteArray): Cipher {
        val c = Cipher.getInstance("AES/GCM/NoPadding")
        c.init(mode, SecretKeySpec(key, "AES"), GCMParameterSpec(128, sealNonce(ctr)))
        c.updateAAD(aad)
        return c
    }

    fun seal(key: ByteArray, ctr: Long, inner: Int, payload: ByteArray): ByteArray {
        val hdr = ByteArray(9)
        hdr[0] = REC_SEALED.toByte()
        for (i in 0 until 8) hdr[8 - i] = (ctr ushr (8 * i)).toByte()
        val pt = ByteArray(1 + payload.size)
        pt[0] = inner.toByte()
        System.arraycopy(payload, 0, pt, 1, payload.size)
        return hdr + gcm(Cipher.ENCRYPT_MODE, key, ctr, hdr).doFinal(pt)
    }

    /** Returns inner type byte + payload, or null if authentication fails. */
    fun open(key: ByteArray, ctr: Long, rec: ByteArray): Pair<Int, ByteArray>? {
        if (rec.size < 9 + 16 + 1 || rec[0].toInt() != REC_SEALED) return null
        return try {
            val pt = gcm(Cipher.DECRYPT_MODE, key, ctr, rec.copyOfRange(0, 9)).doFinal(rec, 9, rec.size - 9)
            if (pt.isEmpty()) null else (pt[0].toInt() and 0xff) to pt.copyOfRange(1, pt.size)
        } catch (e: Exception) { null }
    }

    fun recordCounter(rec: ByteArray): Long {
        var v = 0L
        for (i in 1..8) v = (v shl 8) or (rec[i].toLong() and 0xff)
        return v
    }
}

/** Software ECDSA P-256 identity (tests, desktop use). The Android app should wrap AndroidKeyStore instead. */
class SoftwareIdentity(private val priv: ECPrivateKey, override val spki: ByteArray) : IdentityKey {
    override fun signRaw(msg: ByteArray): ByteArray {
        val s = Signature.getInstance("SHA256withECDSA")
        s.initSign(priv)
        s.update(msg)
        return Mdp.derToRaw(s.sign())
    }

    /** PKCS#8 DER of the private key (for persistence; persist [spki] alongside). */
    fun pkcs8(): ByteArray = priv.encoded

    companion object {
        fun generate(): SoftwareIdentity {
            val g = KeyPairGenerator.getInstance("EC")
            g.initialize(ECGenParameterSpec("secp256r1"))
            val kp = g.generateKeyPair()
            return SoftwareIdentity(kp.private as ECPrivateKey, kp.public.encoded)
        }

        fun fromPkcs8(der: ByteArray, spki: ByteArray): SoftwareIdentity =
            SoftwareIdentity(KeyFactory.getInstance("EC").generatePrivate(PKCS8EncodedKeySpec(der)) as ECPrivateKey, spki)
    }
}
