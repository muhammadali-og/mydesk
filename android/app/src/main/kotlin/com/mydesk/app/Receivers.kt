package com.mydesk.app

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import androidx.core.content.ContextCompat

class AskReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != ACTION) return
        val nid = intent.getIntExtra(EXTRA_NID, -1)
        val ans = intent.getStringExtra(EXTRA_ANSWER) ?: "reject"
        val safe = if (ans == "accept" || ans == "view") ans else "reject"
        val pr = goAsync()
        AppCore.io.execute {
            try { AppCore.answerAsk(nid, safe) } finally { pr.finish() }
        }
    }

    companion object {
        const val ACTION = "com.mydesk.app.ASK"
        const val EXTRA_NID = "nid"
        const val EXTRA_ANSWER = "answer"
    }
}

/** Restart the listening service after a reboot or an app update if sharing was enabled. Projection needs fresh consent. */
class BootReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != Intent.ACTION_BOOT_COMPLETED && intent.action != Intent.ACTION_MY_PACKAGE_REPLACED) return
        if (!AppCore.hostingEnabled) return
        try {
            ContextCompat.startForegroundService(context, Intent(context, HostService::class.java).setAction(HostService.ACTION_START))
        } catch (e: Exception) {
            android.util.Log.w("MyDesk", "boot start failed: ${e.message}")
        }
    }
}
