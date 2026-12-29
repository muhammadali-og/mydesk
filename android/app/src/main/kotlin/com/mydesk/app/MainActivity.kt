package com.mydesk.app

import android.Manifest
import android.annotation.SuppressLint
import android.app.Activity
import android.app.NotificationManager
import android.content.ActivityNotFoundException
import android.content.ClipData
import android.content.ClipDescription
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.pm.ActivityInfo
import android.content.pm.PackageManager
import android.content.res.Configuration
import android.media.AudioManager
import android.media.projection.MediaProjectionConfig
import android.media.projection.MediaProjectionManager
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.PowerManager
import android.provider.Settings
import android.util.Base64
import android.view.ViewGroup
import android.view.WindowManager
import android.webkit.JavascriptInterface
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import android.webkit.WebResourceRequest
import android.webkit.WebResourceResponse
import android.webkit.WebSettings
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.FrameLayout
import androidx.activity.OnBackPressedCallback
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.ContextCompat
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsControllerCompat
import androidx.core.view.WindowInsetsCompat
import androidx.webkit.WebViewAssetLoader
import com.mydesk.core.MyDeskHost
import org.json.JSONObject

class MainActivity : AppCompatActivity() {
    private lateinit var web: WebView
    private var night = false // a session is on the screen: dark whatever the phone's theme
    private var chooserCb: ValueCallback<Array<Uri>>? = null
    private var pushPending = false

    /** True while the system capture prompt is open (main thread only); a second prompt would orphan the first answer. */
    private var askingCapture = false
    private val capture = registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { r ->
        askingCapture = false
        AppCore.captureDeclined = r.resultCode != Activity.RESULT_OK
        if (r.resultCode == Activity.RESULT_OK && r.data != null) {
            val i = Intent(this, HostService::class.java).setAction(HostService.ACTION_PROJECTION)
                .putExtra(HostService.EXTRA_CODE, r.resultCode).putExtra(HostService.EXTRA_DATA, r.data)
            ContextCompat.startForegroundService(this, i)
        }
        AppCore.fire("changed")
    }
    private val notifPerm = registerForActivityResult(ActivityResultContracts.RequestPermission()) { }
    private var askingSound = false
    private var captureAfterSound = false
    private val soundPerm = registerForActivityResult(ActivityResultContracts.RequestPermission()) {
        askingSound = false
        if (captureAfterSound) {
            captureAfterSound = false
            requestCapture()
        }
        AppCore.fire("changed")
    }
    private val downloads by lazy { Downloads(applicationContext) }
    private enum class Asked { NO, WAITING, REFUSED }
    @Volatile private var askedStorage = Asked.NO // before Android 10: the permission to write into Downloads
    private val storagePerm = registerForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
        askedStorage = if (granted) Asked.NO else Asked.REFUSED
    }
    private val folderPicker = registerForActivityResult(ActivityResultContracts.OpenDocumentTree()) { uri ->
        if (uri != null) AppCore.io.execute {
            try {
                AppCore.folders.add(uri)
                AppCore.host.foldersChanged()
            } catch (e: Exception) {
                android.util.Log.w("MyDesk", "folder: ${e.message}")
            }
        }
    }
    private val chooser = registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { r ->
        val cb = chooserCb
        chooserCb = null
        cb?.onReceiveValue(android.webkit.WebChromeClient.FileChooserParams.parseResult(r.resultCode, r.data))
    }

    private val listener: (String) -> Unit = { t ->
        if (t == "needCapture") runOnUiThread { requestCapture() }
        schedulePush()
    }

    @SuppressLint("SetJavaScriptEnabled")
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        volumeControlStream = AudioManager.STREAM_MUSIC // the volume keys set the sound of the remote device, also while it is silent
        val root = FrameLayout(this)
        web = WebView(this)
        root.addView(web, ViewGroup.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT))
        setContentView(root)
        paintAround()
        ViewCompat.setOnApplyWindowInsetsListener(root) { v, insets ->
            val b = insets.getInsets(WindowInsetsCompat.Type.systemBars() or WindowInsetsCompat.Type.displayCutout() or WindowInsetsCompat.Type.ime())
            v.setPadding(b.left, b.top, b.right, b.bottom)
            WindowInsetsCompat.CONSUMED
        }

        val loader = WebViewAssetLoader.Builder()
            .addPathHandler("/assets/", WebViewAssetLoader.AssetsPathHandler(this))
            .build()
        web.settings.apply {
            javaScriptEnabled = true
            domStorageEnabled = true
            mediaPlaybackRequiresUserGesture = false
            allowFileAccess = false
            allowContentAccess = false
            mixedContentMode = WebSettings.MIXED_CONTENT_NEVER_ALLOW
        }
        web.webViewClient = object : WebViewClient() {
            override fun onPageStarted(view: WebView, url: String?, favicon: android.graphics.Bitmap?) {
                requestedOrientation = ActivityInfo.SCREEN_ORIENTATION_UNSPECIFIED // a reload ends the session that turned the screen
                AppCore.io.execute { downloads.dropAll() }
            }

            override fun shouldInterceptRequest(view: WebView, request: WebResourceRequest): WebResourceResponse? =
                loader.shouldInterceptRequest(request.url) ?: run {
                    val u = request.url
                    // WebSocket (wss/ws) isn't routed through here; block any other http(s) fetch to a foreign origin
                    if ((u.scheme == "https" || u.scheme == "http") && !isAssetOrigin(u)) {
                        WebResourceResponse("text/plain", "utf-8", 403, "Forbidden", emptyMap(), java.io.ByteArrayInputStream(ByteArray(0)))
                    } else null
                }

            override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean {
                // only the main frame may navigate, and only within the asset origin; everything else is blocked
                return !(request.isForMainFrame && isAssetOrigin(request.url))
            }
        }
        web.webChromeClient = object : WebChromeClient() {
            // Our own dialogs: the stock ones are titled 'The page at "https://appassets…" says:'
            override fun onJsAlert(view: WebView, url: String, message: String, result: android.webkit.JsResult): Boolean {
                androidx.appcompat.app.AlertDialog.Builder(this@MainActivity).setTitle("MyDesk").setMessage(message)
                    .setPositiveButton(android.R.string.ok) { _, _ -> result.confirm() }
                    .setOnCancelListener { result.confirm() }.show()
                return true
            }

            override fun onJsConfirm(view: WebView, url: String, message: String, result: android.webkit.JsResult): Boolean {
                androidx.appcompat.app.AlertDialog.Builder(this@MainActivity).setTitle("MyDesk").setMessage(message)
                    .setPositiveButton(android.R.string.ok) { _, _ -> result.confirm() }
                    .setNegativeButton(android.R.string.cancel) { _, _ -> result.cancel() }
                    .setOnCancelListener { result.cancel() }.show()
                return true
            }

            override fun onJsPrompt(view: WebView, url: String, message: String, defaultValue: String?, result: android.webkit.JsPromptResult): Boolean {
                val input = android.widget.EditText(this@MainActivity).apply { setText(defaultValue.orEmpty()); setSingleLine() }
                val box = FrameLayout(this@MainActivity).apply {
                    val p = (20 * resources.displayMetrics.density).toInt()
                    setPadding(p, 0, p, 0)
                    addView(input)
                }
                androidx.appcompat.app.AlertDialog.Builder(this@MainActivity).setTitle("MyDesk").setMessage(message).setView(box)
                    .setPositiveButton(android.R.string.ok) { _, _ -> result.confirm(input.text.toString()) }
                    .setNegativeButton(android.R.string.cancel) { _, _ -> result.cancel() }
                    .setOnCancelListener { result.cancel() }.show()
                return true
            }

            override fun onShowFileChooser(w: WebView, cb: ValueCallback<Array<Uri>>, p: FileChooserParams): Boolean {
                chooserCb?.onReceiveValue(null)
                chooserCb = cb
                return try { chooser.launch(p.createIntent()); true } catch (_: Exception) { chooserCb = null; false }
            }
        }
        web.addJavascriptInterface(Bridge(), "MyDeskAndroid")
        web.loadUrl("https://appassets.androidplatform.net/assets/web/index.html")

        onBackPressedDispatcher.addCallback(this, object : OnBackPressedCallback(true) {
            override fun handleOnBackPressed() {
                if (web.canGoBack()) {
                    web.goBack()
                    return
                }
                web.evaluateJavascript(
                    "(function(){try{return !!(window.__mydeskBack && window.__mydeskBack());}catch(e){return false;}})()",
                ) { r -> if (r != "true") moveTaskToBack(true) }
            }
        })

        if (Build.VERSION.SDK_INT >= 33 &&
            ContextCompat.checkSelfPermission(this, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) notifPerm.launch(Manifest.permission.POST_NOTIFICATIONS)
        // opened from its icon with sharing already on, e.g. after an update from a version without sound
        else if (savedInstanceState == null && intent.hasCategory(Intent.CATEGORY_LAUNCHER) && AppCore.hostingEnabled) askSound()

        handleIntent(intent)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        handleIntent(intent)
    }

    private fun isAssetOrigin(u: Uri) = u.scheme == "https" && u.host == WebViewAssetLoader.DEFAULT_DOMAIN && u.port == -1

    private fun handleIntent(i: Intent?) {
        if (i == null) return
        val trusted = i.getStringExtra(EXTRA_RESUME_TOKEN) == AppCore.resumeToken
        i.removeExtra(EXTRA_RESUME_TOKEN)
        if (trusted && i.getBooleanExtra(EXTRA_RESUME_CAPTURE, false)) {
            i.removeExtra(EXTRA_RESUME_CAPTURE)
            web.post { requestCapture() }
        }
    }

    override fun onStart() {
        super.onStart()
        // The capture ended (Android 15 does that when the phone locks) and the owner opens the app: ask once.
        if (AppCore.hostingEnabled && AppCore.captureMode == AppCore.MODE_ALWAYS && !AppCore.captureDeclined) {
            if (askingSound) captureAfterSound = true else requestCapture()
        }
    }

    override fun onResume() {
        super.onResume()
        AppCore.activityResumed = true
        AppCore.listeners.add(listener)
        web.onResume()
        // Sharing was left on but the service isn't running (app updated, or killed by the system): bring it back.
        if (AppCore.hostingEnabled && !HostService.running) setHosting(true)
        Updater.onResume(this)
        schedulePush()
    }

    override fun onPause() {
        AppCore.activityResumed = false
        AppCore.listeners.remove(listener)
        super.onPause()
    }

    override fun onDestroy() {
        AppCore.listeners.remove(listener)
        web.removeJavascriptInterface("MyDeskAndroid")
        AppCore.io.execute { downloads.dropAll() }
        (web.parent as? ViewGroup)?.removeView(web)
        web.destroy()
        super.onDestroy()
    }

    private fun schedulePush() {
        if (pushPending) return
        pushPending = true
        web.postDelayed({
            pushPending = false
            val json = JSONObject().put("type", "changed").toString()
            web.evaluateJavascript("window.__mydeskHostEvent && window.__mydeskHostEvent($json)", null)
        }, 120)
    }

    /**
     * Asks for the permission playback capture needs, if sound is shared. Only from the owner's own taps, never
     * on the way from a remote connection. True while the system's question is open.
     */
    private fun askSound(): Boolean {
        if (askingSound) return true
        if (Build.VERSION.SDK_INT < 29 || !AppCore.host.soundOn ||
            ContextCompat.checkSelfPermission(this, Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED
        ) return false
        askingSound = true
        soundPerm.launch(Manifest.permission.RECORD_AUDIO)
        return true
    }

    fun requestCapture() {
        if (askingCapture || AppCore.capturer.active) return
        askingCapture = true
        val mpm = getSystemService(MediaProjectionManager::class.java)
        val intent = if (Build.VERSION.SDK_INT >= 34) mpm.createScreenCaptureIntent(MediaProjectionConfig.createConfigForDefaultDisplay())
        else mpm.createScreenCaptureIntent()
        try { capture.launch(intent) } catch (e: Exception) {
            askingCapture = false
            android.util.Log.w("MyDesk", "capture prompt failed: ${e.message}")
        }
    }

    /** This phone's clipboard as {seq, text}: seq is the time of the copy, 0 when it is empty. A password only with [all]. */
    private fun readClip(read: Boolean, all: Boolean): String {
        if (!hasWindowFocus()) throw IllegalStateException("MyDesk is not in front") // Android would say it is empty
        val cm = getSystemService(ClipboardManager::class.java)
        val d = cm.primaryClipDescription
        val o = JSONObject().put("seq", d?.timestamp ?: 0L)
        if (read) {
            val secret = d?.extras?.getBoolean(ClipDescription.EXTRA_IS_SENSITIVE) == true
            val item = if (secret && !all) null else cm.primaryClip?.takeIf { it.itemCount > 0 }?.getItemAt(0)
            o.put("text", item?.text?.toString().orEmpty())
        }
        return o.toString()
    }

    /** True while the system's question about Downloads is open; throws when the answer was no. */
    private fun askStorage(): Boolean {
        if (Build.VERSION.SDK_INT >= 29 ||
            ContextCompat.checkSelfPermission(this, Manifest.permission.WRITE_EXTERNAL_STORAGE) == PackageManager.PERMISSION_GRANTED
        ) return false
        when (askedStorage) {
            Asked.REFUSED -> { askedStorage = Asked.NO; throw SecurityException("MyDesk is not allowed to save files on this phone") }
            Asked.NO -> { askedStorage = Asked.WAITING; runOnUiThread { storagePerm.launch(Manifest.permission.WRITE_EXTERNAL_STORAGE) } }
            Asked.WAITING -> {}
        }
        return true
    }

    private fun openPage(i: Intent) = runOnUiThread { try { startActivity(i) } catch (_: ActivityNotFoundException) {} }

    private fun batteryExempt(): Boolean =
        getSystemService(PowerManager::class.java).isIgnoringBatteryOptimizations(packageName)

    /** JS bridge: contract defined by clientweb/hostbridge.js. Runs on a WebView binder thread. */
    private inner class Bridge {
        @JavascriptInterface
        fun getState(): String = try {
            val st = JSONObject(AppCore.host.stateJson())
            st.put(
                "platform",
                JSONObject()
                    .put("capture", AppCore.capturer.active)
                    .put("accessibility", AppCore.input.available())
                    .put("controllable", CONTROLLABLE)
                    .put("hosting", AppCore.hostingEnabled && HostService.running)
                    .put("batteryExempt", batteryExempt())
                    .put("captureMode", AppCore.captureMode),
            )
            Updater.addTo(st)
            st.toString()
        } catch (e: Exception) {
            err(e.message ?: "state unavailable")
        }

        @JavascriptInterface
        fun getChat(since: Double): String = try {
            AppCore.host.chatSince(since.toLong())
        } catch (e: Exception) {
            err(e.message ?: "chat unavailable")
        }

        @JavascriptInterface
        fun call(method: String, jsonArgs: String): String = try {
            val a = if (jsonArgs.isBlank()) JSONObject() else JSONObject(jsonArgs)
            dispatch(method, a)
        } catch (e: Exception) {
            err(e.message ?: e.javaClass.simpleName)
        }

        private fun ok() = """{"ok":true}"""
        private fun err(m: String) = JSONObject().put("error", m).toString()
        private fun bool(b: Boolean, m: String) = if (b) ok() else err(m)
        /** null error message = success. */
        private fun result(error: String?) = if (error == null) ok() else err(error)

        /** Optional boolean argument; present but not a boolean is an error. */
        private fun boolArg(a: JSONObject, k: String): Boolean? {
            if (!a.has(k) || a.isNull(k)) return null
            return a.get(k) as? Boolean ?: throw IllegalArgumentException("invalid $k")
        }

        /** Optional integer argument; present but not an integral number is an error. */
        private fun intArg(a: JSONObject, k: String): Int? {
            if (!a.has(k) || a.isNull(k)) return null
            val v = a.get(k) as? Number ?: throw IllegalArgumentException("invalid $k")
            val d = v.toDouble()
            if (d != Math.floor(d) || d < Int.MIN_VALUE || d > Int.MAX_VALUE) throw IllegalArgumentException("invalid $k")
            return d.toInt()
        }

        private fun dispatch(method: String, a: JSONObject): String {
            val host = AppCore.host
            return when (method) {
                "sendChat" -> bool(host.sendChat(a.getString("sid"), a.getString("text")), "no such session")
                "setPassword" -> { host.setPassword(a.getString("password")); ok() }
                "saveSettings" -> {
                    // validate everything before applying anything
                    val trustOn = boolArg(a, "trust_enabled")
                    val remember = boolArg(a, "trust_remember")
                    val rememberDays = intArg(a, "trust_remember_days")
                    if (rememberDays != null && rememberDays !in MyDeskHost.REMEMBER_DAYS) return err("invalid trust_remember_days")
                    val idle = intArg(a, "idle_minutes")
                    val lockOnEnd = boolArg(a, "lock_on_end")
                    val audio = boolArg(a, "audio")
                    if (idle != null && idle !in MyDeskHost.IDLE_CHOICES) return err(MyDeskHost.IDLE_MSG)
                    if (a.has("name")) AppCore.store.put("device_name", a.optString("name").trim().take(64).ifEmpty { null })
                    if (a.has("interactive")) host.setInteractive(a.optBoolean("interactive", true))
                    if (trustOn != null || remember != null || rememberDays != null) host.setTrustSettings(trustOn, remember, rememberDays)
                    if (idle != null || lockOnEnd != null) host.setSessionSettings(idle, lockOnEnd)
                    if (audio != null) {
                        host.setSound(audio)
                        if (audio) runOnUiThread { askSound() }
                    }
                    AppCore.fire("changed")
                    ok()
                }
                "pickFolder" -> {
                    runOnUiThread {
                        try { folderPicker.launch(null) } catch (e: Exception) { android.util.Log.w("MyDesk", "picker: ${e.message}") }
                    }
                    ok()
                }
                "wake" -> if (com.mydesk.core.Wake.local(a.getString("mac"))) ok() else err("This phone is not on a local network.")
                "removeFolder" -> {
                    if (!AppCore.folders.remove(a.getString("name"))) return err("no such folder")
                    host.foldersChanged()
                    ok()
                }
                "totp" -> when (a.optString("action")) {
                    "begin" -> host.totpBegin().toString()
                    "enable" -> JSONObject().put("backup", org.json.JSONArray(host.totpEnable(a.optString("code")))).toString()
                    "disable" -> { host.totpDisable(); ok() }
                    else -> err("bad request")
                }
                "support" -> {
                    if (!a.optBoolean("on")) host.cancelSupportCode()
                    else if (!host.newSupportCode()) return err("Someone is connected. End that session first, then create a code.")
                    ok()
                }
                "respond" -> result(host.respond(a.getString("rid"), a.getString("action"), intArg(a, "trust_days") ?: 0))
                "trustSession" -> {
                    val days = intArg(a, "days") ?: return err("invalid days")
                    result(host.trustSession(a.getString("sid"), days))
                }
                "untrust" -> bool(host.untrust(a.getString("key")), "no such trusted device")
                "retrust" -> result(host.retrust(a.getString("key"), intArg(a, "days") ?: 0))
                "clearTrusted" -> { host.clearTrusted(); ok() }
                "setPerm" -> bool(host.setPerm(a.getString("sid"), a.getJSONObject("perm").toString()), "no such session")
                "disconnect" -> when (host.disconnect(a.getString("sid"), a.optBoolean("untrust", false))) {
                    MyDeskHost.Disconnect.NO_SESSION -> err("no such session")
                    MyDeskHost.Disconnect.UNTRUSTED -> """{"ok":true,"untrusted":true}"""
                    MyDeskHost.Disconnect.DISCONNECTED -> ok()
                }
                "requestCapture" -> { runOnUiThread { if (askSound()) captureAfterSound = true else requestCapture() }; ok() }
                "openAccessibilitySettings" -> {
                    openPage(AppCore.controlSettings())
                    ok()
                }
                "setUpdateCheck" -> { Updater.setAuto(a.getBoolean("on")); ok() }
                "checkUpdate" -> { AppCore.io.execute { Updater.check() }; """{"started":true}""" }
                "openUpdate" -> {
                    openPage(Intent(Intent.ACTION_VIEW, Uri.parse((Updater.info ?: return err("no update available")).url)))
                    ok()
                }
                "installUpdate" -> {
                    if (!packageManager.canRequestPackageInstalls()) {
                        Updater.waitForPermission()
                        openPage(Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES, Uri.parse("package:$packageName")))
                    } else AppCore.io.execute { Updater.install() }
                    ok()
                }
                "setHosting" -> {
                    val on = a.optBoolean("on")
                    runOnUiThread { setHosting(on); if (on) askSound() }
                    ok()
                }
                "clip" -> readClip(a.optBoolean("read"), a.optBoolean("all"))
                "setClip" -> {
                    getSystemService(ClipboardManager::class.java).setPrimaryClip(ClipData.newPlainText("MyDesk", a.getString("text")))
                    readClip(read = false, all = false)
                }
                "saveBegin" -> if (askStorage()) """{"asking":true}""" else JSONObject().put("id", downloads.begin(a.getString("name"))).toString()
                "saveData" -> { downloads.write(a.getInt("id"), Base64.decode(a.getString("data"), Base64.DEFAULT)); ok() }
                "saveEnd" -> { downloads.end(a.getInt("id")); JSONObject().put("where", "Downloads").toString() }
                "saveDrop" -> { downloads.drop(a.getInt("id")); ok() }
                "clearHistory" -> { host.clearHistory(); AppCore.fire("changed"); ok() }
                "setImmersive" -> {
                    val on = a.optBoolean("on")
                    val dark = a.optBoolean("night")
                    runOnUiThread { night = dark; paintAround(); applyImmersive(on) }
                    ok()
                }
                "setOrientation" -> {
                    val o = when (a.optString("mode")) {
                        "landscape" -> ActivityInfo.SCREEN_ORIENTATION_SENSOR_LANDSCAPE // both ways round, also with auto-rotate off
                        "portrait" -> ActivityInfo.SCREEN_ORIENTATION_PORTRAIT
                        "auto" -> ActivityInfo.SCREEN_ORIENTATION_UNSPECIFIED
                        else -> return err("invalid mode")
                    }
                    runOnUiThread { requestedOrientation = o }
                    ok()
                }
                "setCaptureMode" -> {
                    val mode = a.optString("mode")
                    if (mode != AppCore.MODE_CONNECT && mode != AppCore.MODE_ALWAYS) return err("invalid mode")
                    AppCore.captureMode = mode
                    // switching to "connect": the service drops an idle capture itself; without a service do it here
                    if (mode == AppCore.MODE_CONNECT && !HostService.running) AppCore.capturer.stop()
                    AppCore.fire("changed")
                    ok()
                }
                "requestBatteryExemption" -> {
                    runOnUiThread {
                        try {
                            startActivity(Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, Uri.parse("package:$packageName")))
                        } catch (_: Exception) {
                            startActivity(Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS))
                        }
                    }
                    ok()
                }
                else -> err("unknown method")
            }
        }
    }

    /** What is seen around the page (behind the system bars, beside the camera, before the page is there) has its colour. */
    private fun paintAround() {
        val dark = night || resources.configuration.uiMode and Configuration.UI_MODE_NIGHT_MASK == Configuration.UI_MODE_NIGHT_YES
        val color = ContextCompat.getColor(this, if (dark) R.color.page_dark else R.color.page_light)
        web.setBackgroundColor(color)
        window.decorView.setBackgroundColor(color)
        @Suppress("DEPRECATION") // Android 15 draws the page behind the bars; before that they have a colour of their own
        run { window.statusBarColor = color; window.navigationBarColor = color }
        WindowCompat.getInsetsController(window, window.decorView).run {
            isAppearanceLightStatusBars = !dark
            isAppearanceLightNavigationBars = !dark
        }
    }

    override fun onConfigurationChanged(newConfig: Configuration) { // the theme changes while the app runs
        super.onConfigurationChanged(newConfig)
        paintAround()
    }

    private fun applyImmersive(on: Boolean) {
        val c = WindowCompat.getInsetsController(window, window.decorView)
        if (on) {
            c.systemBarsBehavior = WindowInsetsControllerCompat.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE
            c.hide(WindowInsetsCompat.Type.systemBars())
            window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        } else {
            c.show(WindowInsetsCompat.Type.systemBars())
            window.clearFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        }
    }

    private fun setHosting(on: Boolean) {
        if (on) {
            AppCore.hostingEnabled = true
            ContextCompat.startForegroundService(this, Intent(this, HostService::class.java).setAction(HostService.ACTION_START))
        } else {
            AppCore.hostingEnabled = false
            if (HostService.running) startService(Intent(this, HostService::class.java).setAction(HostService.ACTION_STOP))
            else {
                AppCore.capturer.stop()
                getSystemService(NotificationManager::class.java).cancel(HostService.NOTIF_ID)
            }
        }
        AppCore.fire("changed")
    }

    companion object {
        const val EXTRA_RESUME_CAPTURE = "resume_capture"
        const val EXTRA_RESUME_TOKEN = "resume_token"
    }
}
