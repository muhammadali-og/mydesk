package com.mydesk.core

import org.json.JSONObject
import java.io.IOException
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

class ProtocolException(msg: String) : IOException(msg)
class PipeTimeoutException : IOException("timed out")

/** Carries MDP records: the MQTT signaling exchange or a WebRTC data channel. */
interface RecordPipe {
    /** Blocks up to [timeoutMs]; throws [PipeTimeoutException] / [IOException] when closed. */
    fun read(timeoutMs: Long): ByteArray
    fun write(rec: ByteArray)
    fun close()
    /** Waits up to [timeoutMs] until what was written has left: [close] drops what is still queued. */
    fun flush(timeoutMs: Long) {}
    /** Signalling through a public broker, where anyone can inject records. */
    val isPublic: Boolean get() = false
}

/** Shared queue-based read side for pipes. */
abstract class QueuePipe(capacity: Int = 64) : RecordPipe {
    protected val queue = LinkedBlockingQueue<ByteArray>(capacity)
    protected val closedFlag = AtomicBoolean(false)
    private val poison = ByteArray(0)

    val isClosed: Boolean get() = closedFlag.get()

    override fun read(timeoutMs: Long): ByteArray {
        val deadline = System.nanoTime() + TimeUnit.MILLISECONDS.toNanos(timeoutMs)
        while (true) {
            val left = deadline - System.nanoTime()
            val r = queue.poll(maxOf(left, 0L), TimeUnit.NANOSECONDS)
            if (r === poison) { queue.offer(poison); throw IOException("connection closed") }
            if (r != null) return r
            if (closedFlag.get()) throw IOException("connection closed")
            if (left <= 0) throw PipeTimeoutException()
        }
    }

    /** Blocks (backpressure) while the consumer is slow; gives up when closed. */
    protected fun deliver(rec: ByteArray) {
        while (!closedFlag.get()) {
            if (queue.offer(rec, 50, TimeUnit.MILLISECONDS)) return
        }
    }

    protected fun markClosed(): Boolean {
        if (!closedFlag.compareAndSet(false, true)) return false
        queue.offer(poison)
        return true
    }
}

/** Sealed MDP channel: per-direction keys and counters starting at 0. */
class SecureChannel(@Volatile var pipe: RecordPipe, private val sendKey: ByteArray, private val recvKey: ByteArray) {
    private var sendCtr = 0L
    private var recvCtr = 0L
    private val wlock = Any()

    /** Seals and sends one inner message. Counter order equals wire order (both under the lock). */
    fun send(inner: Int, payload: ByteArray) {
        synchronized(wlock) {
            val rec = Mdp.seal(sendKey, sendCtr, inner, payload)
            sendCtr++
            pipe.write(rec)
        }
    }

    fun sendJson(o: JSONObject) = send(Mdp.INNER_JSON, o.toString().toByteArray(Charsets.UTF_8))

    /** Next inner message (type, payload). One reader thread only. */
    fun recv(timeoutMs: Long): Pair<Int, ByteArray> {
        val deadline = System.nanoTime() + timeoutMs * 1_000_000
        while (true) {
            val rec = pipe.read(maxOf(1L, (deadline - System.nanoTime()) / 1_000_000))
            try { return open(rec) } catch (e: ProtocolException) { if (!pipe.isPublic) throw e } // an injected record must not end the attempt
        }
    }

    private fun open(rec: ByteArray): Pair<Int, ByteArray> {
        if (rec.size < 9 + 16 + 1 || rec[0].toInt() != Mdp.REC_SEALED) throw ProtocolException("bad record")
        if (Mdp.recordCounter(rec) != recvCtr) throw ProtocolException("out-of-order record")
        val r = Mdp.open(recvKey, recvCtr, rec) ?: throw ProtocolException("decryption failed")
        recvCtr++
        return r
    }

    /** Move to another pipe keeping keys and counters (MQTT -> data channel). */
    fun rebind(p: RecordPipe) { synchronized(wlock) { pipe = p } }
}

class ClientHello(val eph: ByteArray, val nonce: ByteArray, val name: String)

/** What hello.auth advertises. [device]: accepts B3b device proofs; [remember]: password sign-ins may be remembered. */
class AuthInfo(
    val password: Boolean, val interactive: Boolean, val salt: ByteArray?, val iter: Int, val resume: Boolean = false,
    val device: Boolean = false, val remember: Boolean = false, val totp: Boolean = false,
    val support: SupportOffer? = null,
)

/** Host side of the handshake (PROTOCOL_V2 B1). Returns channel, transcript hash and client hello. */
fun hostHandshake(
    pipe: RecordPipe, id: IdentityKey, hostId: String, hostName: String, auth: AuthInfo, timeoutMs: Long,
): Triple<SecureChannel, ByteArray, ClientHello> {
    val deadline = System.nanoTime() + timeoutMs * 1_000_000
    fun left() = maxOf(1L, (deadline - System.nanoTime()) / 1_000_000)
    val rec = pipe.read(left())
    if (rec.size < 2 || rec[0].toInt() != Mdp.REC_HELLO_C) throw ProtocolException("mdp: expected client hello")
    val hc = try { Json.parseObjectSafe(rec, 1, rec.size - 1) } catch (e: Exception) { throw ProtocolException("mdp: bad client hello") }
    if (hc.optInt("v") != 1) throw ProtocolException("mdp: bad client hello")
    val ephC: ByteArray
    val nonceC: ByteArray
    try { ephC = Mdp.unb64(hc.getString("eph")); nonceC = Mdp.unb64(hc.getString("nonce")) } catch (e: Exception) { throw ProtocolException("mdp: bad client hello fields") }
    if (ephC.size != 65 || nonceC.size != 32) throw ProtocolException("mdp: bad client hello fields")
    val peer = try { Mdp.decodePoint(ephC) } catch (e: Exception) { throw ProtocolException("mdp: bad client key") }
    val eph = Mdp.generateEphemeral()
    val nonceH = Mdp.randomBytes(32)
    val ephH = Mdp.encodePoint(eph.public as java.security.interfaces.ECPublicKey)
    val th = Mdp.transcriptHash(ephC, ephH, nonceC, nonceH, id.spki)
    val sig = id.signRaw(th)
    val a = JSONObject().put("password", auth.password).put("interactive", auth.interactive)
    if (auth.resume) a.put("resume", true)
    if (auth.device) a.put("device", true).put("remember", auth.remember)
    if (auth.password && auth.salt != null) a.put("salt", Mdp.b64(auth.salt)).put("iter", auth.iter)
    if (auth.totp) a.put("totp", true)
    auth.support?.let { a.put("support", JSONObject().put("salt", Mdp.b64(it.salt)).put("iter", it.iter)) }
    val hh = JSONObject().put("v", 1).put("eph", Mdp.b64(ephH)).put("nonce", Mdp.b64(nonceH))
        .put("pub", Mdp.b64(id.spki)).put("name", hostName).put("id", hostId).put("sig", Mdp.b64(sig)).put("auth", a)
    pipe.write(byteArrayOf(Mdp.REC_HELLO_H.toByte()) + hh.toString().toByteArray(Charsets.UTF_8))
    val shared = Mdp.ecdh(eph.private, peer)
    val (c2h, h2c) = Mdp.deriveKeys(shared, th)
    return Triple(SecureChannel(pipe, h2c, c2h), th, ClientHello(ephC, nonceC, hc.optString("name", "")))
}

// ---------- data channel framing (PROTOCOL_P2P.md section 4) ----------

object DcFraming {
    const val FRAGMENT = 16 shl 10
    const val PRE_AUTH_MAX = 64 shl 10
    const val MAX_RECORD = 8 shl 20
    const val MAX_BUFFERED = 8L shl 20

    /** Splits a record into DC messages: flag 0 whole, 1 more follow, 2 last. */
    fun fragment(rec: ByteArray): List<ByteArray> {
        val out = ArrayList<ByteArray>()
        var off = 0
        while (true) {
            val end = minOf(off + FRAGMENT, rec.size)
            var flag = 0
            if (off > 0 || end < rec.size) flag = if (end == rec.size) 2 else 1
            val m = ByteArray(1 + end - off)
            m[0] = flag.toByte()
            System.arraycopy(rec, off, m, 1, end - off)
            out.add(m)
            if (end == rec.size) return out
            off = end
        }
    }
}

/** Reassembles DC messages. [onMessage] returns a complete record, or null while incomplete; throws on violations. */
class DcAssembler(@Volatile var limit: Int = DcFraming.PRE_AUTH_MAX) {
    private var asm = java.io.ByteArrayOutputStream()

    fun onMessage(b: ByteArray): ByteArray? {
        if (b.isEmpty()) return null
        val payloadLen = b.size - 1
        when (b[0].toInt()) {
            0 -> {
                if (asm.size() != 0 || payloadLen > limit) throw ProtocolException("bad whole record")
                return b.copyOfRange(1, b.size)
            }
            1, 2 -> {
                if (asm.size() + payloadLen > limit) throw ProtocolException("record too large")
                asm.write(b, 1, payloadLen)
                if (b[0].toInt() == 2) {
                    val r = asm.toByteArray()
                    asm = java.io.ByteArrayOutputStream()
                    return r
                }
                return null
            }
            else -> throw ProtocolException("bad flag")
        }
    }
}

/** Record pipe over a data channel. */
class DcPipe(private val ch: DataChannelLike, private val onClosed: () -> Unit) : QueuePipe() {
    private val asm = DcAssembler()

    init {
        ch.onMessage = { m ->
            try { asm.onMessage(m)?.let { deliver(it) } } catch (e: ProtocolException) { close() }
        }
        ch.onClose = { close() }
    }

    /** Lifts the pre-auth record size limit. */
    fun authed() { asm.limit = Mdp.MAX_RECORD }

    val remoteIp: String? get() = ch.remoteIp

    override fun write(rec: ByteArray) {
        while (ch.bufferedAmount > DcFraming.MAX_BUFFERED) {
            if (closedFlag.get()) throw IOException("connection closed")
            Thread.sleep(5)
        }
        for (m in DcFraming.fragment(rec)) {
            if (closedFlag.get() || !ch.send(m)) throw IOException("data channel send failed")
        }
    }

    override fun flush(timeoutMs: Long) {
        val until = System.nanoTime() + timeoutMs * 1_000_000
        while (!closedFlag.get() && ch.bufferedAmount > 0 && System.nanoTime() < until) Thread.sleep(5)
        // an empty queue only means "handed to the network": leave a lost packet one chance to be sent again
        if (!closedFlag.get()) Thread.sleep(minOf(150L, maxOf(0L, (until - System.nanoTime()) / 1_000_000)))
    }

    override fun close() {
        if (markClosed()) {
            try { ch.close() } catch (_: Exception) {}
            try { onClosed() } catch (_: Exception) {}
        }
    }
}

