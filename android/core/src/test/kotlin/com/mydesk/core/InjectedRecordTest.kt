package com.mydesk.core

import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.Test

/** Anyone can publish to a public broker's topics: records that don't open must not end the connection attempt. */
class InjectedRecordTest {
    private fun pipeOf(onBroker: Boolean, vararg recs: ByteArray) = object : RecordPipe {
        val left = ArrayDeque(recs.toList())
        override val isPublic get() = onBroker
        override fun read(timeoutMs: Long): ByteArray = left.removeFirstOrNull() ?: throw PipeTimeoutException()
        override fun write(rec: ByteArray) {}
        override fun close() {}
    }

    @Test fun signallingSkipsThemAndDirectChannelsDoNot() {
        val key = ByteArray(32) { 7 }
        val good = Mdp.seal(key, 0, Mdp.INNER_JSON, "{}".toByteArray())
        val bad = good.clone().also { it[12] = (it[12].toInt() xor 1).toByte() }
        val late = good.clone().also { it[8] = 9 }
        val (inner, data) = SecureChannel(pipeOf(true, bad, late, byteArrayOf(0x10, 1), good), key, key).recv(1000)
        assertEquals(Mdp.INNER_JSON, inner)
        assertEquals("{}", String(data))
        assertThrows(ProtocolException::class.java) { SecureChannel(pipeOf(false, bad, good), key, key).recv(1000) }
    }
}
