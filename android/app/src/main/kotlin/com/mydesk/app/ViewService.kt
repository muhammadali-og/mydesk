package com.mydesk.app

import android.app.Service
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.Build
import android.os.IBinder
import androidx.core.app.NotificationCompat
import androidx.core.app.ServiceCompat

/**
 * Runs while this phone shows another device: without it Android freezes MyDesk behind other apps and the connection drops.
 * Only ever started with startService: after startForegroundService a session that ends at once would crash the app.
 */
class ViewService : Service() {
    private val since = System.currentTimeMillis()

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val n = NotificationCompat.Builder(this, AppCore.CH_HOST)
            .setSmallIcon(R.drawable.ic_stat)
            .setContentTitle("Connected to " + intent?.getStringExtra(EXTRA_NAME).orEmpty().ifBlank { "a device" })
            .setContentText("Tap to return.")
            .setColor(AppCore.SUN)
            .setUsesChronometer(true).setWhen(since)
            .setOngoing(true)
            .setCategory(NotificationCompat.CATEGORY_SERVICE)
            .setContentIntent(AppCore.openApp())
            .build()
        val type = if (Build.VERSION.SDK_INT >= 34) ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE else 0
        try { ServiceCompat.startForeground(this, NOTIF_ID, n, type) } catch (e: Exception) {
            android.util.Log.w("MyDesk", "view service: ${e.message}") // MyDesk went to the back meanwhile; its next onResume starts this again
            stopSelf()
        }
        return START_NOT_STICKY
    }

    companion object {
        const val EXTRA_NAME = "name"
        private const val NOTIF_ID = 6
    }
}
