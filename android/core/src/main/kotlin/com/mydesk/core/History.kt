package com.mydesk.core

import org.json.JSONArray
import org.json.JSONObject

/** One incoming connection. [id] is an UNVERIFIED claim by the client (may be ""). */
data class HistoryEntry(val id: String, val name: String, val ts: Long, val mode: String, val viewOnly: Boolean) {
    fun toJson(): JSONObject = JSONObject().put("id", id).put("name", name).put("ts", ts).put("mode", mode).put("view_only", viewOnly)
}

/** Incoming connection history (devices that connected to this phone); mirrors host/history.go. */
object History {
    const val MAX = 30
    private val FROM_RE = Regex("^[1-9][0-9]{9}$")

    /**
     * Validates the client-supplied `from` ID. It is only an UNVERIFIED claim (the auth message does not prove
     * it): a convenience for connecting back, which verifies the real host key anyway.
     */
    fun parseFrom(s: String?): String = if (s != null && FROM_RE.matches(s)) s else ""

    /** New list with [e] first, replacing an older entry with the same key (id if set, else name), capped at [MAX]. */
    fun add(h: List<HistoryEntry>, e: HistoryEntry): List<HistoryEntry> {
        val out = ArrayList<HistoryEntry>(minOf(h.size + 1, MAX))
        out.add(e)
        for (o in h) {
            val same = if (e.id.isNotEmpty()) o.id == e.id else o.id.isEmpty() && o.name == e.name
            if (!same && out.size < MAX) out.add(o)
        }
        return out
    }

    /** Defensive parse of the stored JSON array; anything corrupt yields an empty list (bad items are skipped). */
    fun parse(s: String?): List<HistoryEntry> {
        if (s.isNullOrEmpty()) return emptyList()
        return try {
            Json.checkShape(s)
            val arr = JSONArray(s)
            val out = ArrayList<HistoryEntry>()
            for (i in 0 until minOf(arr.length(), MAX)) {
                val o = arr.optJSONObject(i) ?: continue
                out.add(HistoryEntry(
                    id = parseFrom(o.optString("id")),
                    name = cleanName(o.optString("name")),
                    ts = o.optLong("ts"),
                    mode = when (o.optString("mode")) { "interactive" -> "interactive"; "trusted" -> "trusted"; "support" -> "support"; else -> "password" },
                    viewOnly = o.optBoolean("view_only"),
                ))
            }
            out
        } catch (e: Exception) {
            emptyList()
        }
    }

    fun toJsonArray(h: List<HistoryEntry>): JSONArray = JSONArray().also { a -> h.forEach { a.put(it.toJson()) } }
}
