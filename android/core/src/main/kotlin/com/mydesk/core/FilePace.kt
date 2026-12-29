package com.mydesk.core

/**
 * A file shares its channel with the taps and the keys. So no more of it is under way than the line
 * carries at once: when the answers begin to take longer than they need to, less is sent.
 * The same as host/fspace.go, which has the test bench. Times are in ms.
 */
internal class FilePace {
    private class Chunk(val at: Long, val size: Int)

    private val sent = ArrayDeque<Chunk>() // not answered yet
    private var window = START
    private var flight = 0
    private var acked = 0L // chunks
    private var base = Long.MAX_VALUE
    private var steady = false // the line's limit was met once: grow slowly from here on
    private var lowered = Long.MIN_VALUE

    /** How much to send at once. */
    val chunk get() = (window / 8).coerceIn(16 shl 10, SessionFiles.CHUNK)
    val full get() = flight > 0 && flight + chunk > window

    fun send(size: Int, now: Long) {
        sent.addLast(Chunk(now, size))
        flight += size
    }

    /** The other side has the first [n] chunks. */
    fun ack(n: Long, now: Long) {
        while (acked < n) {
            val c = sent.removeFirstOrNull() ?: return
            acked++
            flight -= c.size
            val took = now - c.at
            base = minOf(base, took)
            if (took > base + QUEUE_MS) {
                steady = true
                if (c.at > lowered) { // what was sent before the last step down says nothing about it
                    if (window == MIN) base = took // so little can't be what takes long: the way itself has become longer
                    lowered = now
                    window = maxOf(window / 10 * 7, MIN)
                }
            } else {
                window = minOf(window + if (steady) (c.size.toLong() * MIN / window).toInt() else c.size, MAX)
            }
        }
    }

    private companion object {
        const val MIN = 32 shl 10
        const val START = 128 shl 10
        const val MAX = 2 shl 20
        const val QUEUE_MS = 80
    }
}
