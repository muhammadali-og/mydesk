package com.mydesk.core

import org.json.JSONArray
import org.json.JSONObject
import org.junit.jupiter.api.Assertions.*
import org.junit.jupiter.api.Test
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.atomic.AtomicInteger

/** Host UI that answers Accept prompts by calling MyDeskHost.respond(rid, action, trust_days) like the bridge. */
private class TrustUi : HostUi {
    lateinit var host: MyDeskHost
    val asks = AtomicInteger()
    val deviceIds = CopyOnWriteArrayList<String>()
    val logs = CopyOnWriteArrayList<String>()
    /** Called with (rid, device_id) of the pending request. */
    @Volatile var onAsk: (String, String) -> Unit = { rid, _ -> host.respond(rid, "accept", 0) }

    override fun askUser(name: String, ip: String, answer: (String) -> Unit) {
        asks.incrementAndGet()
        val p = JSONObject(host.stateJson()).getJSONArray("pending").getJSONObject(0)
        deviceIds.add(p.getString("device_id"))
        onAsk(p.getString("rid"), p.getString("device_id"))
    }
    override fun changed() {}
    override fun log(s: String) { logs.add(s) }
}

/** Simulates a password change completing right after an auth snapshotted the hash (L3 race). */
private class RacingStore : Store {
    private val inner = FakeStore()
    @Volatile var changeAfterNextHashRead = false
    override fun get(k: String): String? {
        val v = inner.get(k)
        if (k == "pass_hash" && changeAfterNextHashRead) {
            changeAfterNextHashRead = false
            inner.put("pass_hash", Mdp.b64(Mdp.randomBytes(32)))
        }
        return v
    }
    override fun put(k: String, v: String?) = inner.put(k, v)
}

private class Harness(val store: Store = FakeStore()) {
    val ui = TrustUi()
    val ident = SoftwareIdentity.generate()
    val host = MyDeskHost(store, ident, NoRtc, FakeScreen(), FakeJpeg(), FakeInput(), null, ui) { "Phone" }
    init { ui.host = host }

    fun connect(name: String = "Viewer", ip: String = "7.7.7.7") = Conn(this, name, ip)

    fun state(): JSONObject = JSONObject(host.stateJson())
    fun sessions(): JSONArray = state().getJSONArray("sessions")
    fun trusted(): JSONArray = state().getJSONArray("trusted")
}

private class Conn(h: Harness, name: String, ip: String) {
    private val pipes = MemPipe.pair()
    private val cp = pipes.second
    val thread: Thread
    val ch: SecureChannel
    val th: ByteArray
    val hello: JSONObject

    init {
        val hp = pipes.first
        val ai = h.host.authInfo()
        thread = Thread {
            try {
                val (c, t, hc) = hostHandshake(hp, h.ident, h.host.id, "Phone", ai, 5000)
                h.host.authAndServe(c, t, cleanName(hc.name), ip, ai, hp)
            } catch (_: Exception) {}
        }.apply { isDaemon = true; start() }
        val tc = TestClient(name)
        cp.write(tc.helloC())
        val res = tc.finish(cp.read(5000), h.host.id, cp)
        ch = res.channel; th = res.th; hello = res.hello
    }

    val auth: JSONObject get() = hello.getJSONObject("auth")

    fun proof(k: TestDeviceKey, o: JSONObject = JSONObject()): JSONObject = o.put("dpub", k.dpub).put("dsig", k.dsig(th))

    /** Sends an auth message and returns the reply (auth_ok / auth_fail). */
    fun auth(o: JSONObject): JSONObject { ch.sendJson(o.put("t", "auth")); return next() }

    fun next(timeoutMs: Long = 10_000): JSONObject {
        val deadline = System.currentTimeMillis() + timeoutMs
        while (true) {
            val left = deadline - System.currentTimeMillis()
            check(left > 0) { "timed out" }
            val (i, d) = ch.recv(left)
            if (i == Mdp.INNER_JSON) return JSONObject(String(d))
        }
    }

    fun waitFor(t: String): JSONObject {
        while (true) { val m = next(); if (m.optString("t") == t) return m }
    }

    fun bye() {
        try { ch.sendJson(JSONObject().put("t", "bye")) } catch (_: Exception) {}
        thread.join(5000)
        assertFalse(thread.isAlive)
    }
}

private fun nowS() = System.currentTimeMillis() / 1000
private fun assertAbout(expected: Long, actual: Long) = assertTrue(Math.abs(expected - actual) <= 5, "expected ~$expected, got $actual")
private fun interactive() = JSONObject().put("mode", "interactive")
private fun device() = JSONObject().put("mode", "device")

class TrustProtocolTest {
    private val pw = "correct horse 42"

    private fun passwordAuth(c: Conn, password: String = pw): JSONObject {
        val salt = Mdp.unb64(c.auth.getString("salt"))
        val key = Mdp.pbkdf2(password.toByteArray(), salt, c.auth.getInt("iter"), 32)
        return JSONObject().put("mode", "password").put("proof", Mdp.b64(Mdp.passwordProof(key, c.th)))
    }

    @Test fun helloAdvertisesDeviceAndRememberSetting() {
        val h = Harness()
        val st = h.state().getJSONObject("trust")
        assertTrue(st.getBoolean("enabled")); assertFalse(st.getBoolean("remember")); assertEquals(30, st.getInt("remember_days"))
        assertEquals(0, h.trusted().length())
        val c = h.connect()
        assertTrue(c.auth.getBoolean("device"))
        assertFalse(c.auth.getBoolean("remember"))
        h.host.setTrustSettings(enabled = false, remember = true, rememberDays = 90)
        val c2 = h.connect()
        assertTrue(c2.auth.getBoolean("device")) // advertised even with trusted devices switched off
        assertFalse(c2.auth.getBoolean("remember")) // nothing can be remembered while trust is off
        h.host.setTrustSettings(enabled = true, remember = null, rememberDays = null)
        assertTrue(h.connect().auth.getBoolean("remember"))
        val st2 = h.state().getJSONObject("trust")
        assertTrue(st2.getBoolean("remember")); assertEquals(90, st2.getInt("remember_days"))
        assertThrows(IllegalArgumentException::class.java) { h.host.setTrustSettings(null, null, 14) }
    }

    @Test fun acceptWithTrustThenDeviceAuthWithoutPrompt() {
        val h = Harness()
        h.ui.onAsk = { rid, _ -> assertNull(h.host.respond(rid, "accept", 30)) }
        val k = TestDeviceKey()
        val expectedId = Mdp.deriveId(k.spki)

        val c1 = h.connect("Ali's phone")
        val ok1 = c1.auth(c1.proof(k, interactive()))
        assertEquals("auth_ok", ok1.getString("t"))
        assertAbout(nowS() + 30 * 86_400L, ok1.getJSONObject("trusted").getLong("until"))
        assertEquals(listOf(expectedId), h.ui.deviceIds.toList())
        val s1 = h.sessions().getJSONObject(0)
        assertEquals(expectedId, s1.getString("device_id"))
        assertEquals(ok1.getJSONObject("trusted").getLong("until"), s1.getLong("trusted_until"))
        val t = h.trusted().getJSONObject(0)
        assertEquals(TrustStore.keyOf(k.spki), t.getString("key"))
        assertEquals(expectedId, t.getString("id")); assertEquals("Ali's phone", t.getString("name"))
        assertEquals("interactive", t.getString("via")); assertTrue(t.getJSONObject("perm").getBoolean("input"))
        c1.bye()

        // later: the trusted device has a new name and gets in with no prompt
        val c2 = h.connect("Ali's new phone")
        val ok2 = c2.auth(c2.proof(k, device()))
        assertEquals("auth_ok", ok2.getString("t"))
        assertTrue(ok2.getJSONObject("perm").getBoolean("input"))
        assertEquals(ok1.getJSONObject("trusted").getLong("until"), ok2.getJSONObject("trusted").getLong("until"))
        assertEquals(1, h.ui.asks.get())
        val s2 = h.sessions().getJSONObject(0)
        assertEquals("Ali's new phone", s2.getString("name"))
        assertEquals("Ali's new phone", h.trusted().getJSONObject(0).getString("name"))
        assertEquals(expectedId, s2.getString("device_id"))
        assertTrue(s2.has("trusted_until"))
        assertEquals("trusted", h.state().getJSONArray("history").getJSONObject(0).getString("mode"))
        c2.bye()
    }

    @Test fun acceptWithoutTrustOrWithoutProofStoresNothing() {
        val h = Harness()
        val k = TestDeviceKey()
        h.ui.onAsk = { rid, _ -> assertNull(h.host.respond(rid, "accept", 0)) }
        val c1 = h.connect()
        val ok = c1.auth(c1.proof(k, interactive()))
        assertFalse(ok.has("trusted"))
        assertEquals(Mdp.deriveId(k.spki), h.sessions().getJSONObject(0).getString("device_id"))
        assertFalse(h.sessions().getJSONObject(0).has("trusted_until"))
        c1.bye()
        // trust_days is ignored when the viewer proved no device key
        h.ui.onAsk = { rid, devId -> assertEquals("", devId); assertNull(h.host.respond(rid, "accept", 7)) }
        val c2 = h.connect()
        assertFalse(c2.auth(interactive()).has("trusted"))
        assertEquals("", h.sessions().getJSONObject(0).getString("device_id"))
        c2.bye()
        assertEquals(0, h.trusted().length())
    }

    @Test fun viewOnlyAcceptAndStoredPermsIntersectedWithHostLimits() {
        val h = Harness()
        h.ui.onAsk = { rid, _ -> assertNull(h.host.respond(rid, "view", 7)) }
        val k = TestDeviceKey()
        val c1 = h.connect()
        c1.auth(c1.proof(k, interactive()))
        assertFalse(h.trusted().getJSONObject(0).getJSONObject("perm").getBoolean("input"))
        c1.bye()
        val c2 = h.connect()
        val p = c2.auth(c2.proof(k, device())).getJSONObject("perm")
        assertFalse(p.getBoolean("input")); assertFalse(p.getBoolean("clipboard"))
        c2.bye()

        // an entry allowing files (Android never grants files) is cut down to the host limits
        val k2 = TestDeviceKey()
        h.host.trust.grant(DeviceIdentity(k2.spki, Mdp.deriveId(k2.spki)), "Laptop", Perm(input = true, clipboard = true, files = true), 7, "session")
        val c3 = h.connect()
        val p3 = c3.auth(c3.proof(k2, device())).getJSONObject("perm")
        assertTrue(p3.getBoolean("input")); assertTrue(p3.getBoolean("clipboard")); assertFalse(p3.getBoolean("files"))
        c3.bye()
    }

    @Test fun notTrustedCases() {
        val h = Harness()
        val k = TestDeviceKey()
        // expired on load (wall clock)
        h.store.put(TrustStore.STORE_KEY, JSONArray().put(JSONObject().put("pub", k.dpub).put("id", "1234567890").put("name", "Old")
            .put("perm", Perm.FULL.toJson()).put("added", 1).put("until", nowS() - 10).put("last_used", 1).put("via", "interactive")).toString())
        fun deviceAuth(key: TestDeviceKey = k): String { val c = h.connect(); val r = c.auth(c.proof(key, device())); if (r.getString("t") == "auth_ok") c.bye(); return r.optString("reason", "ok") }

        assertEquals("not_trusted", deviceAuth())
        assertEquals(0, h.trusted().length())
        // unknown key
        assertEquals("not_trusted", deviceAuth(TestDeviceKey()))
        // trusted, then trust switched off (list kept), then back on
        h.host.trust.grant(DeviceIdentity(k.spki, Mdp.deriveId(k.spki)), "Phone A", Perm.FULL, 1, "session")
        assertEquals("ok", deviceAuth())
        h.host.setTrustSettings(enabled = false, remember = null, rememberDays = null)
        assertEquals("not_trusted", deviceAuth())
        assertEquals(1, h.trusted().length())
        h.host.setTrustSettings(enabled = true, remember = null, rememberDays = null)
        assertEquals("ok", deviceAuth())
        // revoked
        assertTrue(h.host.untrust(TrustStore.keyOf(k.spki)))
        assertFalse(h.host.untrust(TrustStore.keyOf(k.spki)))
        assertFalse(h.host.untrust("not-a-key"))
        assertEquals("not_trusted", deviceAuth())
        // not a password-lockout strike: the same address can still sign in with the password
        h.host.setPassword(pw)
        repeat(6) { assertEquals("not_trusted", deviceAuth()) }
        val c = h.connect()
        assertEquals("auth_ok", c.auth(passwordAuth(c)).getString("t"))
        c.bye()
        // logged at most once per minute per address
        assertEquals(1, h.ui.logs.count { it.contains("REFUSED") })
    }

    @Test fun badDeviceCases() {
        val h = Harness()
        h.host.setPassword(pw)
        val k = TestDeviceKey()
        fun reason(build: (Conn) -> JSONObject): String { val c = h.connect(); val r = c.auth(build(c)); return r.optString("reason", r.getString("t")) }

        assertEquals("bad_device", reason { device() }) // no proof at all
        assertEquals("bad_device", reason { device().put("dpub", k.dpub) }) // dsig missing
        assertEquals("bad_device", reason { device().put("dpub", k.dpub).put("dsig", k.dsig(Mdp.randomBytes(32))) }) // other TH
        assertEquals("bad_device", reason { device().put("dpub", "!!!").put("dsig", k.dsig(it.th)) })
        assertEquals("bad_device", reason { device().put("dpub", k.dpub).put("dsig", 42) })
        val p384 = TestDeviceKey("secp384r1")
        assertEquals("bad_device", reason { device().put("dpub", p384.dpub).put("dsig", p384.dsig(it.th)) })
        // checked before the password: a correct password with an invalid proof is still refused
        assertEquals("bad_device", reason { passwordAuth(it).put("dpub", k.dpub).put("dsig", k.dsig(Mdp.randomBytes(32))) })
        assertEquals("bad_device", reason { interactive().put("dpub", TestDeviceKey().dpub).put("dsig", k.dsig(it.th)) })
        assertEquals(0, h.ui.asks.get())
        assertEquals(0, h.sessions().length())
        assertEquals("[]", JSONObject(h.host.stateJson()).getJSONArray("history").toString())
    }

    @Test fun rememberOffThenOnAndPasswordChangeRemovesIt() {
        val h = Harness()
        h.host.setPassword(pw)
        val k = TestDeviceKey()

        // remember setting off (default): ignored
        val c1 = h.connect()
        val ok1 = c1.auth(c1.proof(k, passwordAuth(c1)).put("remember", true))
        assertEquals("auth_ok", ok1.getString("t"))
        assertFalse(ok1.has("trusted"))
        assertEquals(Mdp.deriveId(k.spki), h.sessions().getJSONObject(0).getString("device_id"))
        c1.bye()
        assertEquals(0, h.trusted().length())

        h.host.setTrustSettings(enabled = null, remember = true, rememberDays = 7)
        // remember without a device proof does nothing
        val c0 = h.connect()
        assertFalse(c0.auth(passwordAuth(c0).put("remember", true)).has("trusted"))
        c0.bye()
        // password + proof without remember does nothing
        val c2 = h.connect()
        assertFalse(c2.auth(c2.proof(k, passwordAuth(c2))).has("trusted"))
        c2.bye()
        assertEquals(0, h.trusted().length())

        val c3 = h.connect("Ali's laptop")
        val ok3 = c3.auth(c3.proof(k, passwordAuth(c3)).put("remember", true))
        assertAbout(nowS() + 7 * 86_400L, ok3.getJSONObject("trusted").getLong("until"))
        val t = h.trusted().getJSONObject(0)
        assertEquals("password", t.getString("via")); assertEquals("Ali's laptop", t.getString("name"))
        c3.bye()

        // the remembered device connects without the password; then the password changes during its session
        val c4 = h.connect()
        assertEquals("auth_ok", c4.auth(c4.proof(k, device())).getString("t"))
        val sid = h.sessions().getJSONObject(0).getString("sid")
        h.host.setPassword("another password 1")
        assertEquals(-1L, c4.waitFor("trusted").getLong("until"))
        assertEquals(0, h.trusted().length())
        assertEquals(sid, h.sessions().getJSONObject(0).getString("sid")) // still connected
        assertFalse(h.sessions().getJSONObject(0).has("trusted_until"))
        c4.bye()
        val c5 = h.connect()
        assertEquals("not_trusted", c5.auth(c5.proof(k, device())).getString("reason"))

        // remember_days 0 = no expiry
        h.host.setTrustSettings(null, null, 0)
        val c6 = h.connect()
        assertEquals(0L, c6.auth(c6.proof(k, passwordAuth(c6, "another password 1")).put("remember", true)).getJSONObject("trusted").getLong("until"))
        c6.bye()
        // only via:"password" entries go on a password change
        val k2 = TestDeviceKey()
        h.host.trust.grant(DeviceIdentity(k2.spki, "1234567890"), "Kept", Perm.FULL, 30, "interactive")
        h.host.clearPassword()
        assertEquals(listOf("Kept"), (0 until h.trusted().length()).map { h.trusted().getJSONObject(it).getString("name") })
    }

    @Test fun trustSessionGrantAndRemovalMessages() {
        val h = Harness()
        h.host.setPassword(pw)
        val k = TestDeviceKey()
        val c = h.connect("Tablet")
        c.auth(c.proof(k, passwordAuth(c)))
        val sid = h.sessions().getJSONObject(0).getString("sid")
        assertFalse(h.sessions().getJSONObject(0).has("trusted_until"))
        assertEquals("invalid trust duration", h.host.trustSession(sid, 0))
        assertEquals("invalid trust duration", h.host.trustSession(sid, 14))
        assertEquals("no such session", h.host.trustSession("nope", 7))

        // stored permissions = the session's current ones
        assertTrue(h.host.setPerm(sid, Perm(input = false, clipboard = true)))
        assertNull(h.host.trustSession(sid, 7))
        val until = c.waitFor("trusted").getLong("until")
        assertAbout(nowS() + 7 * 86_400L, until)
        assertEquals(until, h.sessions().getJSONObject(0).getLong("trusted_until"))
        val t = h.trusted().getJSONObject(0)
        assertEquals("password", t.getString("via")) // a password sign-in's card trust goes with the password (M2)
        assertEquals("Tablet", t.getString("name"))
        assertFalse(t.getJSONObject("perm").getBoolean("input")); assertTrue(t.getJSONObject("perm").getBoolean("clipboard"))

        // forever, replacing the entry
        assertNull(h.host.trustSession(sid, -1))
        assertEquals(0L, c.waitFor("trusted").getLong("until"))
        assertEquals(1, h.trusted().length())

        // removal tells the device but does not disconnect it
        assertTrue(h.host.untrust(t.getString("key")))
        assertEquals(-1L, c.waitFor("trusted").getLong("until"))
        assertEquals(sid, h.sessions().getJSONObject(0).getString("sid"))
        assertNull(h.host.trustSession(sid, 1))
        c.waitFor("trusted")
        h.host.clearTrusted()
        assertEquals(-1L, c.waitFor("trusted").getLong("until"))
        assertEquals(1, h.sessions().length())
        c.bye()

        // a session without a verified device key can't be trusted
        val c2 = h.connect()
        c2.auth(passwordAuth(c2))
        assertNotNull(h.host.trustSession(h.sessions().getJSONObject(0).getString("sid"), 7))
        c2.bye()
    }

    @Test fun resumeKeepsDeviceIdentityAndTrust() {
        val h = Harness()
        val k = TestDeviceKey()
        h.host.trust.grant(DeviceIdentity(k.spki, Mdp.deriveId(k.spki)), "Ali's phone", Perm.FULL, 30, "interactive")
        val c1 = h.connect("Ali's phone")
        val ok1 = c1.auth(c1.proof(k, device()))
        val ticket = ok1.getString("resume")
        assertTrue(c1.auth.getBoolean("resume"))

        val c2 = h.connect("new hello name")
        val ok2 = c2.auth(JSONObject().put("mode", "resume").put("ticket", ticket))
        assertEquals("auth_ok", ok2.getString("t"))
        assertEquals(ok1.getJSONObject("trusted").getLong("until"), ok2.getJSONObject("trusted").getLong("until"))
        c1.thread.join(5000) // superseded
        val s = h.sessions()
        assertEquals(1, s.length())
        val s0 = s.getJSONObject(0)
        assertTrue(s0.getBoolean("resumed"))
        assertEquals("Ali's phone", s0.getString("name"))
        assertEquals(Mdp.deriveId(k.spki), s0.getString("device_id"))
        assertTrue(s0.has("trusted_until"))
        // "Trust this device" / removal keep working after the resume
        assertNull(h.host.trustSession(s0.getString("sid"), 90))
        assertAbout(nowS() + 90 * 86_400L, c2.waitFor("trusted").getLong("until"))
        assertTrue(h.host.untrust(TrustStore.keyOf(k.spki)))
        assertEquals(-1L, c2.waitFor("trusted").getLong("until"))
        c2.bye()
    }

    @Test fun switchedOffIsFullyOff() {
        val h = Harness()
        h.host.setPassword(pw)
        val k = TestDeviceKey()
        val e = h.host.trust.grant(DeviceIdentity(k.spki, Mdp.deriveId(k.spki)), "Phone A", Perm.FULL, 30, "interactive")
        val c1 = h.connect()
        assertEquals(e.until, c1.auth(c1.proof(k, device())).getJSONObject("trusted").getLong("until"))
        val sid1 = h.sessions().getJSONObject(0).getString("sid")
        // a second session whose device is not trusted: it must never be pushed anything it wasn't granted
        val k2 = TestDeviceKey()
        val c2 = h.connect()
        assertFalse(c2.auth(c2.proof(k2, passwordAuth(c2))).has("trusted"))
        val sid2 = (0 until 2).map { h.sessions().getJSONObject(it).getString("sid") }.first { it != sid1 }
        fun sess(sid: String) = (0 until h.sessions().length()).map { h.sessions().getJSONObject(it) }.first { it.getString("sid") == sid }

        // off: the trusted session is told -1, shows as not trusted, the list is kept
        h.host.setTrustSettings(enabled = false, remember = null, rememberDays = null)
        assertEquals(-1L, c1.waitFor("trusted").getLong("until"))
        assertFalse(sess(sid1).has("trusted_until"))
        assertEquals(sid1, sess(sid1).getString("sid")) // not disconnected
        assertEquals(1, h.trusted().length())
        // granting is refused while off
        assertEquals(MyDeskHost.TRUST_OFF_MSG, h.host.trustSession(sid2, 7))
        assertEquals("Trusted devices are switched off in Settings", h.host.trustSession(sid1, 7))
        assertEquals(1, h.trusted().length())
        // flipping off again pushes nothing new; on again restores the stored until
        h.host.setTrustSettings(enabled = false, remember = null, rememberDays = null)
        h.host.setTrustSettings(enabled = true, remember = null, rememberDays = null)
        assertEquals(e.until, c1.waitFor("trusted").getLong("until")) // not a duplicate -1
        assertEquals(e.until, sess(sid1).getLong("trusted_until"))

        // removal stays allowed while off; nothing is pushed since the session was already told -1
        h.host.setTrustSettings(enabled = false, remember = null, rememberDays = null)
        assertEquals(-1L, c1.waitFor("trusted").getLong("until"))
        assertTrue(h.host.untrust(e.key))
        h.host.clearTrusted()
        h.host.setTrustSettings(enabled = true, remember = null, rememberDays = null) // still -1: no push
        assertNull(h.host.trustSession(sid1, 1))
        assertAbout(nowS() + 86_400L, c1.waitFor("trusted").getLong("until")) // the next push is the new grant
        // the untrusted session got nothing until it was trusted itself
        assertNull(h.host.trustSession(sid2, -1))
        assertEquals(0L, c2.waitFor("trusted").getLong("until"))
        c1.bye(); c2.bye()

        // Accept dialog: trust is refused while off and the request stays pending
        h.host.setTrustSettings(enabled = false, remember = null, rememberDays = null)
        val errors = CopyOnWriteArrayList<String?>()
        h.ui.onAsk = { rid, _ ->
            errors.add(h.host.respond(rid, "accept", 7))
            errors.add(h.host.respond(rid, "accept", 0))
        }
        val k3 = TestDeviceKey()
        val c3 = h.connect()
        val ok3 = c3.auth(c3.proof(k3, interactive()))
        assertEquals("auth_ok", ok3.getString("t"))
        assertFalse(ok3.has("trusted"))
        assertEquals(listOf(MyDeskHost.TRUST_OFF_MSG, null), errors.toList())
        assertTrue((0 until h.trusted().length()).none { h.trusted().getJSONObject(it).getString("key") == TrustStore.keyOf(k3.spki) })
        c3.bye()
    }

    // ---------------------------------------------------------------- security review regressions

    private fun Harness.sid0() = sessions().getJSONObject(0).getString("sid")
    private fun Harness.vias() = (0 until trusted().length()).map { trusted().getJSONObject(it).getString("via") }
    private fun Harness.trustDirect(k: TestDeviceKey, via: String, id: String = "1234567890") =
        host.trust.grant(DeviceIdentity(k.spki, id), "Direct", Perm.FULL, 30, via)
    private fun Conn.resume(ticket: String) = auth(JSONObject().put("mode", "resume").put("ticket", ticket))

    /** M2: an intruder with a leaked password can't use "Trust this device" to outlive a password change. */
    @Test fun cardTrustOfPasswordSessionIsViaPasswordAndDiesWithIt() {
        val h = Harness()
        h.host.setPassword(pw)
        val k = TestDeviceKey()
        val c = h.connect("Intruder")
        c.auth(c.proof(k, passwordAuth(c)))
        val sid = h.sid0()
        assertNull(h.host.trustSession(sid, -1))
        assertEquals(listOf("password"), h.vias())
        h.host.setPassword("brand new password")
        assertEquals(0, h.trusted().length())
        // still connected, but a session from the old password can no longer mint trust
        assertEquals(TrustStore.STALE_MSG, h.host.trustSession(sid, 7))
        assertEquals(0, h.trusted().length())
        c.bye()
    }

    /** M2: device sign-ins of a via-"password" entry and resumes keep the password lineage; others store "session". */
    @Test fun cardTrustFollowsLineageAcrossDeviceSignInAndResume() {
        val h = Harness()
        h.host.setPassword(pw)
        h.host.setTrustSettings(enabled = null, remember = true, rememberDays = 30)
        val k = TestDeviceKey()
        val c1 = h.connect()
        assertTrue(c1.auth(c1.proof(k, passwordAuth(c1)).put("remember", true)).has("trusted"))
        c1.bye()
        // device sign-in of the remembered entry, then "Trust this device" for longer: stays via password
        val c2 = h.connect()
        val ticket = c2.auth(c2.proof(k, device())).getString("resume")
        assertNull(h.host.trustSession(h.sid0(), 90))
        assertEquals(listOf("password"), h.vias())
        // a resume of it too
        val c3 = h.connect()
        assertEquals("auth_ok", c3.resume(ticket).getString("t"))
        c2.thread.join(5000)
        assertNull(h.host.trustSession(h.sid0(), 7))
        assertEquals(listOf("password"), h.vias())
        c3.bye()

        // a device trusted by the host user (via interactive) signs in: card trust stores "session"
        val k2 = TestDeviceKey()
        h.trustDirect(k2, "interactive")
        val c4 = h.connect()
        c4.auth(c4.proof(k2, device()))
        assertNull(h.host.trustSession(h.sid0(), 7))
        assertEquals("session", h.host.trust.lookup(k2.spki)!!.via)
        c4.bye()

        // re-trusting an entry stored via "password" from an Accept-dialog session keeps "password"
        val k3 = TestDeviceKey()
        h.trustDirect(k3, "password")
        h.ui.onAsk = { rid, _ -> assertNull(h.host.respond(rid, "accept", 0)) }
        val c5 = h.connect()
        c5.auth(c5.proof(k3, interactive()))
        assertNull(h.host.trustSession(h.sid0(), 7))
        assertEquals("password", h.host.trust.lookup(k3.spki)!!.via)
        c5.bye()
    }

    /** M3: host-user Disconnect of a trusted device also removes its trust; a viewer bye does not. */
    @Test fun hostDisconnectKeepsTrustUnlessAsked() {
        val h = Harness()
        val k = TestDeviceKey()
        h.trustDirect(k, "interactive")
        val c0 = h.connect()
        c0.auth(c0.proof(k, device()))
        assertEquals(MyDeskHost.Disconnect.DISCONNECTED, h.host.disconnect(h.sid0())) // plain: the trust stays
        c0.waitFor("bye")
        c0.thread.join(5000)
        assertNotNull(h.host.trust.lookup(k.spki))

        val c1 = h.connect()
        c1.auth(c1.proof(k, device()))
        assertEquals(MyDeskHost.Disconnect.UNTRUSTED, h.host.disconnect(h.sid0(), untrust = true))
        assertEquals(-1L, c1.waitFor("trusted").getLong("until")) // told before the bye
        c1.waitFor("bye")
        c1.thread.join(5000)
        assertEquals(0, h.trusted().length())
        assertTrue(h.ui.logs.any { it.contains("trust removed on disconnect") })
        val c2 = h.connect()
        assertEquals("not_trusted", c2.auth(c2.proof(k, device())).getString("reason"))

        // a session whose device isn't trusted: plain disconnect
        h.ui.onAsk = { rid, _ -> assertNull(h.host.respond(rid, "accept", 0)) }
        val c3 = h.connect()
        c3.auth(c3.proof(k, interactive()))
        assertEquals(MyDeskHost.Disconnect.DISCONNECTED, h.host.disconnect(h.sid0()))
        c3.thread.join(5000)
        assertEquals(MyDeskHost.Disconnect.NO_SESSION, h.host.disconnect("nope"))

        // any via: a password sign-in whose device was remembered via the password
        h.host.setPassword(pw)
        h.trustDirect(k, "password")
        val c4 = h.connect()
        c4.auth(c4.proof(k, passwordAuth(c4)))
        assertEquals(MyDeskHost.Disconnect.UNTRUSTED, h.host.disconnect(h.sid0(), untrust = true))
        c4.thread.join(5000)
        assertNull(h.host.trust.lookup(k.spki))

        // a viewer bye keeps the trust
        h.trustDirect(k, "interactive")
        val c5 = h.connect()
        c5.auth(c5.proof(k, device()))
        c5.bye()
        assertNotNull(h.host.trust.lookup(k.spki))
    }

    /** M4: removing trust (one, all, or switching off) stops trusted-device sign-ins from being resumed. */
    @Test fun untrustClearAndSwitchOffRevokeDeviceResumes() {
        val h = Harness()
        val k = TestDeviceKey()
        h.trustDirect(k, "interactive")
        val c1 = h.connect()
        val t1 = c1.auth(c1.proof(k, device())).getString("resume")
        val sid1 = h.sid0()
        assertTrue(h.host.untrust(TrustStore.keyOf(k.spki)))
        assertEquals("resume_failed", h.connect().resume(t1).getString("reason"))
        assertEquals(sid1, h.sid0()) // the live session keeps running
        c1.bye()

        // clearTrusted: device sign-ins can't resume; an Accept-dialog session of a trusted device still can
        h.trustDirect(k, "interactive")
        val k2 = TestDeviceKey()
        h.trustDirect(k2, "interactive")
        val c2 = h.connect()
        val t2 = c2.auth(c2.proof(k, device())).getString("resume")
        h.ui.onAsk = { rid, _ -> assertNull(h.host.respond(rid, "accept", 0)) }
        val c3 = h.connect()
        val t3 = c3.auth(c3.proof(k2, interactive())).getString("resume")
        h.host.clearTrusted()
        assertEquals("resume_failed", h.connect().resume(t2).getString("reason"))
        val r3 = h.connect()
        assertEquals("auth_ok", r3.resume(t3).getString("t"))
        r3.bye(); c2.bye()

        // switching trust off
        h.trustDirect(k, "interactive")
        val c4 = h.connect()
        val t4 = c4.auth(c4.proof(k, device())).getString("resume")
        h.host.setTrustSettings(enabled = false, remember = null, rememberDays = null)
        h.host.setTrustSettings(enabled = true, remember = null, rememberDays = null)
        assertEquals("resume_failed", h.connect().resume(t4).getString("reason"))
        c4.bye()

        // the entry vanished without a revocation (expiry): the resume re-checks the trust itself
        val c5 = h.connect()
        val t5 = c5.auth(c5.proof(k, device())).getString("resume")
        h.host.trust.remove(TrustStore.keyOf(k.spki))
        assertEquals("resume_failed", h.connect().resume(t5).getString("reason"))
        c5.bye()
    }

    /** L2: trust is matched on the full SPKI, never on the 64-bit key alone. */
    @Test fun keyPrefixCollisionIsNotTrusted() {
        TrustStore.keyOfOverride = { "00000000000000bb" }
        try {
            val h = Harness()
            val a = TestDeviceKey()
            val b = TestDeviceKey()
            h.trustDirect(a, "interactive")
            val c1 = h.connect()
            assertEquals("not_trusted", c1.auth(c1.proof(b, device())).getString("reason"))
            val answers = CopyOnWriteArrayList<String?>()
            h.ui.onAsk = { rid, _ ->
                answers.add(h.host.respond(rid, "accept", 7)) // b's key clashes with a's entry
                answers.add(h.host.respond(rid, "accept", 0))
            }
            val c2 = h.connect()
            val ok = c2.auth(c2.proof(b, interactive()))
            assertFalse(ok.has("trusted"))
            assertEquals(listOf(TrustStore.CLASH_MSG, null), answers.toList())
            // device IDs are cached per full key: b gets its own ID
            assertEquals(listOf(Mdp.deriveId(b.spki)), h.ui.deviceIds.toList())
            assertFalse(h.sessions().getJSONObject(0).has("trusted_until"))
            assertEquals(MyDeskHost.Disconnect.DISCONNECTED, h.host.disconnect(h.sid0())) // a's entry stays
            assertNotNull(h.host.trust.lookup(a.spki))
        } finally {
            TrustStore.keyOfOverride = null
        }
    }

    /** L3: a remember grant is refused if the password changed after the auth checked it. */
    @Test fun rememberRefusedIfPasswordChangedDuringAuth() {
        val rs = RacingStore()
        val h = Harness(rs)
        h.host.setPassword(pw)
        h.host.setTrustSettings(enabled = null, remember = true, rememberDays = 30)
        val k = TestDeviceKey()
        val c = h.connect()
        val msg = c.proof(k, passwordAuth(c)).put("remember", true)
        rs.changeAfterNextHashRead = true // the next hash read is the auth's snapshot
        val ok = c.auth(msg)
        assertEquals("auth_ok", ok.getString("t"))
        assertFalse(ok.has("trusted"))
        assertEquals(0, h.trusted().length())
        assertTrue(h.ui.logs.any { it.contains("remember refused") })
        c.bye()
    }

    /** L4: the costly device ID derivation never runs before the password check or the ask rate limits. */
    @Test fun deviceIdDerivedOnlyAfterChecks() {
        val h = Harness()
        h.host.setPassword(pw)
        val d = h.host.deviceIdDerivations
        // device sign-in: the stored ID is used
        val k = TestDeviceKey()
        h.trustDirect(k, "interactive", id = "1234567890")
        val c1 = h.connect()
        c1.auth(c1.proof(k, device()))
        assertEquals("1234567890", h.sessions().getJSONObject(0).getString("device_id"))
        c1.bye()
        assertEquals(0, d.get())
        // wrong password
        val c2 = h.connect()
        assertEquals("wrong_password", c2.auth(c2.proof(TestDeviceKey(), passwordAuth(c2, "not the password"))).getString("reason"))
        assertEquals(0, d.get())
        // ask limit (3 per minute per address) reached: no prompt and no derivation
        h.ui.onAsk = { rid, _ -> h.host.respond(rid, "reject", 0) }
        repeat(MyDeskHost.ASK_PER_MIN) { val c = h.connect(ip = "9.9.9.9"); c.auth(interactive()) }
        val c3 = h.connect(ip = "9.9.9.9")
        assertEquals("rejected", c3.auth(c3.proof(TestDeviceKey(), interactive())).getString("reason"))
        assertEquals(MyDeskHost.ASK_PER_MIN, h.ui.asks.get())
        assertEquals(0, d.get())
        // a correct password derives once
        val c4 = h.connect()
        c4.auth(c4.proof(TestDeviceKey(), passwordAuth(c4)))
        assertEquals(1, d.get())
        c4.bye()
    }

    @Test fun respondValidatesDurationAndCap() {
        val h = Harness()
        repeat(TrustStore.CAP) { val x = TestDeviceKey(); h.host.trust.grant(DeviceIdentity(x.spki, "1234567890"), "d$it", Perm.FULL, 7, "session") }
        val errors = CopyOnWriteArrayList<String?>()
        h.ui.onAsk = { rid, _ ->
            errors.add(h.host.respond(rid, "accept", 5))
            errors.add(h.host.respond(rid, "accept", 7)) // 21st device
            errors.add(h.host.respond(rid, "accept", 0)) // request stayed pending: answer without trust
        }
        val k = TestDeviceKey()
        val c = h.connect()
        val ok = c.auth(c.proof(k, interactive()))
        assertEquals("auth_ok", ok.getString("t"))
        assertFalse(ok.has("trusted"))
        assertEquals(listOf("invalid trust duration", "Remove a trusted device first", null), errors.toList())
        assertEquals(TrustStore.CAP, h.trusted().length())
        assertEquals("request expired", h.host.respond("gone", "accept", 0))
        c.bye()

        // trust_days is ignored on reject
        h.ui.onAsk = { rid, _ -> assertNull(h.host.respond(rid, "reject", 5)) }
        val c2 = h.connect()
        assertEquals("rejected", c2.auth(c2.proof(k, interactive())).getString("reason"))
    }
}
