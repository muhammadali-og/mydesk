package com.mydesk.core

import org.json.JSONObject
import org.junit.jupiter.api.Assertions.*
import org.junit.jupiter.api.Test
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicLong

/** Port of host/signin_test.go. */
class SigninTest {
    private class LockInput(private val inner: FakeInput = FakeInput()) : InputSink by inner {
        val locks = AtomicInteger()
        override fun lock(): Boolean { locks.incrementAndGet(); return true }
        @Volatile var on = true
        override fun available() = on
    }

    private val store = FakeStore()
    private val ui = FakeUi().apply { autoAnswer = "accept" }
    private val input = LockInput()
    private val ident = SoftwareIdentity.generate()
    private val host = MyDeskHost(store, ident, NoRtc, FakeScreen(), FakeJpeg(), input, null, ui) { "Phone" }
    private val ips = AtomicInteger()

    /** One real handshake with what the host offers, then the auth message [msg] builds. */
    private inner class Conn(ip: String, msg: (JSONObject, ByteArray) -> JSONObject) {
        private val pipes = MemPipe.pair()
        val cp = pipes.second
        val auth: JSONObject
        val ch: SecureChannel
        val reply: JSONObject
        val thread: Thread

        init {
            val hp = pipes.first
            val ai = host.authInfo()
            thread = Thread {
                try {
                    val (c, t, hc) = hostHandshake(hp, ident, host.id, "Phone", ai, 5000)
                    host.authAndServe(c, t, hc.name, ip, ai, hp)
                } catch (_: Exception) {}
            }.apply { isDaemon = true; start() }
            val tc = TestClient("Viewer")
            cp.write(tc.helloC())
            val res = tc.finish(cp.read(5000), host.id, cp)
            ch = res.channel
            auth = res.hello.getJSONObject("auth")
            ch.sendJson(msg(auth, res.th).put("t", "auth"))
            reply = next()
        }

        fun next(): JSONObject {
            while (true) {
                val (i, d) = ch.recv(10_000)
                if (i == Mdp.INNER_JSON) return JSONObject(String(d))
            }
        }

        fun waitFor(t: String): JSONObject {
            while (true) { val m = next(); if (m.optString("t") == t) return m }
        }

        val result: String get() = if (reply.getString("t") == "auth_ok") "ok" else reply.getString("reason")

        fun bye() {
            ch.sendJson(JSONObject().put("t", "bye"))
            thread.join(5000)
            assertFalse(thread.isAlive)
        }
    }

    private fun proof(password: String, offer: JSONObject, th: ByteArray): String =
        Mdp.b64(Mdp.passwordProof(Mdp.pbkdf2(password.toByteArray(), Mdp.unb64(offer.getString("salt")), offer.getInt("iter"), 32), th))

    private fun signIn(password: String, code: String = "", ip: String = "1.0.0.${ips.incrementAndGet()}") =
        Conn(ip) { a, th -> JSONObject().put("mode", "password").put("proof", proof(password, a, th)).put("code", code) }

    private fun state() = JSONObject(host.stateJson())

    private fun await(what: String, cond: () -> Boolean) {
        val deadline = System.currentTimeMillis() + 5000
        while (!cond()) {
            assertTrue(System.currentTimeMillis() < deadline, what)
            Thread.sleep(10)
        }
    }

    private fun unbase32(s: String): ByteArray {
        val bits = s.map { "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567".indexOf(it).toString(2).padStart(5, '0') }.joinToString("")
        return ByteArray(bits.length / 8) { bits.substring(it * 8, it * 8 + 8).toInt(2).toByte() }
    }

    @Test fun weakPasswords() {
        for (pw in listOf("password123", "P@ssw0rd2024!", "1234567890", "qwertyuiop", "asdfghjkl;", "aaaaaaaaaaaa", "abababababab",
            "abcdefgh12", "Administrator1", "03001234567", "welcome!!!!", "mydesk12345", "2024!2024!2024", "0987654321", "qwerty12345")) {
            assertTrue(WeakPassword.isWeak(pw), "$pw should be refused")
        }
        for (pw in listOf("correct horse", "goodpassword", "a-new-password", "pcb-test-4471", "first-password-1", "Kettle9Vantrop",
            "my dog ate it", "پاسورڈ میرا اپنا", "𠜎𠜱𠝹𠱓𠱸𠲖𠳏")) {
            assertFalse(WeakPassword.isWeak(pw), "$pw should be fine")
        }
        val e = assertThrows(IllegalArgumentException::class.java) { host.setPassword("password123") }
        assertEquals(WeakPassword.MESSAGE, e.message)
    }

    // RFC 6238 appendix B, SHA-1 (last six of its eight digits).
    @Test fun totpVectorsAndUri() {
        val secret = "12345678901234567890".toByteArray()
        mapOf(59L to "287082", 1111111109L to "081804", 1111111111L to "050471", 1234567890L to "005924", 2000000000L to "279037")
            .forEach { (at, want) -> assertEquals(want, Totp.code(secret, at / Totp.STEP), "t=$at") }
        assertEquals("otpauth://totp/MyDesk:A%20b%2F%C3%A9@x?secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ&issuer=MyDesk", Totp.uri(secret, "A b/é@x"))
        assertTrue(Totp.uri(secret, "é".repeat(20)).startsWith("otpauth://totp/MyDesk:" + "%C3%A9".repeat(8) + "?"))
    }

    @Test fun twoStepSignIn() {
        val clock = AtomicLong(1_800_000_000_000L)
        host.wallClock = { clock.get() }
        val pw = "kettle vantrop 9"
        assertThrows(IllegalArgumentException::class.java) { host.totpBegin() }
        host.setPassword(pw)
        val begun = host.totpBegin()
        val secret = unbase32(begun.getString("secret"))
        fun code() = Totp.code(secret, clock.get() / 1000 / Totp.STEP)
        val wrongSetup = listOf("000000", "111111").first { Totp.match(secret, it, clock.get() / 1000, 0) < 0 }
        assertThrows(IllegalArgumentException::class.java) { host.totpEnable(wrongSetup) }
        val backup = host.totpEnable(code())
        assertEquals(8, backup.size)
        assertTrue(backup.all { Regex("[A-HJKMNP-Z2-9]{5}-[A-HJKMNP-Z2-9]{5}").matches(it) })

        fun attempt(password: String, c: String): String {
            val conn = signIn(password, c)
            assertTrue(conn.auth.getBoolean("totp"), "hello does not announce two-step codes")
            if (conn.result == "ok") conn.bye()
            return conn.result
        }
        assertEquals("wrong_password", attempt(pw, code()), "the setup code used again")
        clock.addAndGet(Totp.STEP * 1000)
        assertEquals("code_required", attempt(pw, ""))
        assertEquals("wrong_password", attempt(pw, "12345"), "wrong code")
        assertEquals("wrong_password", attempt("not the password", code()), "wrong password, right code")
        assertEquals("ok", attempt(pw, code()))
        assertEquals("wrong_password", attempt(pw, code()), "replayed code")
        assertEquals("ok", attempt(pw, backup[0].lowercase()), "backup code")
        assertEquals("wrong_password", attempt(pw, backup[0]), "backup code twice")
        assertEquals(7, state().getJSONObject("totp").getInt("backup_left"))

        // an unreadable secret switches the password off; a new password drops it
        store.put("totp_secret", "not base64!")
        assertFalse(state().getBoolean("password_set"))
        assertFalse(host.authInfo().password)
        host.setPassword(pw)
        assertNull(store.get("totp_secret"))
        assertTrue(host.authInfo().password)
        assertFalse(host.authInfo().totp)
    }

    @Test fun supportCodeWorksOnce() {
        assertNull(host.authInfo().support)
        host.newSupportCode()
        val s = state().getJSONObject("support")
        val code = s.getString("code")
        assertEquals(8, code.length)
        assertTrue(s.getLong("expires_in") > 540)
        fun attempt(c: String) = Conn("2.0.0.1") { a, th ->
            val o = a.optJSONObject("support")
            JSONObject().put("mode", "support").put("proof", if (o == null) "AAAA" else proof(c, o, th))
        }
        assertEquals("wrong_code", attempt("AAAAAAAA").result)
        val ok = attempt(code)
        assertEquals("ok", ok.result)
        assertTrue(ok.reply.getJSONObject("perm").getBoolean("input"))
        assertTrue(ok.reply.has("resume"))
        assertFalse(host.newSupportCode(), "a code was made while a session could read it")
        assertEquals("support", state().getJSONArray("history").getJSONObject(0).getString("mode"))
        await("connect notice") { ui.notices.any { "support code" in it } }
        ok.bye()
        assertEquals("unavailable", attempt(code).result, "the code worked twice")

        // expiry and too many guesses
        var now = 0L
        val c = SupportCode { now }
        c.issue()
        now = SupportCode.TTL_MS
        assertNull(c.offer(), "offered after it expired")
        c.issue()
        repeat(SupportCode.MAX_FAILS) { c.redeem("th".toByteArray(), "wrong".toByteArray()) }
        assertEquals("", c.current().first, "still valid after too many wrong codes")
    }

    @Test fun lockoutNotifiesOnce() {
        host.setPassword("kettle vantrop 9")
        val results = (1..6).map { signIn("not the password", ip = "3.0.0.1").result }
        assertEquals("locked", results.last())
        assertEquals(1, ui.notices.count { it.startsWith("MyDesk: wrong passwords") })
    }

    @Test fun idleEndsAndLocks() {
        val clock = AtomicLong(1)
        host.clock = { clock.get() }
        host.idleTickMs = 20
        host.lockDelayMs = 100
        host.setSessionSettings(5, true)
        assertThrows(IllegalArgumentException::class.java) { host.setSessionSettings(7, null) }
        fun dial() = Conn("4.0.0.${ips.incrementAndGet()}") { _, _ -> JSONObject().put("mode", "interactive") }
        fun send(c: Conn, t: String) = c.ch.sendJson(JSONObject().put("t", t).put("text", "hi"))

        val c = dial()
        clock.addAndGet(4 * 60_000L)
        assertTrue(c.waitFor("status").getString("msg").startsWith("This session ends in a minute"))
        send(c, "chat") // activity
        assertEquals("", c.waitFor("status").getString("msg"))
        send(c, "ack") // the viewer app itself: not activity
        clock.addAndGet(5 * 60_000L)
        assertEquals("nothing happened for 5 minutes", c.waitFor("bye").getString("reason"))
        await("not locked after the idle timeout") { input.locks.get() == 1 }
        assertEquals(0, state().getInt("resuming"), "no way to resume it")

        // the phone's user ends it: they are there, so don't lock
        dial()
        await("session") { state().getJSONArray("sessions").length() == 1 }
        host.disconnect(state().getJSONArray("sessions").getJSONObject(0).getString("sid"))
        await("ended") { state().getJSONArray("sessions").length() == 0 }
        Thread.sleep(300)
        assertEquals(1, input.locks.get())

        // a dropped one locks only after the resume grace
        val d = dial()
        d.cp.write(byteArrayOf(1, 2, 3))
        await("not locked after a dropped session") { input.locks.get() == 2 }
    }

    @Test fun saysWhenItCannotBeControlled() {
        host.setPassword("a-new-password")
        input.on = false
        val c = signIn("a-new-password")
        assertEquals("off", c.waitFor("hello").getString("noinput"))
        val seen = ArrayList<String>()
        repeat(20) { c.ch.sendJson(JSONObject().put("t", "mm").put("x", 0.5).put("y", 0.5)) }
        c.ch.sendJson(JSONObject().put("t", "wake").put("mac", "nonsense")) // answered after all of those
        while (true) { val t = c.next().getString("t"); if (t == "woke") break; seen.add(t) }
        assertEquals(1, seen.count { it == "error" }, "$seen")
        input.on = true
        assertFalse(c.waitFor("hello").has("noinput"))
        c.bye()
    }

    @Test fun endedOnThePhone() {
        host.setPassword("a-new-password")
        host.setSessionSettings(null, true)
        val all = List(2) { signIn("a-new-password") }
        await("two sessions") { state().getJSONArray("sessions").length() == 2 }
        host.endSessions()
        for (c in all) {
            assertEquals("ended on the phone", c.waitFor("bye").getString("reason"))
            c.thread.join(5000)
            assertFalse(c.thread.isAlive)
            assertEquals("resume_failed", Conn("9.9.9.9") { _, _ -> JSONObject().put("mode", "resume").put("ticket", c.reply.getString("resume")) }.result)
        }
        assertEquals(0, input.locks.get(), "whoever ended it is at the phone")
    }
}
