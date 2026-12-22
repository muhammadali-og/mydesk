package com.mydesk.core

import org.json.JSONArray
import org.json.JSONObject
import org.junit.jupiter.api.Assertions.*
import org.junit.jupiter.api.Test
import java.security.KeyPairGenerator
import java.security.Signature
import java.security.spec.ECGenParameterSpec

/** A viewer device key (what the web client keeps in IndexedDB). */
class TestDeviceKey(curve: String = "secp256r1") {
    private val kp = KeyPairGenerator.getInstance("EC").apply { initialize(ECGenParameterSpec(curve)) }.generateKeyPair()
    val spki: ByteArray = kp.public.encoded
    val dpub: String = Mdp.b64(spki)

    fun dsig(th: ByteArray, msg: ByteArray = Mdp.deviceProofMessage(th)): String {
        val s = Signature.getInstance("SHA256withECDSA")
        s.initSign(kp.private)
        s.update(msg)
        return Mdp.b64(Mdp.derToRaw(s.sign()))
    }

    fun identity(id: String = "1234567890") = DeviceIdentity(spki, id)
}

class DeviceProofTest {
    private val v = loadVectors().getJSONObject("device_proof")
    private val th = Mdp.unb64(v.getString("th"))
    private val dpub = Mdp.unb64(v.getString("dpub"))

    @Test fun vectorProofVerifies() {
        assertNotNull(Mdp.p256FromSpki(dpub))
        assertTrue(Mdp.verifyDeviceProof(dpub, th, Mdp.unb64(v.getString("dsig"))))
    }

    @Test fun vectorBadProofFails() {
        assertFalse(Mdp.verifyDeviceProof(dpub, th, Mdp.unb64(v.getString("dsig_bad"))))
    }

    @Test fun proofIsBoundToTranscriptAndDomain() {
        val sig = Mdp.unb64(v.getString("dsig"))
        val otherTh = th.copyOf().also { it[0] = (it[0] + 1).toByte() }
        assertFalse(Mdp.verifyDeviceProof(dpub, otherTh, sig))
        // a plain signature over TH (no "MDP1 device" prefix) is not a device proof
        val k = TestDeviceKey()
        assertFalse(Mdp.verifyDeviceProof(k.spki, th, Mdp.unb64(k.dsig(th, th))))
        assertTrue(Mdp.verifyDeviceProof(k.spki, th, Mdp.unb64(k.dsig(th))))
    }

    @Test fun rejectsOtherCurvesAndMalformedKeys() {
        val p384 = TestDeviceKey("secp384r1")
        assertNull(Mdp.p256FromSpki(p384.spki))
        assertFalse(Mdp.verifyDeviceProof(p384.spki, th, ByteArray(64)))
        assertNull(Mdp.p256FromSpki(ByteArray(0)))
        assertNull(Mdp.p256FromSpki(dpub.copyOf(90)))
        val offCurve = dpub.copyOf().also { it[90] = (it[90] + 1).toByte() }
        assertNull(Mdp.p256FromSpki(offCurve))
        assertFalse(Mdp.verifyDeviceProof(dpub, th, ByteArray(63)))
        assertFalse(Mdp.verifyDeviceProof(dpub, th, ByteArray(64)))
    }
}

class TrustStoreTest {
    private var now = 1_700_000_000L
    private val kv = FakeStore()
    private val ts = TrustStore(kv) { now }

    @Test fun grantLookupAndFields() {
        val k = TestDeviceKey()
        val e = ts.grant(k.identity(), "Ali's phone", Perm.FULL, 7, "interactive")
        assertEquals(TrustStore.keyOf(k.spki), e.key)
        assertEquals(16, e.key.length)
        assertEquals(now + 7 * 86_400L, e.until)
        assertEquals(now, e.added); assertEquals(now, e.lastUsed)
        assertSame(e, ts.byKey(e.key))
        val ui = e.toUiJson()
        assertEquals(setOf("key", "id", "name", "perm", "added", "until", "last_used", "via"), ui.keySet())
        assertEquals(0L, ts.grant(TestDeviceKey().identity(), "x", Perm.VIEW, TrustStore.FOREVER, "session").until)
    }

    @Test fun durationsValidated() {
        for (d in listOf(1, 7, 30, 90, -1)) assertTrue(TrustStore.validDays(d))
        for (d in listOf(0, 2, 14, 365, -2)) {
            assertFalse(TrustStore.validDays(d))
            assertThrows(IllegalArgumentException::class.java) { ts.grant(TestDeviceKey().identity(), "x", Perm.FULL, d, "session") }
        }
    }

    @Test fun expiryUsesWallClockAndPurges() {
        val e = ts.grant(TestDeviceKey().identity(), "a", Perm.FULL, 1, "interactive")
        val forever = ts.grant(TestDeviceKey().identity(), "b", Perm.FULL, TrustStore.FOREVER, "interactive")
        now += 86_399
        assertNotNull(ts.byKey(e.key))
        now += 1
        assertNull(ts.byKey(e.key))
        assertEquals(listOf(forever.key), ts.list().map { it.key })
        // purged from storage too
        assertEquals(1, TrustStore.parse(kv.get(TrustStore.STORE_KEY)).size)
        now += 100L * 365 * 86_400
        assertNotNull(ts.byKey(forever.key))
    }

    @Test fun retimeChangesOnlyTheExpiry() {
        val e = ts.grant(TestDeviceKey().identity(), "a", Perm.VIEW, TrustStore.FOREVER, "interactive")
        now += 1000
        assertEquals(e.copy(until = now + 7 * 86_400), ts.retime(e.key, 7))
        assertEquals(now + 7 * 86_400, TrustStore(kv) { now }.byKey(e.key)!!.until)
        assertEquals(0L, ts.retime(e.key, TrustStore.FOREVER)!!.until)
        assertNull(ts.retime("00000000000000aa", 7))
    }

    @Test fun expiredEntriesDroppedOnLoad() {
        ts.grant(TestDeviceKey().identity(), "a", Perm.FULL, 1, "interactive")
        val keep = ts.grant(TestDeviceKey().identity(), "b", Perm.FULL, 30, "interactive")
        now += 2 * 86_400
        val reloaded = TrustStore(kv) { now }
        assertEquals(listOf(keep.key), reloaded.list().map { it.key })
    }

    @Test fun capOfTwentyAndReplaceDoesNotCount() {
        val keys = (0 until 20).map { TestDeviceKey() }
        keys.forEach { ts.grant(it.identity(), "d", Perm.FULL, 30, "interactive") }
        val extra = TestDeviceKey()
        assertFalse(ts.canGrant(extra.spki))
        val ex = assertThrows(TrustFullException::class.java) { ts.grant(extra.identity(), "x", Perm.FULL, 30, "interactive") }
        assertEquals("Remove a trusted device first", ex.message)
        // re-trusting a listed key still works when full
        assertTrue(ts.canGrant(keys[0].spki))
        ts.grant(keys[0].identity(), "d", Perm.VIEW, 7, "session")
        assertEquals(20, ts.list().size)
        ts.remove(TrustStore.keyOf(keys[1].spki))
        assertTrue(ts.canGrant(extra.spki))
        ts.grant(extra.identity(), "x", Perm.FULL, 30, "interactive")
        assertEquals(20, ts.list().size)
    }

    @Test fun reTrustReplacesEntry() {
        val k = TestDeviceKey()
        ts.grant(k.identity(), "Old", Perm.FULL, 1, "interactive")
        now += 100
        val e = ts.grant(k.identity(), "New", Perm.VIEW, 90, "session")
        val all = ts.list()
        assertEquals(1, all.size)
        assertEquals("New", all[0].name); assertEquals(Perm.VIEW, all[0].perm)
        assertEquals(now + 90 * 86_400L, all[0].until); assertEquals("session", all[0].via)
        assertEquals(e, all[0])
    }

    @Test fun removeAndClear() {
        val a = ts.grant(TestDeviceKey().identity(), "a", Perm.FULL, 7, "interactive")
        val b = ts.grant(TestDeviceKey().identity(), "b", Perm.FULL, 7, "interactive")
        assertEquals(a, ts.remove(a.key))
        assertNull(ts.remove(a.key))
        assertEquals(listOf(b.key), ts.list().map { it.key })
        assertEquals(listOf(b.key), ts.clear().map { it.key })
        assertTrue(ts.list().isEmpty())
        assertNull(kv.get(TrustStore.STORE_KEY))
    }

    @Test fun passwordChangeRemovesOnlyPasswordEntries() {
        val pw1 = ts.grant(TestDeviceKey().identity(), "p1", Perm.FULL, 30, "password")
        val ia = ts.grant(TestDeviceKey().identity(), "i", Perm.FULL, 30, "interactive")
        val pw2 = ts.grant(TestDeviceKey().identity(), "p2", Perm.FULL, TrustStore.FOREVER, "password")
        val se = ts.grant(TestDeviceKey().identity(), "s", Perm.VIEW, 7, "session")
        assertEquals(setOf(pw1.key, pw2.key), ts.removeVia("password").map { it.key }.toSet())
        assertEquals(setOf(ia.key, se.key), ts.list().map { it.key }.toSet())
        assertTrue(ts.removeVia("password").isEmpty())
    }

    @Test fun persistenceRoundTrip() {
        val k = TestDeviceKey()
        val e = ts.grant(k.identity("5656888841"), "Ali \u0007phone", Perm(input = false, clipboard = true), 30, "session")
        val again = TrustStore(kv) { now }.byKey(e.key)!!
        assertEquals(e, again)
        assertEquals("Ali phone", again.name) // control characters stripped
        assertEquals("5656888841", again.id)
        assertEquals(k.dpub, again.pub)
        // stored entry has the spec fields
        val o = JSONArray(kv.get(TrustStore.STORE_KEY)).getJSONObject(0)
        assertEquals(setOf("pub", "id", "name", "perm", "added", "until", "last_used", "via"), o.keySet())
    }

    @Test fun touchUpdatesLastUsedAndThrottlesWrites() {
        val e = ts.grant(TestDeviceKey().identity(), "a", Perm.FULL, 30, "interactive")
        now += 10
        ts.touch(e.key)
        assertEquals(now, ts.byKey(e.key)!!.lastUsed)
        assertEquals(e.lastUsed, TrustStore.parse(kv.get(TrustStore.STORE_KEY))[0].lastUsed) // not persisted yet
        now += TrustStore.TOUCH_PERSIST_S
        ts.touch(e.key)
        assertEquals(now, TrustStore.parse(kv.get(TrustStore.STORE_KEY))[0].lastUsed)
    }

    @Test fun corruptStorageIsIgnored() {
        assertTrue(TrustStore.parse("not json").isEmpty())
        assertTrue(TrustStore.parse("[" .repeat(100)).isEmpty())
        val good = TestDeviceKey()
        val arr = JSONArray()
            .put(JSONObject().put("pub", "AAAA").put("id", "1234567890").put("via", "session").put("until", 0)) // bad key
            .put(JSONObject().put("pub", good.dpub).put("id", "12").put("via", "session").put("until", 0)) // bad id
            .put(JSONObject().put("pub", good.dpub).put("id", "1234567890").put("via", "magic").put("until", 0)) // bad via
            .put(JSONObject().put("pub", good.dpub).put("id", "1234567890").put("via", "session").put("until", 0)
                .put("perm", JSONObject().put("input", true).put("files", true)))
            .put(5)
        val out = TrustStore.parse(arr.toString())
        assertEquals(1, out.size)
        assertEquals(Perm(input = true, clipboard = false, files = true), out[0].perm)
    }

    @Test fun keyPrefixCollisionNeverMatchesAnotherDevice() {
        val a = TestDeviceKey()
        val b = TestDeviceKey()
        TrustStore.keyOfOverride = { "00000000000000aa" } // every key collides
        try {
            val e = ts.grant(a.identity(), "A", Perm.FULL, 7, "interactive")
            assertEquals(e, ts.lookup(a.spki))
            assertNull(ts.lookup(b.spki)) // same 64-bit key, different SPKI
            assertFalse(ts.canGrant(b.spki))
            assertTrue(ts.canGrant(a.spki))
            val ex = assertThrows(TrustRefusedException::class.java) { ts.grant(b.identity(), "B", Perm.FULL, 7, "session") }
            assertEquals(TrustStore.CLASH_MSG, ex.message)
            assertNull(ts.removeDevice(b.spki))
            assertEquals(listOf("A"), ts.list().map { it.name }) // A was not replaced
            assertEquals("A", ts.removeDevice(a.spki)!!.name)
        } finally {
            TrustStore.keyOfOverride = null
        }
    }

    @Test fun guardedGrantIsRefusedWhenStale() {
        val k = TestDeviceKey()
        val ex = assertThrows(TrustRefusedException::class.java) {
            ts.grant(k.identity(), "x", Perm.FULL, 7, "password", stillValid = { false })
        }
        assertEquals(TrustStore.STALE_MSG, ex.message)
        assertTrue(ts.list().isEmpty())
        assertNull(kv.get(TrustStore.STORE_KEY))
    }

    @Test fun keepPasswordViaOnReTrust() {
        val k = TestDeviceKey()
        ts.grant(k.identity(), "x", Perm.FULL, 7, "password")
        assertEquals("password", ts.grant(k.identity(), "x", Perm.VIEW, 30, "session", keepPasswordVia = true).via)
        assertEquals("session", ts.grant(k.identity(), "x", Perm.VIEW, 30, "session", keepPasswordVia = false).via)
        assertEquals("session", ts.grant(k.identity(), "x", Perm.VIEW, 30, "session", keepPasswordVia = true).via)
    }

    @Test fun concurrentGrantsRespectCap() {
        val keys = (0 until 40).map { TestDeviceKey() }
        val threads = keys.map { k -> Thread { try { ts.grant(k.identity(), "d", Perm.FULL, 7, "session") } catch (_: TrustFullException) {} } }
        threads.forEach { it.start() }
        threads.forEach { it.join() }
        assertEquals(TrustStore.CAP, ts.list().size)
        assertEquals(TrustStore.CAP, TrustStore.parse(kv.get(TrustStore.STORE_KEY)).size)
    }
}
