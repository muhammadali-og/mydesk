package com.mydesk.core

import org.json.JSONObject
import java.io.File
import java.io.IOException
import java.nio.ByteBuffer
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit

fun hex(s: String): ByteArray = ByteArray(s.length / 2) { s.substring(it * 2, it * 2 + 2).toInt(16).toByte() }
fun ByteArray.hex(): String = joinToString("") { "%02x".format(it) }

fun loadVectors(): JSONObject {
    var d: File? = File("").absoluteFile
    while (d != null) {
        val f = File(d, "docs/test-vectors.json")
        if (f.exists()) return JSONObject(f.readText())
        d = d.parentFile
    }
    error("docs/test-vectors.json not found")
}

/** In-memory record pipe pair. */
class MemPipe(private val out: LinkedBlockingQueue<ByteArray>, private val inp: LinkedBlockingQueue<ByteArray>) : RecordPipe {
    @Volatile var closed = false
    override fun read(timeoutMs: Long): ByteArray {
        val deadline = System.nanoTime() + timeoutMs * 1_000_000
        while (true) {
            val left = deadline - System.nanoTime()
            val r = inp.poll(minOf(maxOf(left, 0), 100_000_000L), TimeUnit.NANOSECONDS)
            if (r != null) return r
            if (closed) throw IOException("closed")
            if (left <= 0) throw PipeTimeoutException()
        }
    }
    override fun write(rec: ByteArray) { if (closed) throw IOException("closed"); out.put(rec) }
    override fun close() { closed = true }

    companion object {
        fun pair(): Pair<MemPipe, MemPipe> {
            val a = LinkedBlockingQueue<ByteArray>(); val b = LinkedBlockingQueue<ByteArray>()
            return MemPipe(a, b) to MemPipe(b, a)
        }
    }
}

/** Client side of the handshake (the Go clientHandshake), used by tests. */
class TestClient(val name: String = "Test client") {
    val eph = Mdp.generateEphemeral()
    val ephC = Mdp.encodePoint(eph.public as java.security.interfaces.ECPublicKey)
    val nonceC = Mdp.randomBytes(32)
    val sid = Mdp.randomBytes(16)

    fun helloC(): ByteArray = byteArrayOf(Mdp.REC_HELLO_C.toByte()) + JSONObject().put("v", 1)
        .put("eph", Mdp.b64(ephC)).put("nonce", Mdp.b64(nonceC)).put("name", name).toString().toByteArray()

    class Result(val channel: SecureChannel, val th: ByteArray, val hello: JSONObject)

    /** Verifies HELLO_H like a real client (derived ID, signature) and returns the sealed channel. */
    fun finish(helloH: ByteArray, expectedId: String, pipe: RecordPipe): Result {
        check(helloH[0].toInt() == Mdp.REC_HELLO_H)
        val hh = JSONObject(String(helloH, 1, helloH.size - 1))
        val ephH = Mdp.unb64(hh.getString("eph"))
        val nonceH = Mdp.unb64(hh.getString("nonce"))
        val pub = Mdp.unb64(hh.getString("pub"))
        val sig = Mdp.unb64(hh.getString("sig"))
        check(Mdp.deriveId(pub) == expectedId) { "derived id mismatch" }
        val th = Mdp.transcriptHash(ephC, ephH, nonceC, nonceH, pub)
        check(Mdp.verifyRaw(pub, th, sig)) { "bad host signature" }
        val shared = Mdp.ecdh(eph.private, Mdp.decodePoint(ephH))
        val (c2h, h2c) = Mdp.deriveKeys(shared, th)
        return Result(SecureChannel(pipe, c2h, h2c), th, hh)
    }
}

class FakeStore : Store {
    private val m = HashMap<String, String>()
    @Synchronized override fun get(k: String) = m[k]
    @Synchronized override fun put(k: String, v: String?) { if (v == null) m.remove(k) else m[k] = v }
}

class FakeUi : HostUi {
    val logs = java.util.concurrent.CopyOnWriteArrayList<String>()
    @Volatile var autoAnswer: String? = null
    val notices = java.util.concurrent.CopyOnWriteArrayList<String>()
    override fun notice(title: String, text: String) { notices.add("$title: $text") }
    override fun chat(name: String, text: String) { notices.add("chat $name: $text") }
    override fun askUser(name: String, ip: String, answer: (String) -> Unit) { autoAnswer?.let(answer) }
    override fun changed() {}
    override fun log(s: String) { logs.add(s) }
}

class FakeScreen(override val width: Int = 200, override val height: Int = 130) : ScreenSource {
    @Volatile var shade: Byte = 10
    override fun frame(): ScreenFrame {
        val b = ByteBuffer.allocate(width * height * 4)
        for (i in 0 until width * height * 4) b.put(i, shade)
        return ScreenFrame(width, height, width * 4, 4, b)
    }
}

class FakeJpeg : JpegEncoder {
    override fun encode(frame: ScreenFrame, x: Int, y: Int, w: Int, h: Int, quality: Int): ByteArray =
        byteArrayOf(0xFF.toByte(), 0xD8.toByte(), x.toByte(), y.toByte(), w.toByte(), h.toByte(), quality.toByte())
}

class FakeInput : InputSink {
    val events = java.util.concurrent.CopyOnWriteArrayList<String>()
    override fun pointer(x: Float, y: Float, action: String) { events.add("$action:${x.toInt()},${y.toInt()}") }
    override fun scroll(dx: Float, dy: Float) { events.add("scroll:$dx,$dy") }
    override fun text(s: String) { events.add("text:$s") }
    override fun key(name: String) { events.add("key:$name") }
    override fun edit(k: String) { events.add("edit:$k") }
    override fun available() = true
}

object NoRtc : RtcFactory {
    override fun answer(offerSdp: String, ice: List<IceServer>, events: RtcEvents): RtcSession = throw UnsupportedOperationException("no WebRTC in JVM tests")
}
