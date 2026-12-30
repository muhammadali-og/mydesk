package com.mydesk.app

import android.app.Application
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.SharedPreferences
import android.net.Uri
import android.os.Build
import android.provider.Settings
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import com.mydesk.core.ClipText
import com.mydesk.core.ClipboardSink
import com.mydesk.core.HostUi
import com.mydesk.core.MyDeskHost
import com.mydesk.core.Store
import org.json.JSONObject
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicInteger

class MyDeskApp : Application() {
    override fun onCreate() {
        super.onCreate()
        AppCore.init(this)
    }
}

class PrefsStore(private val sp: SharedPreferences) : Store {
    override fun get(k: String): String? = sp.getString(k, null)
    override fun put(k: String, v: String?) {
        sp.edit().apply { if (v == null) remove(k) else putString(k, v) }.apply()
    }
}

/** Process-wide wiring shared by the activity, the foreground service and the notification receivers. */
object AppCore {
    /** Per-process secret carried by our own notification PendingIntent; gates MainActivity.EXTRA_RESUME_CAPTURE. */
    val resumeToken: String = java.util.UUID.randomUUID().toString()
    const val CH_HOST = "host"
    const val SUN = 0xFFFFC21A.toInt() // the yellow that means "on"
    const val CH_REQUESTS = "requests"
    const val MODE_CONNECT = "connect"
    const val MODE_ALWAYS = "always"
    const val CHAT_NOTIF_ID = 7
    private const val ASK_BASE = 1000
    private const val CONTROL_HELP = "https://github.com/muhammadali-og/mydesk#control-this-phone"

    lateinit var app: Context
        private set
    val io = Executors.newCachedThreadPool { r -> Thread(r, "mydesk-app").apply { isDaemon = true } }

    val store: Store by lazy { PrefsStore(app.getSharedPreferences("mydesk", Context.MODE_PRIVATE)) }
    val capturer: ScreenCapturer by lazy { ScreenCapturer(app) }
    val input: AccessibilityInput by lazy { AccessibilityInput(capturer) }
    val folders: SafStore by lazy { SafStore(app) }

    /** Event listeners: type is "changed" or "request". Called from arbitrary threads. */
    val listeners = CopyOnWriteArrayList<(String) -> Unit>()
    private val asks = ConcurrentHashMap<Int, (String) -> Unit>()
    private val askSeq = AtomicInteger(ASK_BASE)

    @Volatile var activityResumed = false

    /** The owner said no to the last question to capture the screen: don't ask again by ourselves until a capture has ended. */
    @Volatile var captureDeclined = false

    private val ui = object : HostUi {
        override fun askUser(name: String, ip: String, answer: (String) -> Unit) {
            val nid = askSeq.incrementAndGet()
            asks[nid] = answer
            fire("request")
            postAskNotification(nid, name, ip)
        }

        override fun changed() {
            fire("changed")
            if (asks.isNotEmpty()) io.execute { clearStaleAsks() }
        }

        override fun log(s: String) { android.util.Log.d("MyDesk", s) }

        override fun notice(title: String, text: String) = postNotice(title, text)

        override fun chat(name: String, text: String) { if (!activityResumed) postNotice("Message from $name", text, CHAT_NOTIF_ID) }
    }

    val host: MyDeskHost by lazy {
        MyDeskHost(
            store = store,
            identity = KeystoreIdentity(),
            rtc = WebRtcFactory(app, capturer),
            screen = capturer,
            jpeg = capturer,
            input = input,
            clipboard = ClipSink(app),
            ui = ui,
            deviceName = { deviceName() },
        ).also {
            it.files = folders
            it.sysinfo = { deviceFacts(app, capturer) }
            it.soundSupported = Build.VERSION.SDK_INT >= 29
        }
    }

    fun init(ctx: Application) {
        app = ctx
        val nm = ctx.getSystemService(NotificationManager::class.java)
        nm.createNotificationChannel(NotificationChannel(CH_HOST, ctx.getString(R.string.ch_host), NotificationManager.IMPORTANCE_LOW))
        nm.createNotificationChannel(NotificationChannel(CH_REQUESTS, ctx.getString(R.string.ch_requests), NotificationManager.IMPORTANCE_HIGH))
        Updater.start()
    }

    fun deviceName(): String =
        store.get("device_name")?.takeIf { it.isNotBlank() } ?: "${Build.MANUFACTURER} ${Build.MODEL}".trim()

    var hostingEnabled: Boolean
        get() = store.get("hosting") == "1"
        set(v) = store.put("hosting", if (v) "1" else null)

    /** "connect" (default): capture only while someone is connected. "always": keep one projection alive while hosting. */
    var captureMode: String
        get() = if (store.get("capture_mode") == MODE_ALWAYS) MODE_ALWAYS else MODE_CONNECT
        set(v) = store.put("capture_mode", v)

    fun fire(type: String) {
        for (l in listeners) try { l(type) } catch (_: Exception) {}
    }

    fun fmtId(id: String): String {
        val d = id.filter { it.isDigit() }
        if (d.isEmpty()) return ""
        return d.substring(0, 1) + " " + d.substring(1).chunked(3).joinToString(" ")
    }

    fun openApp(): PendingIntent = PendingIntent.getActivity(
        app, 0, Intent(app, MainActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP),
        PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
    )

    /** Where the owner lets others control this phone; for an APK that can't, how to get the other one. */
    fun controlSettings(): Intent =
        if (CONTROLLABLE) Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS) else Intent(Intent.ACTION_VIEW, Uri.parse(CONTROL_HELP))

    /** Whether the owner gets to see a request while MyDesk is closed. */
    fun requestsShown(): Boolean = NotificationManagerCompat.from(app).let {
        it.areNotificationsEnabled() && it.getNotificationChannel(CH_REQUESTS)?.importance != NotificationManager.IMPORTANCE_NONE
    }

    /** One with an [id] of its own replaces the last. */
    fun postNotice(title: String, text: String, id: Int = askSeq.incrementAndGet()) {
        if (!NotificationManagerCompat.from(app).areNotificationsEnabled()) return
        val n = NotificationCompat.Builder(app, CH_REQUESTS)
            .setSmallIcon(R.drawable.ic_stat)
            .setContentTitle(title)
            .setContentText(text)
            .setStyle(NotificationCompat.BigTextStyle().bigText(text))
            .setContentIntent(openApp())
            .setAutoCancel(true)
            .build()
        try { NotificationManagerCompat.from(app).notify(id, n) } catch (_: SecurityException) {}
    }

    // ---------------------------------------------------------------- accept prompt notification

    private fun postAskNotification(nid: Int, name: String, ip: String) {
        if (!NotificationManagerCompat.from(app).areNotificationsEnabled()) return
        fun act(label: String, action: String, req: Int): NotificationCompat.Action {
            val i = Intent(app, AskReceiver::class.java).setAction(AskReceiver.ACTION)
                .putExtra(AskReceiver.EXTRA_NID, nid).putExtra(AskReceiver.EXTRA_ANSWER, action)
            val pi = PendingIntent.getBroadcast(app, nid * 4 + req, i, PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
            return NotificationCompat.Action.Builder(0, label, pi).setAuthenticationRequired(action != "reject").build()
        }
        val open = openApp()
        val text = "$name wants to connect" + if (ip.isNotEmpty() && ip != "p2p") " ($ip)" else ""
        val b = NotificationCompat.Builder(app, CH_REQUESTS)
            .setSmallIcon(R.drawable.ic_stat)
            .setContentTitle("Incoming connection request")
            .setContentText(text)
            .setStyle(NotificationCompat.BigTextStyle().bigText("$text\nOnly allow someone you know. A bank or Microsoft never asks for this."))
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .setCategory(NotificationCompat.CATEGORY_CALL)
            .setContentIntent(open)
            .setTimeoutAfter(30_000)
            .setAutoCancel(true)
        // before Android 12 a button can't ask to unlock the phone first: the question in the app is behind the lock screen
        if (Build.VERSION.SDK_INT < 31) b.addAction(0, "Open to answer", open)
        else b.addAction(act("Accept", "accept", 0)).addAction(act("View only", "view", 1))
        b.addAction(act("Reject", "reject", 2))
        try { NotificationManagerCompat.from(app).notify(nid, b.build()) } catch (_: SecurityException) {}
    }

    fun answerAsk(nid: Int, action: String) {
        asks.remove(nid)?.invoke(action)
        NotificationManagerCompat.from(app).cancel(nid)
    }

    private fun clearStaleAsks() {
        val pending = try { JSONObject(host.stateJson()).optJSONArray("pending")?.length() ?: 0 } catch (_: Exception) { return }
        if (pending == 0) {
            for (nid in asks.keys.toList()) {
                asks.remove(nid)
                NotificationManagerCompat.from(app).cancel(nid)
            }
        }
    }
}

private class ClipSink(private val ctx: Context) : ClipboardSink {
    private val cm get() = ctx.getSystemService(ClipboardManager::class.java)

    override fun get(): ClipText {
        // Android 10 and later tell only the app in front what was copied
        if (Build.VERSION.SDK_INT >= 29 && !AppCore.activityResumed) return ClipText("", "MyDesk must be open on that phone to share its clipboard.")
        val item = cm.primaryClip?.takeIf { it.itemCount > 0 }?.getItemAt(0) ?: return ClipText("")
        val text = item.text?.toString().orEmpty()
        return ClipText(text, if (text.isEmpty() && item.uri != null) "A picture or file was copied on that phone. Only text can be sent from its clipboard." else "")
    }

    override fun set(text: String) = cm.setPrimaryClip(ClipData.newPlainText("MyDesk", text))
}
