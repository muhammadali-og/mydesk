package com.mydesk.core

import org.json.JSONArray
import org.json.JSONObject
import org.junit.jupiter.api.Assertions.*
import org.junit.jupiter.api.Test
import java.io.IOException

class UpdateTest {
    private val base = "https://github.com/muhammadali-og/mydesk/releases"
    private val sum = "Ab".repeat(32)

    private fun asset(name: String, url: String = "$base/download/v3.6.0/$name", digest: String = "sha256:$sum") =
        JSONObject().put("name", name).put("browser_download_url", url).put("digest", digest)

    private fun release(vararg assets: JSONObject) = JSONObject().put("tag_name", "v3.6.0").put("html_url", "$base/tag/v3.6.0")
        .put("body", "n".repeat(5000)).put("assets", JSONArray(assets.toList()))

    @Test fun newerComparesNumbers() {
        assertTrue(Update.newer("v3.10.0", "3.9.9"))
        assertFalse(Update.newer("3.5.0", "3.5.0"))
        assertFalse(Update.newer("3.4.9", "3.5.0"))
        assertFalse(Update.newer("4.0.0-beta", "3.5.0"))
        assertFalse(Update.newer("4.0.0", "debug"))
    }

    @Test fun picksThisBuildsApk() {
        val j = release(asset("MyDesk-Setup-3.6.0.exe"), asset("MyDesk-3.6.0-phone-control.apk"), asset("MyDesk-3.6.0.apk")).toString()
        val u = Update.parse(j, "3.5.0", "")!!
        assertEquals("3.6.0", u.version)
        assertEquals("$base/download/v3.6.0/MyDesk-3.6.0.apk", u.apkUrl)
        assertEquals(sum.lowercase(), u.sha256)
        assertEquals(4096, u.notes.length)
        assertTrue(Update.parse(j, "3.5.0", "-phone-control")!!.apkUrl!!.endsWith("-phone-control.apk"))
        assertNull(Update.parse(j, "3.6.0", ""))
        assertNull(Update.parse(release().put("prerelease", true).toString(), "3.5.0", ""))
    }

    @Test fun refusesWhatCannotBeChecked() {
        val n = "MyDesk-3.6.0.apk"
        assertNull(Update.parse(release(asset(n, digest = "")).toString(), "3.5.0", "")!!.apkUrl)
        assertNull(Update.parse(release(asset(n, digest = "md5:$sum")).toString(), "3.5.0", "")!!.apkUrl)
        assertNull(Update.parse(release(asset(n, url = "https://github.com/evil/mydesk/$n")).toString(), "3.5.0", "")!!.apkUrl)
        assertThrows(IOException::class.java) { Update.parse(release().put("html_url", "https://example.com/").toString(), "3.5.0", "") }
    }
}
