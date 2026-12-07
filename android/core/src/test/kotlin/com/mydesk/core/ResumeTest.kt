package com.mydesk.core

import org.junit.jupiter.api.Assertions.*
import org.junit.jupiter.api.Test

class ResumeTest {
    private class Fake(
        override val sid: String,
        name: String = "Alice",
        override val grant: Grant = Grant(name),
        override var perm: Perm = Perm.FULL,
    ) : ResumeHandle {
        override val name: String get() = grant.name
        var stops = 0
        var frozen = false
        override fun freezePerm(): Perm { frozen = true; return perm }
        override fun stop() { stops++ }
    }

    private var now = 1_000_000L
    private val store = ResumeStore({ now }, 120_000L, 32)

    private fun redeemHandle(t: ByteArray) = store.redeem(t)?.handle

    @Test fun issueAndRedeemWhileRunning() {
        val f = Fake("s1")
        val t = store.issue(f)!!
        assertEquals(32, t.size)
        assertSame(f, redeemHandle(t))
    }

    @Test fun singleUse() {
        val t = store.issue(Fake("s1"))!!
        assertNotNull(store.redeem(t))
        assertNull(store.redeem(t))
    }

    @Test fun unknownAndMalformedTickets() {
        store.issue(Fake("s1"))
        assertNull(store.redeem(ByteArray(32)))
        assertNull(store.redeem(ByteArray(0)))
    }

    @Test fun ticketsAreFresh() {
        val a = store.issue(Fake("s1"))!!
        val b = store.issue(Fake("s1"))!!
        assertFalse(a.contentEquals(b))
    }

    @Test fun abnormalEndValidFor120s() {
        val f = Fake("s1")
        val t = store.issue(f)!!
        store.sessionEnded("s1", abnormal = true)
        assertEquals(listOf("Alice"), store.waiting())
        now += 119_999
        assertEquals(listOf("Alice"), store.waiting())
        assertSame(f, redeemHandle(t))
    }

    @Test fun expiresAfter120s() {
        val t = store.issue(Fake("s1"))!!
        store.sessionEnded("s1", abnormal = true)
        assertEquals(120_000L, store.msUntilAllExpired())
        now += 120_000
        assertTrue(store.waiting().isEmpty())
        assertNull(store.msUntilAllExpired())
        assertNull(store.redeem(t))
        assertEquals(0, store.size)
    }

    @Test fun expiryWorksFromMonotonicClockValueZero() {
        // a monotonic clock may start at any value, including 0
        now = 0
        val t = store.issue(Fake("s1"))!!
        store.sessionEnded("s1", abnormal = true)
        now = 119_000
        assertNotNull(store.redeem(t))
    }

    @Test fun runningSessionNeverExpires() {
        val t = store.issue(Fake("s1"))!!
        now += 10 * 60_000
        assertNotNull(store.redeem(t))
    }

    @Test fun normalEndRevokes() {
        val t = store.issue(Fake("s1"))!!
        store.sessionEnded("s1", abnormal = false)
        assertNull(store.redeem(t))
    }

    @Test fun byeRevokesImmediately() {
        val t = store.issue(Fake("s1"))!!
        val other = store.issue(Fake("s2"))!!
        store.revokeSession("s1")
        assertNull(store.redeem(t))
        assertNotNull(store.redeem(other))
    }

    @Test fun clearAll() {
        val a = store.issue(Fake("s1"))!!
        val b = store.issue(Fake("s2"))!!
        store.sessionEnded("s2", abnormal = true)
        store.clear()
        assertNull(store.redeem(a))
        assertNull(store.redeem(b))
        assertTrue(store.waiting().isEmpty())
    }

    @Test fun capEvictsOldest() {
        val tickets = (0 until 33).map { store.issue(Fake("s$it"))!! }
        assertEquals(32, store.size)
        assertNull(store.redeem(tickets[0]))
        assertNotNull(store.redeem(tickets[1]))
        assertNotNull(store.redeem(tickets[32]))
    }

    @Test fun permReductionCarriedOverAndFrozen() {
        val f = Fake("s1")
        val t = store.issue(f)!!
        f.perm = Perm.VIEW // host user reduced permissions after issue
        store.sessionEnded("s1", abnormal = true)
        val r = store.redeem(t)!!
        assertEquals(Perm.VIEW, r.perm)
        assertTrue(f.frozen)
    }

    @Test fun waitingCountsDistinctSessionsAndNextExpiryUsesLast() {
        store.issue(Fake("s1", "A"))
        store.sessionEnded("s1", abnormal = true)
        now += 30_000
        store.issue(Fake("s2", "B"))
        store.sessionEnded("s2", abnormal = true)
        assertEquals(listOf("A", "B"), store.waiting())
        assertEquals(120_000L, store.msUntilAllExpired())
        now += 90_000 // s1 expired
        assertEquals(listOf("B"), store.waiting())
    }

    // ---- grant / lineage ----

    @Test fun revokedGrantCannotBeRedeemed() {
        val g = Grant("Alice")
        val t1 = store.issue(Fake("s1", grant = g))!!
        val t2 = store.issue(Fake("s2", grant = g))!!
        val other = store.issue(Fake("s3"))!!
        store.revokeGrant(g)
        assertNull(store.redeem(t1))
        assertNull(store.redeem(t2))
        assertNotNull(store.redeem(other))
    }

    @Test fun revokedGrantGetsNoNewTicketAndIsNotAdmitted() {
        val g = Grant("Alice")
        store.revokeGrant(g)
        assertNull(store.issue(Fake("s1", grant = g)))
        var registered = false
        assertFalse(store.admit(g) { registered = true })
        assertFalse(registered)
        var ok = false
        assertTrue(store.admit(Grant("B")) { ok = true })
        assertTrue(ok)
    }

    @Test fun resumedSessionsShareGrantAndName() {
        val g = Grant("Approved Name")
        val f = Fake("s1", grant = g)
        val t = store.issue(f)!!
        val r = store.redeem(t)!!
        assertSame(g, r.grant)
        assertEquals("Approved Name", r.handle.name)
    }

    @Test fun rateLimitThreeResumesPerMinutePerGrant() {
        val g = Grant("Alice")
        repeat(3) {
            val t = store.issue(Fake("s$it", grant = g))!!
            assertNotNull(store.redeem(t))
            now += 1_000
        }
        val t4 = store.issue(Fake("s4", grant = g))!!
        assertNull(store.redeem(t4))
        // another grant is unaffected
        assertNotNull(store.redeem(store.issue(Fake("x"))!!))
        // a minute after the first resume the window frees up
        now += 60_000
        assertNotNull(store.redeem(t4))
    }

    @Test fun redeemAcceptCheckRevokesRefusedGrant() {
        val g = Grant("Phone", lineage = Lineage.DEVICE)
        val t1 = store.issue(Fake("s1", grant = g))!!
        val t2 = store.issue(Fake("s2", grant = g))!!
        val f = Fake("s3")
        val t3 = store.issue(f)!!
        assertNull(store.redeem(t1) { false })
        assertTrue(g.isRevoked)
        assertNull(store.redeem(t2)) // the whole grant is gone
        assertSame(f, store.redeem(t3) { it.lineage == Lineage.INTERACTIVE }?.handle)
    }

    @Test fun revokeWhereCoversLiveAndStoredGrants() {
        val dev = Grant("A", lineage = Lineage.DEVICE)
        val devPw = Grant("B", lineage = Lineage.DEVICE_PASSWORD)
        val inter = Grant("C")
        val liveOnly = Grant("D", lineage = Lineage.DEVICE) // a live session that holds no ticket
        val t1 = store.issue(Fake("s1", grant = dev))!!
        val t2 = store.issue(Fake("s2", grant = devPw))!!
        val t3 = store.issue(Fake("s3", grant = inter))!!
        assertEquals(3, store.revokeWhere(listOf(liveOnly, inter)) { it.lineage.deviceSignIn })
        assertTrue(liveOnly.isRevoked); assertFalse(inter.isRevoked)
        assertNull(store.redeem(t1)); assertNull(store.redeem(t2)); assertNotNull(store.redeem(t3))
        assertTrue(Lineage.DEVICE_PASSWORD.passwordBased && Lineage.PASSWORD.passwordBased)
        assertFalse(Lineage.DEVICE.passwordBased || Lineage.INTERACTIVE.passwordBased)
    }

    // ---- epoch ----

    @Test fun clearBumpsEpochAndStaleAuthGetsNoTicket() {
        val e0 = store.epoch
        store.clear()
        assertTrue(store.epoch > e0)
        assertNull(store.issue(Fake("s1"), e0))
        assertNotNull(store.issue(Fake("s1"), store.epoch))
    }
}
