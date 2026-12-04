package com.mydesk.app

import android.app.Notification
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.os.IBinder
import android.os.PowerManager
import androidx.core.app.NotificationCompat
import androidx.core.app.ServiceCompat
import org.json.JSONObject

/** Foreground service that keeps MyDeskHost listening while the UI is closed. */
class HostService : Service() {
    private var wake: PowerManager.WakeLock? = null
    private val listener: (String) -> Unit = { refresh() }
    @Volatile private var lastNotif = ""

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
            AppCore.capturer.onStopped = { stopHosting() }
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
        AppCore.hostingEnabled = false
        AppCore.capturer.onStopped = null
        AppCore.capturer.stop()
        AppCore.io.execute { try { AppCore.host.stop() } catch (_: Exception) {} }
        releaseWake()
        ServiceCompat.stopForeground(this, ServiceCompat.STOP_FOREGROUND_REMOVE)
        stopSelf()
        AppCore.fire("changed")
    }

    override fun onDestroy() {
        running = false
        AppCore.listeners.remove(listener)
        AppCore.capturer.onStopped = null
        AppCore.capturer.stop()
        AppCore.io.execute { try { AppCore.host.stop() } catch (_: Exception) {} }
        releaseWake()
        AppCore.fire("changed")
        super.onDestroy()
    }

    // ---------------------------------------------------------------- foreground + notification

    private fun goForeground(withProjection: Boolean) {
        val n = buildNotification(AppCore.store.get("cached_id").orEmpty(), AppCore.capturer.active || withProjection, 0, "")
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
        val title = "MyDesk · ID " + (AppCore.fmtId(id).ifEmpty { "…" }) + " · Sharing " + if (capturing) "on" else "off"
        val text = when {
            sessions > 0 -> "Connected: $who"
            !capturing -> "Tap to resume sharing"
            else -> "Waiting for connections"
        }
        val open = Intent(this, MainActivity::class.java)
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP)
            .putExtra(MainActivity.EXTRA_RESUME_CAPTURE, !capturing)
            .putExtra(MainActivity.EXTRA_RESUME_TOKEN, AppCore.resumeToken)
        val pi = PendingIntent.getActivity(this, 1, open, PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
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
            .addAction(0, "Stop sharing", stop)
            .build()
    }

    /** Re-read host state off the main thread; update notification and wake lock. */
    @Synchronized
    private fun refresh() {
        if (!running) return
        AppCore.io.execute {
            try {
                val st = JSONObject(AppCore.host.stateJson())
                val sessions = st.optJSONArray("sessions")
                val n = sessions?.length() ?: 0
                val who = if (n > 0) sessions!!.getJSONObject(0).optString("name") else ""
                val id = st.optString("id")
                val capturing = AppCore.capturer.active
                val key = "$id|$capturing|$n|$who"
                if (n > 0) acquireWake() else releaseWake()
                if (key != lastNotif) {
                    lastNotif = key
                    val nm = getSystemService(Context.NOTIFICATION_SERVICE) as android.app.NotificationManager
                    nm.notify(NOTIF_ID, buildNotification(id, capturing, n, who))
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
        @Volatile var running = false
    }
}
