package com.mydesk.core

import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.InetAddress
import java.net.NetworkInterface
import kotlin.math.hypot

/** Viewers' pointer drawings (PROTOCOL_V2 B4a "draw"), in 0..1 screen coordinates, each session's own. */
class DrawBoard(private val clock: () -> Long = { System.nanoTime() / 1_000_000L }) {
    class Line(val color: Int, val alpha: Float, val points: List<FloatArray>)

    private class Stroke(val color: Int, var last: Long) { val points = ArrayList<FloatArray>() }

    private val owners = HashMap<String, ArrayList<Stroke>>() // guarded by this

    private fun prune() {
        val now = clock()
        owners.values.forEach { l -> l.removeAll { now - it.last >= FADE_END_MS } }
        owners.values.removeAll { it.isEmpty() }
    }

    /** Adds [points] to the owner's last stroke, or a new one. Points beyond the limits are dropped. */
    @Synchronized fun add(owner: String, points: List<FloatArray>, color: Int, newStroke: Boolean) {
        prune()
        val strokes = owners.getOrPut(owner) { ArrayList() }
        val room = MAX_POINTS - strokes.sumOf { it.points.size }
        if (room <= 0 || points.isEmpty()) return
        var s = if (newStroke) null else strokes.lastOrNull()
        if (s == null) {
            if (strokes.size >= MAX_STROKES) return
            s = Stroke(color, 0).also { strokes.add(it) }
        }
        s.points.addAll(points.take(room))
        s.last = clock()
    }

    @Synchronized fun clear(owner: String) { owners.remove(owner) }

    /** What is on screen now; the last second of a stroke's life fades it out. */
    @Synchronized fun lines(): List<Line> {
        prune()
        val now = clock()
        return owners.values.flatten().map {
            Line(it.color, ((FADE_END_MS - (now - it.last)) / 1000f).coerceIn(0f, 1f), ArrayList(it.points))
        }
    }

    companion object {
        const val FADE_END_MS = 4000L
        const val MAX_STROKES = 200
        const val MAX_POINTS = 4000
        const val MAX_PER_MESSAGE = 64
    }
}

/** Wheel steps that wait to become a swipe, in pixels of the screen: many small steps are one swipe. Not thread-safe. */
class OwedScroll {
    private var x = 0f
    private var y = 0f

    fun add(dx: Float, dy: Float, w: Float, h: Float) {
        if (!dx.isFinite() || !dy.isFinite()) return
        x = (x + dx * w * NOTCH).coerceIn(-w * MAX, w * MAX)
        y = (y + dy * h * NOTCH).coerceIn(-h * MAX, h * MAX)
    }

    /** Everything owed, or null while it is less than [min]: Android would take so short a swipe for a tap. */
    fun take(min: Float): Pair<Float, Float>? = if (hypot(x, y) < min) null else (x to y).also { clear() }

    fun clear() { x = 0f; y = 0f }

    private companion object {
        const val NOTCH = 0.12f // of the screen, for one step of a wheel
        const val MAX = 0.6f
    }
}

/** Wake-on-LAN. */
object Wake {
    private val MAC = Regex("[0-9A-Fa-f]{2}([:-])(?:[0-9A-Fa-f]{2}\\1){4}[0-9A-Fa-f]{2}")

    fun parseMac(s: String): ByteArray? =
        if (!MAC.matches(s)) null
        else s.split(':', '-').map { it.toInt(16).toByte() }.toByteArray().takeIf { it[0].toInt() and 1 == 0 } // one card, not a group

    fun packet(mac: ByteArray): ByteArray = ByteArray(6 + 16 * 6) { if (it < 6) 0xFF.toByte() else mac[it % 6] }

    /** IPv4 broadcast addresses of the local networks. Mobile data and VPNs have none. */
    fun broadcasts(): List<InetAddress> = try {
        NetworkInterface.getNetworkInterfaces()?.toList().orEmpty()
            .filter { i -> try { i.isUp && !i.isLoopback && !i.isPointToPoint && !CELLULAR.containsMatchIn(i.name) } catch (e: Exception) { false } }
            .flatMap { i -> i.interfaceAddresses.mapNotNull { it.broadcast } }.distinct()
    } catch (e: Exception) { emptyList() }

    private val CELLULAR = Regex("^(rmnet|ccmni|pdp|wwan)")

    /** Wakes [mac] in this device's own networks, for its owner. */
    fun local(mac: String): Boolean = parseMac(mac)?.let { send(it, broadcasts()) } == true

    /** Sends the magic packet for [mac] to port 9 of every [targets]; true if one went out. */
    fun send(mac: ByteArray, targets: List<InetAddress>, port: Int = 9): Boolean {
        val p = packet(mac)
        var sent = false
        DatagramSocket().use { s ->
            s.broadcast = true
            for (a in targets) try { s.send(DatagramPacket(p, p.size, a, port)); sent = true } catch (_: Exception) {}
        }
        return sent
    }
}

/** Adds stereo=1;sprop-stereo=1 to the Opus fmtp line(s): without it libwebrtc's peers treat Opus as mono. */
fun opusStereo(sdp: String): String {
    var out = sdp
    for (m in Regex("a=rtpmap:(\\d+) opus/48000/2", RegexOption.IGNORE_CASE).findAll(sdp)) {
        val pt = m.groupValues[1]
        val fmtp = Regex("a=fmtp:$pt [^\r\n]*").find(out)
        out = when {
            fmtp == null -> out.replace(m.value, "${m.value}\r\na=fmtp:$pt stereo=1;sprop-stereo=1")
            "stereo=1" in fmtp.value -> out
            else -> out.replaceRange(fmtp.range, fmtp.value + ";stereo=1;sprop-stereo=1")
        }
    }
    return out
}
