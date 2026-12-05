package com.mydesk.core

import org.json.JSONObject
import org.junit.jupiter.api.Assertions.*
import org.junit.jupiter.api.Test

class HistoryTest {
    private fun e(id: String, name: String, ts: Long) = HistoryEntry(id, name, ts, "password", false)

    @Test fun parseFromValidates() {
        assertEquals("1234567890", History.parseFrom("1234567890"))
        for (bad in listOf("", "0123456789", "123456789", "12345678901", "12345678a0", " 1234567890", "1234567890\n")) {
            assertEquals("", History.parseFrom(bad), bad)
        }
        assertEquals("", History.parseFrom(null))
    }

    @Test fun newestFirstAndDedupe() {
        var h = emptyList<HistoryEntry>()
        h = History.add(h, e("1111111111", "A", 1))
        h = History.add(h, e("", "Browser", 2))
        h = History.add(h, e("2222222222", "B", 3))
        assertEquals(listOf("B", "Browser", "A"), h.map { it.name })
        h = History.add(h, e("1111111111", "A2", 4))
        assertEquals(listOf("A2", "B", "Browser"), h.map { it.name })
        h = History.add(h, e("", "Browser", 5))
        assertEquals(listOf("Browser", "A2", "B"), h.map { it.name })
        assertEquals(5L, h[0].ts)
        // a name-only entry never replaces an entry that has an id
        h = History.add(h, e("", "B", 6))
        assertEquals(4, h.size)
    }

    @Test fun capAndInputUntouched() {
        var h = emptyList<HistoryEntry>()
        for (i in 0 until 50) h = History.add(h, e("%010d".format(1000000000L + i), "n", i.toLong()))
        assertEquals(History.MAX, h.size)
        assertEquals(49L, h.first().ts)
        assertEquals(50L - History.MAX, h.last().ts)
        val before = h.toList()
        History.add(h, e(h[5].id, "x", 99))
        assertEquals(before, h)
    }

    @Test fun corruptStoreIsEmpty() {
        for (bad in listOf(null, "", "not json", "{\"a\":1}", "[".repeat(100), "[1,2,\"x\"]")) {
            assertTrue(History.parse(bad).isEmpty(), "$bad")
        }
        val ok = History.parse("[{\"id\":\"bad\",\"name\":\"N\",\"ts\":7,\"mode\":\"x\",\"view_only\":true},5]")
        assertEquals(1, ok.size)
        assertEquals("", ok[0].id); assertEquals("password", ok[0].mode); assertTrue(ok[0].viewOnly)
    }

    @Test fun hostRecordsExposesAndClears() {
        val store = FakeStore()
        val host = MyDeskHost(store, SoftwareIdentity.generate(), NoRtc, FakeScreen(), FakeJpeg(), FakeInput(), null, FakeUi()) { "P" }
        store.put("history", "garbage")
        assertEquals(0, JSONObject(host.stateJson()).getJSONArray("history").length())
        host.recordHistory("1234567890", "Ali PC", "interactive", true)
        host.recordHistory("evil", "Browser", "password", false)
        val arr = JSONObject(host.stateJson()).getJSONArray("history")
        assertEquals(2, arr.length())
        assertEquals("Browser", arr.getJSONObject(0).getString("name"))
        assertEquals("", arr.getJSONObject(0).getString("id"))
        assertEquals("1234567890", arr.getJSONObject(1).getString("id"))
        assertTrue(arr.getJSONObject(1).getBoolean("view_only"))
        host.clearHistory()
        assertEquals(0, JSONObject(host.stateJson()).getJSONArray("history").length())
    }
}
