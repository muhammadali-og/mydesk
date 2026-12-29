package com.mydesk.app

import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.content.pm.ServiceInfo
import android.media.projection.MediaProjectionManager
import android.net.wifi.WifiManager
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.IBinder
import android.os.PowerManager
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.app.ServiceCompat
import androidx.core.content.ContextCompat
import org.json.JSONObject
import java.util.concurrent.ConcurrentHashMap

/** Foreground service that keeps MyDeskHost listening while the UI is closed. */
class HostService : Service() {
    private var wake: PowerManager.WakeLock? = null
    private var lit: PowerManager.WakeLock? = null
    private var wifi: WifiManager.WifiLock? = null
    private val listener: (String) -> Unit = { refresh() }
    @Volatile private var lastNotif = ""
    @Volatile private var stopping = false
    private val notifLock = Any()
    private val inTurn = Any()
    private val mainHandler = Handler(Looper.getMainLooper())
    private val askedControl = ConcurrentHashMap.newKeySet<String>() // sessions askForControl was called for
    private var prevSessions = 0
    private var prevResuming = 0
    @Volatile private var curId = ""
    @Volatile private var curSessions = 0
    @Volatile private var curWho = ""
    @Volatile private var curResumeWho = ""

    /** Android 15 ends a screen capture when the phone locks, and only its user can allow the next one: ask when they are back. */
    private val unlocked = object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) {
            if (!active() || AppCore.capturer.active || AppCore.captureDeclined) return
            if (curSessions > 0) askForCapture("Connected: $curWho — tap to share your screen")
            else if (AppCore.captureMode == AppCore.MODE_ALWAYS) askForCapture("Screen sharing stopped — tap to allow it again")
        }
    }

    private fun active() = running && !stopping && AppCore.hostingEnabled

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        running = true
        AppCore.listeners.add(listener)
        // exported: the lock screen (SystemUI) sends it, not the system itself. No other app can: it is a protected broadcast.
        ContextCompat.registerReceiver(this, unlocked, IntentFilter(Intent.ACTION_USER_PRESENT), ContextCompat.RECEIVER_EXPORTED)
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_STOP -> {
                stopHosting()
                return START_NOT_STICKY
            }
            ACTION_END -> {
                if (!AppCore.hostingEnabled) {
                    stopSelf()
                    return START_NOT_STICKY
                }
                AppCore.io.execute { AppCore.host.endSessions() }
                return START_STICKY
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

    /**
     * MyDesk was swiped away from the recent apps: whoever does that expects it to be over. Hosting stays on, and
     * [refresh] stops the capture once the sessions are gone. "Always" is for phones nobody sits at.
     */
    override fun onTaskRemoved(rootIntent: Intent?) {
        if (AppCore.captureMode == AppCore.MODE_CONNECT) AppCore.io.execute { AppCore.host.endSessions() }
    }

    private fun attachProjection(code: Int, data: Intent?) {
        if (data == null || code != android.app.Activity.RESULT_OK) {
            goForeground(withProjection = false)
            return
        }
        try {
            val mpm = getSystemService(MediaProjectionManager::class.java)
            val p = mpm.getMediaProjection(code, data)
            // the phone was locked, or its user stopped the capture: keep listening, the notification offers to resume
            AppCore.capturer.onStopped = {
                AppCore.captureDeclined = false
                goForeground(withProjection = false)
                AppCore.fire("changed")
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
        nm.cancel(CONTROL_NOTIF_ID)
    }

    override fun onDestroy() {
        synchronized(notifLock) { stopping = true }
        running = false
        unregisterReceiver(unlocked)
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

    private var since = 0L // the first visitor of now came

    private fun buildNotification(id: String, capturing: Boolean, sessions: Int, who: String): Notification {
        val always = AppCore.captureMode == AppCore.MODE_ALWAYS
        val rw = curResumeWho
        val someone = if (sessions > 1) "$sessions devices are connected" else "Someone is connected"
        // As on the page: a name that a stranger chose never begins the sentence.
        val (title, text) = when {
            sessions == 0 && rw.isNotEmpty() -> "The connection was lost" to "Waiting for $rw to come back"
            sessions > 0 && capturing -> "$someone and sees this phone" to who
            sessions > 0 -> "$someone and waits for the picture" to "Tap to show this screen to $who"
            !always || capturing -> "This phone can be reached" to "Nobody is connected"
            else -> "This screen is not shared now" to "Tap to share it again"
        }
        if (sessions == 0) since = 0 else if (since == 0L) since = System.currentTimeMillis()
        val wantCapture = !capturing && (sessions > 0 || always)
        val pi = PendingIntent.getActivity(this, 1, openIntent(wantCapture), PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        fun service(req: Int, action: String) = PendingIntent.getService(
            this, req, Intent(this, HostService::class.java).setAction(action), PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )
        return NotificationCompat.Builder(this, AppCore.CH_HOST)
            .setSmallIcon(R.drawable.ic_stat)
            .setContentTitle(title)
            .setContentText(text)
            .setStyle(NotificationCompat.BigTextStyle().bigText(text)) // all the names
            .setSubText(AppCore.fmtId(id).ifEmpty { null }?.let { "ID $it" })
            .setColor(AppCore.SUN)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setCategory(NotificationCompat.CATEGORY_SERVICE)
            .setContentIntent(pi)
            .setShowWhen(sessions > 0).setUsesChronometer(sessions > 0).setWhen(since) // how long already
            .apply { if (sessions > 0) addAction(0, "Disconnect", service(5, ACTION_END)) }
            .addAction(0, "Stop sharing", service(2, ACTION_STOP))
            .build()
    }

    private fun openIntent(resumeCapture: Boolean): Intent =
        Intent(this, MainActivity::class.java)
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP)
            .putExtra(MainActivity.EXTRA_RESUME_CAPTURE, resumeCapture)
            .putExtra(MainActivity.EXTRA_RESUME_TOKEN, AppCore.resumeToken)

    /** Nothing is captured but it is needed; get the user to grant the projection. */
    private fun askForCapture(text: String) {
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
            .setContentText(text)
            .setOnlyAlertOnce(true)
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

    /** Someone may control this phone, but its user has not switched the accessibility service on. */
    private fun askForControl(name: String) {
        val nmc = NotificationManagerCompat.from(this)
        if (!nmc.areNotificationsEnabled()) return
        val text = "$name can only watch. To let them control this phone, switch on MyDesk under Accessibility."
        val pi = PendingIntent.getActivity(
            this, 4, AppCore.controlSettings().addFlags(Intent.FLAG_ACTIVITY_NEW_TASK), PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )
        val n = NotificationCompat.Builder(this, AppCore.CH_REQUESTS)
            .setSmallIcon(R.drawable.ic_stat)
            .setContentTitle("MyDesk")
            .setContentText(text)
            .setStyle(NotificationCompat.BigTextStyle().bigText(text))
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .setContentIntent(pi)
            .setAutoCancel(true)
            .build()
        synchronized(notifLock) {
            if (!active()) return
            try { nmc.notify(CONTROL_NOTIF_ID, n) } catch (_: SecurityException) {}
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
            try { synchronized(inTurn) { // or an older state, handled last, takes the wake locks again after the session
                val st = JSONObject(AppCore.host.stateJson())
                val sessions = st.optJSONArray("sessions")
                val n = sessions?.length() ?: 0
                val who = (0 until n).joinToString(", ") { sessions!!.getJSONObject(it).optString("name") }
                val id = st.optString("id")
                val resuming = st.optInt("resuming")
                val allResumed = n > 0 && (0 until n).all { sessions!!.getJSONObject(it).optBoolean("resumed") }
                val resumeWho = if (n == 0 && resuming > 0) st.optString("resuming_name") else ""
                curId = id; curSessions = n; curWho = who; curResumeWho = resumeWho
                var capturing = AppCore.capturer.active
                val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
                val connect = AppCore.captureMode == AppCore.MODE_CONNECT
                // a dropped session that may still resume keeps the projection alive (core calls changed() on expiry)
                if (connect && n == 0 && capturing && resuming == 0) {
                    stopIdleCapture()
                    capturing = false
                } else if (connect && n > 0 && prevSessions == 0 && capturing && prevResuming > 0 && !allResumed) {
                    // the projection was kept alive for a resume only; a fresh connect needs consent again
                    stopIdleCapture()
                    capturing = false
                }
                if (n > 0 && prevSessions == 0 && !capturing) {
                    nm.cancel(TAP_NOTIF_ID) // one that is still there would be updated without a sound
                    askForCapture("$who connected — tap to share your screen")
                }
                if (capturing || (n == 0 && (connect || prevSessions > 0))) nm.cancel(TAP_NOTIF_ID)
                val watching = if (!CONTROLLABLE || AppCore.input.available()) emptyList()
                    else (0 until n).map { sessions!!.getJSONObject(it) }.filter { it.getJSONObject("perm").optBoolean("input") }
                if (watching.isEmpty()) nm.cancel(CONTROL_NOTIF_ID)
                // a resumed session was asked for before the connection dropped
                else watching.firstOrNull { askedControl.add(it.getString("sid")) && !it.optBoolean("resumed") }?.let { askForControl(it.optString("name")) }
                prevSessions = n
                prevResuming = resuming
                val key = "$id|$capturing|$n|$who|${AppCore.captureMode}|$resuming|$resumeWho"
                if (n > 0 || resuming > 0) acquireWake() else releaseWake()
                keepLit((n > 0 || resuming > 0) && capturing) // let go during a short break, the screen would go dark at once
                if (key != lastNotif) {
                    synchronized(notifLock) {
                        if (!active()) return@execute
                        lastNotif = key
                        nm.notify(NOTIF_ID, buildNotification(id, capturing, n, who))
                    }
                }
            } } catch (_: Exception) {}
        }
    }

    @Synchronized
    private fun acquireWake() {
        if (!active() || wake?.isHeld == true) return
        val pm = getSystemService(PowerManager::class.java)
        wake = pm.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "MyDesk:session").apply {
            setReferenceCounted(false)
            acquire(6 * 60 * 60 * 1000L)
        }
        // without it Wi-Fi naps between packets, and what the viewer does arrives up to 0.1 s late
        @Suppress("DEPRECATION")
        wifi = applicationContext.getSystemService(WifiManager::class.java)?.createWifiLock(WifiManager.WIFI_MODE_FULL_HIGH_PERF, "MyDesk:session")?.apply {
            setReferenceCounted(false)
            acquire()
        }
    }

    /** The screen stays on, dimmed, while someone watches it: a dark phone shows nothing, and locked it ends the capture on Android 15. */
    @Synchronized
    private fun keepLit(on: Boolean) {
        if (!on || !active()) {
            lit?.release()
            lit = null
        } else if (lit?.isHeld != true) {
            @Suppress("DEPRECATION") // the flag that replaces it needs a window
            lit = getSystemService(PowerManager::class.java).newWakeLock(PowerManager.SCREEN_DIM_WAKE_LOCK or PowerManager.ON_AFTER_RELEASE, "MyDesk:watched").apply {
                setReferenceCounted(false)
                acquire(6 * 60 * 60 * 1000L)
            }
        }
    }

    @Synchronized
    private fun releaseWake() {
        keepLit(false)
        try { if (wake?.isHeld == true) wake?.release() } catch (_: Exception) {}
        wake = null
        try { wifi?.release() } catch (_: Exception) {}
        wifi = null
    }

    companion object {
        const val ACTION_START = "com.mydesk.app.START"
        const val ACTION_STOP = "com.mydesk.app.STOP"
        const val ACTION_END = "com.mydesk.app.END"
        const val ACTION_PROJECTION = "com.mydesk.app.PROJECTION"
        const val EXTRA_CODE = "code"
        const val EXTRA_DATA = "data"
        const val NOTIF_ID = 1
        const val TAP_NOTIF_ID = 3
        const val CONTROL_NOTIF_ID = 4
        @Volatile var running = false
    }
}
