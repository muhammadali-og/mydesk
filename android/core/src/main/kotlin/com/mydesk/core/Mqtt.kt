package com.mydesk.core

import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import okio.ByteString.Companion.toByteString
import java.io.ByteArrayOutputStream
import java.io.IOException
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.ScheduledExecutorService
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

class MqttMsg(val topic: String, val payload: ByteArray)
class MqttWill(val topic: String, val payload: ByteArray, val retain: Boolean)
class MqttPacket(val type: Int, val flags: Int, val body: ByteArray)

/** MQTT 3.1.1 packet codec (QoS 0 only). */
object MqttCodec {
    const val CONNECT = 1
    const val CONNACK = 2
    const val PUBLISH = 3
    const val SUBSCRIBE = 8
    const val SUBACK = 9
    const val PINGREQ = 12
    const val PINGRESP = 13
    const val DISCONNECT = 14
    const val MAX_PACKET = 1 shl 20

    fun appendStr(o: ByteArrayOutputStream, s: String) {
        val b = s.toByteArray(Charsets.UTF_8)
        o.write(b.size ushr 8); o.write(b.size and 0xff); o.write(b)
    }

    fun encodeRemLen(n0: Int): ByteArray {
        var n = n0
        val o = ByteArrayOutputStream()
        while (true) {
            var d = n % 128
            n /= 128
            if (n > 0) d = d or 0x80
            o.write(d)
            if (n == 0) return o.toByteArray()
        }
    }

    fun packet(header: Int, body: ByteArray): ByteArray = byteArrayOf(header.toByte()) + encodeRemLen(body.size) + body

    fun connect(clientId: String, will: MqttWill?, keepAliveSec: Int): ByteArray {
        val o = ByteArrayOutputStream()
        appendStr(o, "MQTT")
        var flags = 0x02 // clean session
        if (will != null) { flags = flags or 0x04; if (will.retain) flags = flags or 0x20 }
        o.write(4); o.write(flags)
        o.write(keepAliveSec ushr 8); o.write(keepAliveSec and 0xff)
        appendStr(o, clientId)
        if (will != null) {
            appendStr(o, will.topic)
            o.write(will.payload.size ushr 8); o.write(will.payload.size and 0xff)
            o.write(will.payload)
        }
        return packet(CONNECT shl 4, o.toByteArray())
    }

    fun subscribe(pid: Int, topics: List<String>): ByteArray {
        val o = ByteArrayOutputStream()
        o.write(pid ushr 8); o.write(pid and 0xff)
        for (t in topics) { appendStr(o, t); o.write(0) }
        return packet(SUBSCRIBE shl 4 or 0x02, o.toByteArray())
    }

    fun publish(topic: String, payload: ByteArray, retain: Boolean): ByteArray {
        val o = ByteArrayOutputStream()
        appendStr(o, topic)
        o.write(payload)
        return packet(PUBLISH shl 4 or (if (retain) 1 else 0), o.toByteArray())
    }

    /**
     * Parses one packet at the start of [b] from [off]. Returns the packet and the total bytes consumed, or null if
     * incomplete. Throws on malformed/oversized input.
     */
    fun parse(b: ByteArray, off: Int = 0, end: Int = b.size): Pair<MqttPacket, Int>? {
        if (end - off < 2) return null
        var n = 0
        var mult = 1
        var i = off + 1
        while (true) {
            if (i >= end) return null
            val d = b[i].toInt() and 0xff
            n += (d and 0x7f) * mult
            i++
            if (d and 0x80 == 0) break
            mult *= 128
            if (i - off > 4) throw ProtocolException("mqtt: bad length")
        }
        if (n > MAX_PACKET) throw ProtocolException("mqtt: packet too large")
        if (end < i + n) return null
        val h = b[off].toInt() and 0xff
        return MqttPacket(h shr 4, h and 0x0f, b.copyOfRange(i, i + n)) to (i + n - off)
    }

    /** Decodes a PUBLISH body (skipping the packet id for QoS > 0). */
    fun decodePublish(p: MqttPacket): MqttMsg? {
        val body = p.body
        if (body.size < 2) return null
        val tl = ((body[0].toInt() and 0xff) shl 8) or (body[1].toInt() and 0xff)
        if (body.size < 2 + tl) return null
        var off = 2 + tl
        if ((p.flags shr 1) and 0x03 > 0) off += 2
        if (off > body.size) return null
        return MqttMsg(String(body, 2, tl, Charsets.UTF_8), body.copyOfRange(off, body.size))
    }
}

/** Minimal MQTT 3.1.1 client over an OkHttp WebSocket (subprotocol "mqtt"). */
class MqttClient private constructor(val url: String) {
    val messages = LinkedBlockingQueue<MqttMsg>(256)
    private val closed = AtomicBoolean(false)
    @Volatile var error: Throwable? = null
        private set
    private lateinit var ws: WebSocket
    private val connack = CountDownLatch(1)
    @Volatile private var connackCode = -1
    private val subAcks = LinkedBlockingQueue<Int>()
    private val buf = ByteArrayOutputStream()
    private var pid = 0
    private var pinger: ScheduledExecutorService? = null

    val isClosed: Boolean get() = closed.get()

    private val listener = object : WebSocketListener() {
        override fun onMessage(webSocket: WebSocket, bytes: ByteString) {
            try { feed(bytes.toByteArray()) } catch (e: Throwable) { fail(e) }
        }
        override fun onClosing(webSocket: WebSocket, code: Int, reason: String) { fail(IOException("closed: $reason")) }
        override fun onClosed(webSocket: WebSocket, code: Int, reason: String) { fail(IOException("closed: $reason")) }
        override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) { fail(t) }
    }

    @Synchronized private fun feed(data: ByteArray) {
        buf.write(data)
        var all = buf.toByteArray()
        var off = 0
        while (true) {
            val r = MqttCodec.parse(all, off) ?: break
            off += r.second
            dispatch(r.first)
        }
        buf.reset()
        if (off < all.size) buf.write(all, off, all.size - off)
    }

    private fun dispatch(p: MqttPacket) {
        when (p.type) {
            MqttCodec.CONNACK -> { connackCode = if (p.body.size >= 2) p.body[1].toInt() else 255; connack.countDown() }
            MqttCodec.PUBLISH -> MqttCodec.decodePublish(p)?.let { messages.offer(it) } // drop when slow (QoS 0)
            MqttCodec.SUBACK -> if (p.body.size >= 2) subAcks.offer(((p.body[0].toInt() and 0xff) shl 8) or (p.body[1].toInt() and 0xff))
        }
    }

    private fun fail(t: Throwable) {
        if (!closed.compareAndSet(false, true)) return
        error = t
        pinger?.shutdownNow()
        connack.countDown()
        try { ws.cancel() } catch (_: Exception) {}
    }

    private fun send(pkt: ByteArray) {
        if (closed.get() || !ws.send(pkt.toByteString())) throw IOException("mqtt: send failed")
    }

    fun subscribe(vararg topics: String, timeoutMs: Long = 10_000) {
        val id = synchronized(this) { pid = pid % 65535 + 1; pid }
        send(MqttCodec.subscribe(id, topics.toList()))
        val deadline = System.nanoTime() + timeoutMs * 1_000_000
        while (true) {
            val left = deadline - System.nanoTime()
            if (left <= 0) throw IOException("mqtt: subscribe timed out")
            val got = subAcks.poll(left, TimeUnit.NANOSECONDS)
            if (got == id) return
            if (closed.get()) throw IOException("mqtt: closed")
        }
    }

    fun publish(topic: String, payload: ByteArray, retain: Boolean = false) = send(MqttCodec.publish(topic, payload, retain))

    fun close() {
        if (!closed.get()) {
            try { ws.send(MqttCodec.packet(MqttCodec.DISCONNECT shl 4, ByteArray(0)).toByteString()) } catch (_: Exception) {}
        }
        if (closed.compareAndSet(false, true)) {
            error = IOException("closed")
            pinger?.shutdownNow()
            try { ws.close(1000, null) } catch (_: Exception) {}
        }
    }

    companion object {
        val http: OkHttpClient by lazy {
            OkHttpClient.Builder().connectTimeout(15, TimeUnit.SECONDS).readTimeout(0, TimeUnit.SECONDS).build()
        }

        fun randomId(): String = "md-" + Mdp.randomBytes(8).joinToString("") { "%02x".format(it) }

        /** Connects and completes the MQTT handshake (blocking, up to 15 s). */
        fun dial(url: String, will: MqttWill?, keepAliveSec: Int = 30, client: OkHttpClient = http): MqttClient {
            val c = MqttClient(url)
            val req = Request.Builder().url(url).header("Sec-WebSocket-Protocol", "mqtt").build()
            c.ws = client.newWebSocket(req, c.listener)
            try {
                c.send(MqttCodec.connect(randomId(), will, keepAliveSec))
                if (!c.connack.await(15, TimeUnit.SECONDS)) throw IOException("mqtt: connect timed out")
                if (c.connackCode != 0) throw IOException("mqtt: connection refused (${c.connackCode})")
            } catch (e: Exception) {
                c.fail(e)
                throw if (e is IOException) e else IOException(e)
            }
            val ex = Executors.newSingleThreadScheduledExecutor { r -> Thread(r, "mqtt-ping").apply { isDaemon = true } }
            c.pinger = ex
            ex.scheduleWithFixedDelay({
                try { c.send(MqttCodec.packet(MqttCodec.PINGREQ shl 4, ByteArray(0))) } catch (e: Exception) { c.fail(e) }
            }, keepAliveSec / 2L, keepAliveSec / 2L, TimeUnit.SECONDS)
            return c
        }
    }
}
