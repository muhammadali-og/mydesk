package com.mydesk.app

import android.annotation.SuppressLint
import android.app.Activity
import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.pm.PackageInfo
import android.content.pm.PackageInstaller
import android.content.pm.PackageManager
import android.os.Build
import android.os.SystemClock
import androidx.core.content.pm.PackageInfoCompat
import com.mydesk.core.Update
import com.mydesk.core.UpdateInfo
import org.json.JSONObject
import java.io.File
import java.io.IOException
import java.net.HttpURLConnection
import java.net.URL
import java.security.MessageDigest
import java.util.concurrent.atomic.AtomicBoolean

/**
 * Asks GitHub once a day whether a newer release exists. On the owner's tap it downloads this build's APK, checks it
 * (SHA-256, package, version, signing key) and hands it to Android, which asks before it installs.
 */
object Updater {
    private const val FIRST_WAIT_MS = 30_000L
    private const val EVERY_MS = 24 * 3600_000L
    private const val JSON_MAX = 1 shl 20
    private const val APK_MAX = 200L shl 20
    private const val WAIT_KEY = "update_wait"

    /** A message for the owner. */
    private class Refused(msg: String) : Exception(msg)

    @Volatile var info: UpdateInfo? = null
        private set
    private val installing = AtomicBoolean(false)
    @Volatile private var progress = 0
    @Volatile private var error = ""
    @Volatile private var checked = 0L
    @Volatile private var checkError = ""
    /** Android's own question, held back until MyDesk is in front: only then may it be shown. */
    @Volatile private var question: Intent? = null

    private val app get() = AppCore.app
    private val dir get() = File(app.cacheDir, "update")
    private val auto get() = AppCore.store.get("no_update_check") != "1"
    private val mine: PackageInfo by lazy { app.packageManager.getPackageInfo(app.packageName, SIGNATURES) }

    fun start() {
        AppCore.io.execute {
            dir.deleteRecursively()
            Thread.sleep(FIRST_WAIT_MS)
            var last = 0L
            while (true) {
                val now = SystemClock.elapsedRealtime()
                if (auto && (last == 0L || now - last >= EVERY_MS) && (HostService.running || AppCore.activityResumed)) {
                    last = now
                    check()
                }
                Thread.sleep(60_000)
            }
        }
    }

    /** What the page shows; the contract is in clientweb/hostbridge.js. */
    fun addTo(st: JSONObject) {
        st.put("version", mine.versionName).put("update_check", auto)
        info?.let { st.put("update", JSONObject().put("version", it.version).put("notes", it.notes).put("url", it.url)) }
        st.put("update_state", JSONObject().put("busy", installing.get()).put("progress", progress).put("error", error)
            .put("checked", checked).put("check_error", checkError))
    }

    fun setAuto(on: Boolean) {
        AppCore.store.put("no_update_check", if (on) null else "1")
        if (!on) info = null // no more notices, unless "Check now" finds something
        AppCore.fire("changed")
    }

    /** Asks now. When it fails, what was known stays. */
    fun check() {
        checkError = try {
            val c = open(Update.API)
            try {
                val json = c.inputStream.use { it.readUpTo(JSON_MAX) }
                info = Update.parse(String(json, Charsets.UTF_8), mine.versionName.orEmpty(), APK_SUFFIX)
            } finally { c.disconnect() }
            ""
        } catch (e: Exception) {
            android.util.Log.w("MyDesk", "update check: ${e.message}")
            "GitHub could not be reached. Check the internet connection and try again."
        }
        checked = System.currentTimeMillis()
        AppCore.fire("changed")
    }

    private fun java.io.InputStream.readUpTo(max: Int): ByteArray {
        val out = java.io.ByteArrayOutputStream()
        val buf = ByteArray(16 shl 10)
        while (true) {
            val n = read(buf)
            if (n < 0) return out.toByteArray()
            out.write(buf, 0, n)
            if (out.size() > max) throw IOException("answer too large")
        }
    }

    /** HTTPS only, also after GitHub's redirects: Java never follows one to another scheme. */
    private fun open(url: String): HttpURLConnection {
        val c = URL(url).openConnection() as HttpURLConnection
        c.connectTimeout = 10_000
        c.readTimeout = 20_000
        c.setRequestProperty("User-Agent", "MyDesk-update-check")
        if (c.responseCode != 200) {
            c.disconnect()
            throw IOException("HTTP ${c.responseCode}")
        }
        return c
    }

    // ---------------------------------------------------------------- installing

    /** The owner tapped Update but has to allow MyDesk to install apps first. */
    fun waitForPermission() { AppCore.store.put(WAIT_KEY, "1") }

    fun onResume(a: Activity) {
        question?.let {
            question = null
            ask(a, it)
        }
        if (AppCore.store.get(WAIT_KEY) == null) return
        AppCore.store.put(WAIT_KEY, null)
        if (a.packageManager.canRequestPackageInstalls()) AppCore.io.execute {
            if (info == null) check() // Android may restart the app when this is granted
            install()
        }
    }

    fun install() {
        if (!installing.compareAndSet(false, true)) return
        error = ""
        progress = 0
        AppCore.fire("changed")
        try {
            val u = info ?: throw Refused("There is no update to install.")
            if (u.apkUrl == null || u.sha256 == null) throw Refused("This release has no file that MyDesk could check, so it was not installed. Open its page to get it.")
            val apk = download(u.apkUrl!!, u.sha256!!)
            inspect(apk)
            handOver(apk)
        } catch (e: Refused) {
            error = e.message!!
        } catch (e: Exception) {
            android.util.Log.w("MyDesk", "update: $e")
            error = "The update failed. Check the internet connection and the free space, then try again."
        } finally {
            dir.deleteRecursively()
            installing.set(false)
            AppCore.fire("changed")
        }
    }

    private fun download(url: String, sha256: String): File {
        dir.deleteRecursively()
        dir.mkdirs()
        val f = File(dir, "update.apk")
        val h = MessageDigest.getInstance("SHA-256")
        val c = try { open(url) } catch (e: IOException) { throw Refused("The download failed (${e.message}). Check the internet connection and try again.") }
        try {
            val total = c.contentLengthLong
            var got = 0L
            c.inputStream.use { inp ->
                f.outputStream().use { out ->
                    val buf = ByteArray(64 shl 10)
                    while (true) {
                        val n = inp.read(buf)
                        if (n < 0) break
                        got += n
                        if (got > APK_MAX) throw Refused("The download is larger than an update can be, so it was stopped.")
                        h.update(buf, 0, n)
                        out.write(buf, 0, n)
                        val p = if (total > 0) (got * 100 / total).toInt().coerceAtMost(100) else 0
                        if (p != progress) { progress = p; AppCore.fire("changed") }
                    }
                }
            }
        } finally { c.disconnect() }
        if (h.digest().joinToString("") { "%02x".format(it) } != sha256) throw Refused("The downloaded file is damaged, so it was not installed. Try again.")
        return f
    }

    /** Android checks the same again; this gives a clear message, and never bothers the owner with a wrong file. */
    private fun inspect(apk: File) {
        val p = app.packageManager.getPackageArchiveInfo(apk.path, SIGNATURES)
        val ok = p != null && p.packageName == app.packageName && signers(p).isNotEmpty() && signers(p) == signers(mine)
        if (!ok) throw Refused("The downloaded file is not a MyDesk app signed like this one, so it was not installed.")
        if (PackageInfoCompat.getLongVersionCode(p!!) <= PackageInfoCompat.getLongVersionCode(mine)) throw Refused("The downloaded file is not newer than this app.")
    }

    // GET_SIGNING_CERTIFICATES returns nothing for an APK file on Android 9.
    @Suppress("DEPRECATION")
    @SuppressLint("PackageManagerGetSignatures")
    private const val SIGNATURES = PackageManager.GET_SIGNATURES

    @Suppress("DEPRECATION")
    private fun signers(p: PackageInfo) = p.signatures.orEmpty().map { it.toCharsString() }.toSet()

    private fun handOver(apk: File) {
        val pi = app.packageManager.packageInstaller
        pi.mySessions.forEach { try { pi.abandonSession(it.sessionId) } catch (_: Exception) {} } // earlier attempts
        val params = PackageInstaller.SessionParams(PackageInstaller.SessionParams.MODE_FULL_INSTALL)
        params.setAppPackageName(app.packageName)
        params.setSize(apk.length())
        val id = pi.createSession(params)
        pi.openSession(id).use { s ->
            s.openWrite("mydesk", 0, apk.length()).use { out ->
                apk.inputStream().use { it.copyTo(out) }
                s.fsync(out)
            }
            val flags = PendingIntent.FLAG_UPDATE_CURRENT or if (Build.VERSION.SDK_INT >= 31) PendingIntent.FLAG_MUTABLE else 0 // Android adds the answer
            s.commit(PendingIntent.getBroadcast(app, id, Intent(app, UpdateReceiver::class.java), flags).intentSender)
        }
    }

    /** Android's answer to [handOver]. */
    fun answered(i: Intent) {
        when (i.getIntExtra(PackageInstaller.EXTRA_STATUS, PackageInstaller.STATUS_FAILURE)) {
            PackageInstaller.STATUS_PENDING_USER_ACTION -> {
                @Suppress("DEPRECATION")
                val q: Intent = i.getParcelableExtra(Intent.EXTRA_INTENT) ?: return
                if (AppCore.activityResumed) ask(app, q)
                else {
                    question = q
                    AppCore.postNotice("The update is ready", "Open MyDesk to install it.")
                }
            }
            PackageInstaller.STATUS_SUCCESS, PackageInstaller.STATUS_FAILURE_ABORTED -> {} // the owner said no; a success ends this process
            else -> {
                error = "Android did not install the update" + (i.getStringExtra(PackageInstaller.EXTRA_STATUS_MESSAGE)?.let { ": $it" } ?: ".")
                AppCore.fire("changed")
            }
        }
    }

    private fun ask(ctx: Context, question: Intent) {
        try { ctx.startActivity(question.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)) } catch (e: Exception) { android.util.Log.w("MyDesk", "install question: ${e.message}") }
    }
}

class UpdateReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) = Updater.answered(intent)
}
