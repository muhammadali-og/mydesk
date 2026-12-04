package com.mydesk.core

import org.json.JSONException
import org.json.JSONObject

/** Guarded JSON parsing for data that arrives from remote peers (org.json recurses without a depth limit). */
object Json {
    const val MAX_DEPTH = 32
    const val MAX_BYTES = 64 shl 10

    /** Throws [JSONException] if the text is too large or nested deeper than [MAX_DEPTH]. */
    fun checkShape(s: String) {
        if (s.length > MAX_BYTES) throw JSONException("json too large")
        var depth = 0
        var inStr = false
        var esc = false
        for (ch in s) {
            if (inStr) {
                if (esc) esc = false else if (ch == '\\') esc = true else if (ch == '"') inStr = false
                continue
            }
            when (ch) {
                '"' -> inStr = true
                '{', '[' -> if (++depth > MAX_DEPTH) throw JSONException("json too deep")
                '}', ']' -> if (depth > 0) depth--
            }
        }
    }

    fun parseObjectSafe(s: String): JSONObject {
        checkShape(s)
        return JSONObject(s)
    }

    fun parseObjectSafe(b: ByteArray, off: Int = 0, len: Int = b.size - off): JSONObject {
        if (len > MAX_BYTES) throw JSONException("json too large")
        return parseObjectSafe(String(b, off, len, Charsets.UTF_8))
    }
}
