package com.mydesk.core

import org.json.JSONObject
import org.junit.jupiter.api.Assertions.*
import org.junit.jupiter.api.Tag
import org.junit.jupiter.api.Test
import java.util.concurrent.TimeUnit

/**
 * Live interop test against the real public MQTT brokers (needs internet). Skip offline with
 * `gradlew :core:test -PskipLive`, or by excluding tag "live".
 */
@Tag("live")
class LiveBrokerTest {
    @Test fun presenceAndHelloThroughPublicBrokers() {
        val ui = FakeUi()
        val host = MyDeskHost(FakeStore(), SoftwareIdentity.generate(), NoRtc, FakeScreen(), FakeJpeg(), FakeInput(), null, ui) { "Live Test" }
        val id = host.id
        host.start()
        try {
            // wait for at least one broker to report the host online
            var on = 0
            val dl = System.currentTimeMillis() + 30_000
            while (System.currentTimeMillis() < dl) {
                on = JSONObject(host.stateJson()).getJSONObject("p2p").getInt("brokers")
                if (on > 0) break
                Thread.sleep(250)
            }
            assertTrue(on > 0, "host did not connect to any public broker: ${ui.logs} ${JSONObject(host.stateJson()).getJSONObject("server")}")

            var verified = 0
            val tried = ArrayList<String>()
            for (url in DEFAULT_BROKERS) {
                val c = try { MqttClient.dial(url, null) } catch (e: Exception) { tried.add("$url: ${e.message}"); continue }
                try {
                    val replyTopic = "mydesk/v1/c/" + Mdp.randomBytes(16).hex()
                    c.subscribe("mydesk/v1/p/$id", replyTopic)
                    // retained presence "1" must be delivered on subscribe
                    val pres = c.messages.poll(10, TimeUnit.SECONDS)
                    if (pres == null) { tried.add("$url: the host isn't there (yet)"); continue } // one is enough, for the app too
                    assertEquals("mydesk/v1/p/$id", pres.topic)
                    assertEquals("1", String(pres.payload))
                    // knock: sid || replyLen || replyTopic || HELLO_C
                    val tc = TestClient("Live client")
                    val env = tc.sid + byteArrayOf(replyTopic.length.toByte()) + replyTopic.toByteArray() + tc.helloC()
                    c.publish("mydesk/v1/h/$id", env)
                    val reply = c.messages.poll(15, TimeUnit.SECONDS)
                    assertNotNull(reply, "no HELLO_H via $url")
                    assertEquals(replyTopic, reply!!.topic)
                    assertArrayEquals(tc.sid, reply.payload.copyOf(16))
                    val res = tc.finish(reply.payload.copyOfRange(16, reply.payload.size), id, MemPipe.pair().first)
                    assertEquals("Live Test", res.hello.getString("name"))
                    verified++
                } finally { c.close() }
            }
            assertTrue(verified > 0, "no broker completed the HELLO exchange: $tried")
        } finally {
            host.stop()
        }
    }
}
