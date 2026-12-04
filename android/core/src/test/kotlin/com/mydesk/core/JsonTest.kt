package com.mydesk.core

import org.json.JSONException
import org.junit.jupiter.api.Assertions.*
import org.junit.jupiter.api.Test

class JsonTest {
    @Test fun deeplyNestedArrayIsRejectedWithoutCrash() {
        val bytes = "[".repeat(64 * 1024).toByteArray()
        assertThrows(JSONException::class.java) { Json.parseObjectSafe(bytes) }
    }

    @Test fun deeplyNestedObjectIsRejected() {
        val s = "{\"a\":".repeat(100) + "1" + "}".repeat(100)
        assertThrows(JSONException::class.java) { Json.parseObjectSafe(s) }
    }

    @Test fun oversizeIsRejected() {
        assertThrows(JSONException::class.java) { Json.parseObjectSafe("{\"a\":\"" + "x".repeat(70_000) + "\"}") }
    }

    @Test fun bracketsInStringsDoNotCount() {
        val o = Json.parseObjectSafe("{\"a\":\"" + "[".repeat(100) + "\\\"[[[\"}")
        assertTrue(o.getString("a").startsWith("[["))
    }

    @Test fun normalHelloStillParses() {
        val o = Json.parseObjectSafe(TestClient().helloC().let { it.copyOfRange(1, it.size) })
        assertEquals(1, o.getInt("v"))
    }
}
