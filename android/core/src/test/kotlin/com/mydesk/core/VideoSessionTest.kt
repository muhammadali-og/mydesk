package com.mydesk.core

import org.json.JSONObject
import org.junit.jupiter.api.Assertions.*
import org.junit.jupiter.api.Test
import java.util.Collections

class FakeVideo : VideoOut {
    @Volatile var started: List<Int>? = null
    @Volatile var refreshes = 0
    override fun size(scale: Double) = (400 * scale).toInt() to (260 * scale).toInt() // more than the JPEG frames' 200x130
    override fun start(w: Int, h: Int, fps: Int, maxBitrate: Int) { started = listOf(w, h, fps, maxBitrate) }
    override fun refresh() { refreshes++ }
    override fun stop() { started = null }
}

class VideoSessionTest {
    private class Conn(val ch: SecureChannel, val screen: ScreenSource) {
        fun nextJson(t: String, ms: Long = 5000): JSONObject {
            val dl = System.currentTimeMillis() + ms
            while (System.currentTimeMillis() < dl) {
                val (i, d) = try { ch.recv(500) } catch (e: PipeTimeoutException) { continue }
                if (i == Mdp.INNER_JSON) JSONObject(String(d)).takeIf { it.getString("t") == t }?.let { return it }
            }
            fail<Unit>("no $t")
            throw AssertionError()
        }
        /** Records other than JSON (frames) seen within [ms]. */
        fun framesWithin(ms: Long): Int {
            var n = 0
            val dl = System.currentTimeMillis() + ms
            while (System.currentTimeMillis() < dl) {
                val (i, _) = try { ch.recv(100) } catch (e: PipeTimeoutException) { continue }
                if (i == Mdp.INNER_FRAME) n++
            }
            return n
        }
    }

    /** No frame until [ready]: capture waiting for the phone's user to allow it. */
    private class LateScreen : ScreenSource {
        @Volatile var ready = false
        private val real = FakeScreen(200, 130)
        override val width = 200
        override val height = 130
        override fun frame(): ScreenFrame? = if (ready) real.frame() else null
    }

    private fun connect(video: VideoOut, screen: ScreenSource = FakeScreen(200, 130)): Conn {
        val store = FakeStore()
        val ident = SoftwareIdentity.generate()
        val host = MyDeskHost(store, ident, NoRtc, screen, FakeJpeg(), FakeInput(), null, FakeUi()) { "Test Phone" }
        host.setPassword("correct horse 42")
        val (hp, cp) = MemPipe.pair()
        val tc = TestClient("viewer")
        val ai = AuthInfo(true, true, Mdp.unb64(store.get("pass_salt")!!), 210000)
        Thread {
            val (ch, thash, hc) = hostHandshake(hp, ident, host.id, "Test Phone", ai, 5000)
            host.authAndServe(ch, thash, cleanName(hc.name), "9.9.9.9", ai, hp, video)
        }.apply { isDaemon = true; start() }
        cp.write(tc.helloC())
        val res = tc.finish(cp.read(5000), host.id, cp)
        val auth = res.hello.getJSONObject("auth")
        val pwKey = Mdp.pbkdf2("correct horse 42".toByteArray(), Mdp.unb64(auth.getString("salt")), auth.getInt("iter"), 32)
        res.channel.sendJson(JSONObject().put("t", "auth").put("mode", "password").put("proof", Mdp.b64(Mdp.passwordProof(pwKey, res.th))))
        val c = Conn(res.channel, screen)
        c.nextJson("auth_ok")
        return c
    }

    @Test fun screenGoesToTheTrackUntilNovideo() {
        val v = FakeVideo()
        val c = connect(v)
        val hello = c.nextJson("hello")
        assertTrue(hello.optBoolean("video") && hello.optBoolean("touch"))
        assertEquals(listOf(400, 260, 60), listOf(hello.getInt("w"), hello.getInt("h"), hello.getInt("fps")))
        assertEquals(0, c.framesWithin(800), "no JPEG frames while video is on")
        assertEquals(listOf(400, 260, 60), v.started!!.take(3))
        assertTrue(v.started!![3] > 0)

        c.ch.sendJson(JSONObject().put("t", "cfg").put("scale", 0.5).put("fps", 90))
        assertEquals(200, c.nextJson("hello").getInt("w"))
        val before = v.refreshes
        c.ch.sendJson(JSONObject().put("t", "refresh"))
        c.framesWithin(300)
        assertEquals(listOf(200, 130, 60), v.started!!.take(3))
        assertTrue(v.refreshes > before)

        c.ch.sendJson(JSONObject().put("t", "novideo"))
        val jpeg = c.nextJson("hello")
        assertFalse(jpeg.has("video"))
        assertEquals(30, jpeg.getInt("fps"))
        assertNull(v.started)
        assertTrue(c.framesWithin(2000) > 0, "JPEG frames after novideo")
    }

    @Test fun videoHelloWaitsForTheFirstFrame() {
        val screen = LateScreen()
        val c = connect(FakeVideo(), screen)
        assertThrows(AssertionError::class.java) { c.nextJson("hello", 1500) } // the viewer's 5 s watchdog must not start yet
        assertTrue(c.nextJson("status").getString("msg").startsWith("Waiting for someone"))
        screen.ready = true
        assertTrue(c.nextJson("hello").optBoolean("video"))
    }

    @Test fun saysWhyThereIsNoPicture() {
        val screen = LateScreen().apply { ready = true }
        val c = connect(FakeVideo(), screen)
        c.nextJson("hello")
        screen.ready = false // the phone was locked: Android ended the capture
        assertTrue(c.nextJson("status").getString("msg").contains("locked"))
        assertThrows(AssertionError::class.java) { c.nextJson("status", 1000) } // said once
        screen.ready = true
        assertEquals("", c.nextJson("status").getString("msg"))
    }

    @Test fun bitrateFollowsQuality() {
        val lo = Session.maxBitrate(1280, 720, 30, 10)
        val hi = Session.maxBitrate(1280, 720, 30, 95)
        assertTrue(lo in 500_000..600_000, "low $lo")
        assertTrue(hi > lo && hi <= 12_000_000, "high $hi")
    }
}
