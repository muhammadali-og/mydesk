package com.mydesk.app

import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.IBinder
import android.os.PowerManager
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.app.ServiceCompat
import org.json.JSONObject

/** Foreground service that keeps MyDeskHost listening while the UI is closed. */
class HostService : Service() {
    private var wake: PowerManager.WakeLock? = null
    private val listener: (String) -> Unit = { refresh() }
    @Volatile private var lastNotif = ""
    @Volatile private var stopping = false
    private val notifLock = Any()
    private val mainHandler = Handler(Looper.getMainLooper())
    private var prevSessions = 0
    private var prevResuming = 0
    @Volatile private var curId = ""
    @Volatile private var curSessions = 0
    @Volatile private var curWho = ""
    @Volatile private var curResumeWho = ""

    private fun active() = running && !stopping && AppCore.hostingEnabled

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        running = true
        AppCore.listeners.add(listener)
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_STOP -> {
                stopHosting()
                return START_NOT_STICKY
            }
            ACTION_PROJECTION -> {
                AppCore.hostingEnabled = true
                goForeground(withProjection = true)
                val code = intent.getIntExtra(EXTRA_CODE, 0)
                @Suppress("DEPRECATION")
                val data: Intent? = intent.getParcelableExtra(EXTRA_DATA)
                attachProjection(code, data)
                startHost()
            }
            else -> {
                // ACTION_START, or a sticky restart (null intent)
                if (intent == null && !AppCore.hostingEnabled) {
                    stopSelf()
                    return START_NOT_STICKY
                }
                AppCore.hostingEnabled = true
                goForeground(withProjection = AppCore.capturer.active)
                startHost()
            }
        }
        refresh()
        return START_STICKY
    }

    private fun attachProjection(code: Int, data: Intent?) {
        if (data == null || code != android.app.Activity.RESULT_OK) {
            goForeground(withProjection = false)
            return
        }
        try {
            val mpm = getSystemService(MediaProjectionManager::class.java)
            val p = mpm.getMediaProjection(code, data)
            // always mode: a user-initiated projection stop ends hosting; connect mode keeps listening
            AppCore.capturer.onStopped = {
                if (AppCore.captureMode == AppCore.MODE_ALWAYS) stopHosting()
                else {
                    goForeground(withProjection = false)
                    AppCore.fire("changed")
                }
            }
            AppCore.capturer.start(p)
        } catch (e: Exception) {
            android.util.Log.w("MyDesk", "projection failed: ${e.message}")
            AppCore.capturer.stop()
            goForeground(withProjection = false)
        }
        AppCore.fire("changed")
    }

    private fun startHost() {
        AppCore.io.execute {
            try { AppCore.host.start() } catch (e: Exception) { android.util.Log.w("MyDesk", "host start: ${e.message}") }
            // cache the (slow to derive) id so notifications can show it instantly next time
            try { AppCore.store.put("cached_id", AppCore.host.id) } catch (_: Exception) {}
            refresh()
        }
    }

    private fun stopHosting() {
        synchronized(notifLock) { stopping = true }
        AppCore.listeners.remove(listener)
        AppCore.hostingEnabled = false
        AppCore.capturer.onStopped = null
        AppCore.capturer.stop()
        AppCore.io.execute { try { AppCore.host.stop() } catch (_: Exception) {} }
        releaseWake()
        ServiceCompat.stopForeground(this, ServiceCompat.STOP_FOREGROUND_REMOVE)
        cancelNotifications()
        stopSelf()
        AppCore.fire("changed")
    }

    private fun cancelNotifications() {
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        nm.cancel(NOTIF_ID)
        nm.cancel(TAP_NOTIF_ID)
    }

    override fun onDestroy() {
        synchronized(notifLock) { stopping = true }
        running = false
        AppCore.listeners.remove(listener)
        AppCore.capturer.onStopped = null
        AppCore.capturer.stop()
        AppCore.io.execute { try { AppCore.host.stop() } catch (_: Exception) {} }
        releaseWake()
        cancelNotifications()
        AppCore.fire("changed")
        super.onDestroy()
    }

    // ---------------------------------------------------------------- foreground + notification

    private fun goForeground(withProjection: Boolean) {
        val id = curId.ifEmpty { AppCore.store.get("cached_id").orEmpty() }
        val n = buildNotification(id, AppCore.capturer.active || withProjection, curSessions, curWho)
        lastNotif = ""
        val type = when {
            Build.VERSION.SDK_INT >= 34 ->
                ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE or
                    (if (withProjection) ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION else 0)
            Build.VERSION.SDK_INT >= 29 -> ServiceInfo.FOREGROUND_SERVICE_TYPE_MANIFEST
            else -> 0
        }
        try {
            ServiceCompat.startForeground(this, NOTIF_ID, n, type)
        } catch (e: Exception) {
            android.util.Log.w("MyDesk", "startForeground: ${e.message}")
        }
    }

    private fun buildNotification(id: String, capturing: Boolean, sessions: Int, who: String): Notification {
        val title = "MyDesk · ID " + AppCore.fmtId(id).ifEmpty { "…" }
        val always = AppCore.captureMode == AppCore.MODE_ALWAYS
        val rw = curResumeWho
        val text = when {
            sessions == 0 && rw.isNotEmpty() -> "Waiting for $rw to reconnect…"
            sessions > 0 && capturing -> "Connected: $who"
            sessions > 0 -> "$who connected — tap to share screen"
            !always -> "Ready for connections"
            capturing -> "Waiting for connections"
            else -> "Tap to resume sharing"
        }
        val wantCapture = !capturing && (sessions > 0 || always)
        val pi = PendingIntent.getActivity(this, 1, openIntent(wantCapture), PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        val stop = PendingIntent.getService(
            this, 2, Intent(this, HostService::class.java).setAction(ACTION_STOP),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )
        return NotificationCompat.Builder(this, AppCore.CH_HOST)
            .setSmallIcon(R.drawable.ic_stat)
            .setContentTitle(title)
            .setContentText(text)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setCategory(NotificationCompat.CATEGORY_SERVICE)
            .setContentIntent(pi)
            .addAction(0, "Stop hosting", stop)
            .build()
    }

    private fun openIntent(resumeCapture: Boolean): Intent =
        Intent(this, MainActivity::class.java)
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP)
            .putExtra(MainActivity.EXTRA_RESUME_CAPTURE, resumeCapture)
            .putExtra(MainActivity.EXTRA_RESUME_TOKEN, AppCore.resumeToken)

    /** Connect mode: someone just connected and nothing is captured; get the user to grant the projection. */
    private fun askForCapture(who: String) {
        if (AppCore.activityResumed) {
            AppCore.fire("needCapture")
            return
        }
        val nmc = NotificationManagerCompat.from(this)
        if (!nmc.areNotificationsEnabled()) return
        val pi = PendingIntent.getActivity(this, 3, openIntent(true), PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        val n = NotificationCompat.Builder(this, AppCore.CH_REQUESTS)
            .setSmallIcon(R.drawable.ic_stat)
            .setContentTitle("MyDesk")
            .setContentText("$who connected — tap to share your screen")
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .setCategory(NotificationCompat.CATEGORY_CALL)
            .setContentIntent(pi)
            .setAutoCancel(true)
            .build()
        synchronized(notifLock) {
            if (!active()) return
            try { nmc.notify(TAP_NOTIF_ID, n) } catch (_: SecurityException) {}
        }
    }

    /** Connect mode, no sessions left: drop the projection and its foreground-service type. */
    private fun stopIdleCapture() {
        AppCore.capturer.onStopped = null
        AppCore.capturer.stop()
        mainHandler.post {
            if (active()) {
                goForeground(withProjection = false)
                AppCore.fire("changed")
            }
        }
    }

    /** Re-read host state off the main thread; update notification and wake lock. */
    @Synchronized
    private fun refresh() {
        if (!active()) return
        AppCore.io.execute {
            if (!active()) return@execute
            try {
                val st = JSONObject(AppCore.host.stateJson())
                val sessions = st.optJSONArray("sessions")
                val n = sessions?.length() ?: 0
                val who = if (n > 0) sessions!!.getJSONObject(0).optString("name") else ""
                val id = st.optString("id")
                val resuming = st.optInt("resuming")
                val allResumed = n > 0 && (0 until n).all { sessions!!.getJSONObject(it).optBoolean("resumed") }
                val resumeWho = if (n == 0 && resuming > 0) st.optString("resuming_name") else ""
                curId = id; curSessions = n; curWho = who; curResumeWho = resumeWho
                var capturing = AppCore.capturer.active
                val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
                if (AppCore.captureMode == AppCore.MODE_CONNECT) {
                    // a dropped session that may still resume keeps the projection alive (core calls changed() on expiry)
                    if (n == 0 && capturing && resuming == 0) {
                        stopIdleCapture()
                        capturing = false
                    } else if (n > 0 && prevSessions == 0 && capturing && prevResuming > 0 && !allResumed) {
                        // the projection was kept alive for a resume only; a fresh connect needs consent again
                        stopIdleCapture()
                        capturing = false
                        askForCapture(who)
                    } else if (n > 0 && prevSessions == 0 && !capturing) {
                        askForCapture(who)
                    }
                }
                if (n == 0 || capturing) nm.cancel(TAP_NOTIF_ID)
                prevSessions = n
                prevResuming = resuming
                val key = "$id|$capturing|$n|$who|${AppCore.captureMode}|$resuming|$resumeWho"
                if (n > 0 || resuming > 0) acquireWake() else releaseWake()
                if (key != lastNotif) {
                    synchronized(notifLock) {
                        if (!active()) return@execute
                        lastNotif = key
                        nm.notify(NOTIF_ID, buildNotification(id, capturing, n, who))
                    }
                }
            } catch (_: Exception) {}
        }
    }

    @Synchronized
    private fun acquireWake() {
        if (wake?.isHeld == true) return
        val pm = getSystemService(PowerManager::class.java)
        wake = pm.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "MyDesk:session").apply {
            setReferenceCounted(false)
            acquire(6 * 60 * 60 * 1000L)
        }
    }

    @Synchronized
    private fun releaseWake() {
        try { if (wake?.isHeld == true) wake?.release() } catch (_: Exception) {}
        wake = null
    }

    companion object {
        const val ACTION_START = "com.mydesk.app.START"
        const val ACTION_STOP = "com.mydesk.app.STOP"
        const val ACTION_PROJECTION = "com.mydesk.app.PROJECTION"
        const val EXTRA_CODE = "code"
        const val EXTRA_DATA = "data"
        const val NOTIF_ID = 1
        const val TAP_NOTIF_ID = 3
        @Volatile var running = false
    }
}
