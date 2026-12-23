package com.mydesk.core

import org.json.JSONObject
import java.io.IOException

/** A newer release. [apkUrl] and [sha256] (hex) are null when it has no APK that could be checked. */
class UpdateInfo(val version: String, val url: String, val notes: String, val apkUrl: String?, val sha256: String?)

/** What the update check makes of GitHub's answer (port of host/update.go). */
object Update {
    const val API = "https://api.github.com/repos/muhammadali-og/mydesk/releases/latest"
    private const val PREFIX = "https://github.com/muhammadali-og/mydesk/"
    private const val NOTES_MAX = 4096
    private val SEMVER = Regex("v?(\\d{1,9})\\.(\\d{1,9})\\.(\\d{1,9})")
    private val DIGEST = Regex("sha256:([0-9a-fA-F]{64})")

    private fun semver(s: String) = SEMVER.matchEntire(s.trim())?.groupValues?.drop(1)?.map { it.toInt() }

    /** False when either is not a plain x.y.z version. */
    fun newer(latest: String, current: String): Boolean {
        val l = semver(latest) ?: return false
        val c = semver(current) ?: return false
        return l.zip(c).firstOrNull { it.first != it.second }?.let { it.first > it.second } ?: false
    }

    /** The release in [json] if it is newer than [current]. [suffix] picks this build's APK: "" or "-phone-control". */
    fun parse(json: String, current: String, suffix: String): UpdateInfo? {
        val r = JSONObject(json)
        val tag = r.optString("tag_name").trim()
        if (r.optBoolean("draft") || r.optBoolean("prerelease") || !newer(tag, current)) return null
        val url = r.optString("html_url")
        if (!url.startsWith(PREFIX)) throw IOException("unexpected release URL")
        val version = tag.removePrefix("v")
        val assets = r.optJSONArray("assets")
        val apk = (0 until (assets?.length() ?: 0)).mapNotNull { assets!!.optJSONObject(it) }.firstOrNull {
            it.optString("name") == "MyDesk-$version$suffix.apk" && it.optString("browser_download_url").startsWith(PREFIX) &&
                DIGEST.matches(it.optString("digest"))
        }
        return UpdateInfo(version, url, r.optString("body").take(NOTES_MAX), apk?.getString("browser_download_url"),
            apk?.getString("digest")?.removePrefix("sha256:")?.lowercase())
    }
}
