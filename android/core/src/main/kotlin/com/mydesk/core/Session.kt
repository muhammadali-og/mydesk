package com.mydesk.core

import org.json.JSONArray
import org.json.JSONException
import org.json.JSONObject
import java.io.IOException
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger

class SessionInfo(
    val name: String, val ip: String, val perm: Perm, val grant: Grant = Grant(name), val resumed: Boolean = false,
    val video: VideoOut? = null, val sound: SoundOut? = null,
)

/**
 * One authenticated remote session (port of host/session.go): streams screen frames with ack flow control
 * (max 2 in flight) and handles input/clipboard/chat/perm/bye messages.
 */
class Session internal constructor(
    private val host: MyDeskHost,
    private val ch: SecureChannel,
    private val pipe: RecordPipe,
    info: SessionInfo,
) : ResumeHandle {
    override val sid: String = Mdp.randomBytes(9).joinToString("") { "%02x".format(it) }
    override val name = info.name
    override val grant = info.grant
    val resumed = info.resumed
    val ip = info.ip
    val since = System.currentTimeMillis() / 1000
    @Volatile override var perm: Perm = info.perm
        private set

    /** True once the client sent bye or the host user disconnected it; any other end is abnormal (resumable). */
    @Volatile var endedNormally = false
        private set

    /** Trust value last told to this viewer (auth_ok.trusted or a "trusted" push; -1 = not trusted). Host push lock. */
    internal var trustTold = -1L
    /** auth_ok has been sent, so "trusted" pushes may go out. Host push lock. */
    internal var trustReady = false

    /** Marks a polite end (no resume). */
    fun markNormalEnd() { endedNormally = true }

    /** Ended by the phone's user: they are there, so no lock afterwards. */
    @Volatile var endedByHost = false
        private set
    fun markEndedByHost() { endedByHost = true }

    // idle timeout: the viewer's last activity, and what the capture thread last did about it
    @Volatile private var active = host.clock()
    private var idleChecked = System.nanoTime()
    private var idleWarned = false
    private var noFrameSince = 0L // 0: frames are coming
    private var hadFrame = info.resumed // someone at the phone has allowed the capture
    private var statusTold = ""

    private val stopped = AtomicBoolean(false)
    private val inFlight = AtomicInteger(0)
    private val ackSignal = LinkedBlockingQueue<Boolean>(1)
    private val reconfig = AtomicBoolean(true)
    private val forceKey = AtomicBoolean(false)
    private val lock = Any()
    private val video = info.video
    /** The viewer asked for JPEG frames (it got no picture). */
    private val noVideo = AtomicBoolean(info.video == null)
    private var quality = 60
    private var fps = if (info.video != null) MAX_FPS else 15
    private var scale = 1.0
    private var lastX = 0f
    private var lastY = 0f
    private val sound = info.sound
    /** The viewer wants to show its own screen: its ID and a support code for it. */
    @Volatile internal var offer: Pair<String, String>? = null
        private set
    private var lastWake: Long? = null
    private val transfers = host.files?.let { store ->
        SessionFiles(store, ::sendJson, { data ->
            try { if (!stopped.get()) ch.send(Mdp.INNER_CHUNK, data); !stopped.get() } catch (e: IOException) { stop(); false }
        }) { host.log("$name: $it") }
    }
    private val keys = KeyState()
    private var inputRefused = "" // the [noInput] the viewer was told about; read thread only
    private var screenW = 0
    private var screenH = 0

    val isStopped: Boolean get() = stopped.get()

    internal fun flush(ms: Long) = pipe.flush(ms)

    override fun stop() {
        if (stopped.compareAndSet(false, true)) pipe.close()
    }

    fun sendJson(o: JSONObject) {
        if (stopped.get()) return
        try { ch.sendJson(o) } catch (e: IOException) { stop() }
    }

    @Volatile private var permFrozen = false

    /** Superseded by a resume: no later permission change applies. */
    override fun freezePerm(): Perm {
        synchronized(lock) { permFrozen = true; return perm }
    }

    /** Applies new permissions (files only while a folder is shared) and tells the viewer. */
    fun setPerm(p: Perm) {
        synchronized(lock) {
            if (permFrozen) return
            perm = p.copy(files = p.files && host.filesShared)
        }
        if (!perm.files) transfers?.cancelAll()
        if (!perm.input) clearDrawing()
        sendJson(JSONObject().put("t", "perm").put("perm", perm.toJson()))
        host.changed()
    }

    /** The shared folders changed: a transfer may sit in one that is gone. */
    internal fun foldersChanged() {
        transfers?.cancelAll()
        if (perm.files && !host.filesShared) setPerm(perm.copy(files = false))
    }

    private fun clearDrawing() {
        host.board.clear(sid)
        host.input.drawing(host.board)
    }

    /** Runs until the session ends. Returns after cleanup. */
    internal fun run() {
        val reader = Thread({ readLoop() }, "mydesk-session-read").apply { isDaemon = true }
        reader.start()
        try { captureLoop() } finally {
            stop()
            reader.interrupt()
            transfers?.close()
            video?.stop()
            sound?.setOn(false)
            clearDrawing()
        }
    }

    // ---------------- reading ----------------

    private fun readLoop() {
        try {
            while (!stopped.get()) {
                val (inner, data) = try { ch.recv(60_000L) } catch (e: PipeTimeoutException) { continue }
                if (inner == Mdp.INNER_JSON) {
                    val m = try { Json.parseObjectSafe(data) } catch (e: JSONException) { continue }
                    handle(m)
                } else if (inner == Mdp.INNER_CHUNK && perm.files && transfers?.chunk(data) == true) {
                    active = host.clock()
                }
            }
        } catch (e: Throwable) {
            // transport closed, protocol violation, or hostile input: drop the session
            host.log("session read: ${e.javaClass.simpleName}")
        } finally {
            stop()
        }
    }

    private fun err(msg: String) = sendJson(JSONObject().put("t", "error").put("msg", msg))

    private fun handle(m: JSONObject) {
        val t = m.optString("t")
        if (t != "ack" && t != "refresh" && t != "novideo" && t != "audio") active = host.clock() // those come from the viewer app, not its user
        when (t) {
            "ack" -> {
                if (inFlight.decrementAndGet() < 0) inFlight.set(0)
                ackSignal.offer(true)
                return
            }
            "mon", "cfg" -> {
                if (t == "cfg") synchronized(lock) {
                    if (m.has("quality")) quality = m.optInt("quality", quality).coerceIn(10, 95)
                    if (m.has("fps")) fps = m.optInt("fps", fps).coerceIn(1, MAX_FPS)
                    if (m.has("scale")) scale = m.optDouble("scale", scale).coerceIn(0.25, 1.0)
                }
                reconfig.set(true)
                return
            }
            "refresh" -> { forceKey.set(true); return }
            "audio" -> { (m.opt("on") as? Boolean)?.let { sound?.setOn(it && audioOk()) }; return }
            "sysinfo" -> { sendSysinfo(); return }
            "switch" -> {
                val id = m.optString("id")
                val code = m.optString("code")
                if (OFFER_ID.matches(id) && code.length == 8 && code.all { it in Totp.ALPHABET }) { offer = id to code; host.changed() }
                return
            }
            "novideo" -> {
                if (!noVideo.getAndSet(true) && video != null) { host.log("video: the viewer shows no picture, back to JPEG frames"); reconfig.set(true) }
                return
            }
            "bye" -> { markNormalEnd(); host.revokeResume(sid); stop(); return }
            "chat" -> {
                var text = m.optString("text")
                if (text.codePointCount(0, text.length) > 4000) text = text.substring(0, text.offsetByCodePoints(0, 4000))
                if (text.isNotEmpty()) { host.chat.add(sid, name, "remote", text); host.changed(); host.chatted(name, text) }
                return
            }
        }
        val p = perm
        when {
            t in INPUT_MSGS -> if (p.input) handleInput(t, m)
            t == "clipget" || t == "clipset" -> {
                if (!p.clipboard) { err("clipboard access is not permitted"); return }
                handleClipboard(t, m)
            }
            t == "draw" -> if (p.input && host.input.canDraw()) handleDraw(m)
            t == "wake" -> if (p.input) handleWake(m)
            t.startsWith("fs_") ->
                if (p.files && transfers != null) transfers.handle(t, m)
                else sendJson(JSONObject().put("t", "fs_err").put("rid", m.optLong("rid")).put("error", "file access is not permitted"))
        }
    }

    private fun audioOk() = sound != null && host.soundOn && sound.available()

    private fun sendSysinfo() {
        val info = host.sysinfo ?: return
        val items = JSONArray()
        try { info().forEach { items.put(JSONArray().put(it.first).put(it.second)) } } catch (e: Exception) { host.log("sysinfo: $e") }
        sendJson(JSONObject().put("t", "sysinfo").put("items", items))
    }

    /** A point is two finite numbers, clamped to the screen; anything else drops the whole message. */
    private fun handleDraw(m: JSONObject) {
        if (m.opt("clear") == true) { clearDrawing(); return }
        val a = m.optJSONArray("p") ?: return
        if (a.length() !in 1..DrawBoard.MAX_PER_MESSAGE) return
        val points = (0 until a.length()).map { i ->
            val pt = a.optJSONArray(i)?.takeIf { it.length() == 2 } ?: return
            FloatArray(2) { j ->
                val v = (pt.opt(j) as? Number)?.toDouble() ?: return
                if (!v.isFinite()) return
                v.coerceIn(0.0, 1.0).toFloat()
            }
        }
        val color = if (m.has("c")) (m.opt("c") as? Number)?.toInt()?.takeIf { it in 0..3 } ?: return else 0
        host.board.add(sid, points, color, m.opt("new") == true)
        host.input.drawing(host.board)
    }

    private fun handleWake(m: JSONObject) {
        fun woke(error: String?) = sendJson(JSONObject().put("t", "woke").put("ok", error == null).also { if (error != null) it.put("error", error) })
        val mac = (m.opt("mac") as? String)?.let { Wake.parseMac(it) } ?: return woke("That is not a network address.")
        val now = host.clock()
        lastWake?.let { if (now - it < 1000) return woke("Wait a second and try again.") }
        lastWake = now
        val sent = try { Wake.send(mac, host.wakeTargets(), host.wakePort) } catch (e: Exception) { host.log("wake: $e"); false }
        woke(if (sent) null else "This device is not on a local network.")
    }

    private fun handleClipboard(t: String, m: JSONObject) {
        val cb = host.clipboard
        if (cb == null) { err("clipboard is not available on this device"); return }
        try {
            if (t == "clipget") cb.get().let { c -> sendJson(JSONObject().put("t", "clip").put("text", c.text).also { if (c.why.isNotEmpty()) it.put("why", c.why) }) }
            else cb.set(m.optString("text"))
        } catch (e: Exception) { err("clipboard: " + (e.message ?: "failed")) }
    }

    private fun px(nx: Double, ny: Double): Pair<Float, Float> {
        val w = maxOf(screenW, 1)
        val h = maxOf(screenH, 1)
        return (nx.coerceIn(0.0, 1.0) * (w - 1)).toFloat() to (ny.coerceIn(0.0, 1.0) * (h - 1)).toFloat()
    }

    /** Why nobody can control this device: "off" = its user has to switch it on, "none" = this build can't; else null. */
    private fun noInput() = when {
        !host.input.controllable -> "none"
        !host.input.available() -> "off"
        else -> null
    }

    private fun handleInput(t: String, m: JSONObject) {
        val inp = host.input
        noInput()?.let { why ->
            if (why != inputRefused) {
                inputRefused = why // once: a moving mouse sends dozens of messages a second
                err(if (why == "none") "This phone can only be watched: its MyDesk app has no phone control."
                    else "This phone can't be controlled yet: someone there has to switch on MyDesk under Accessibility.")
            }
            return
        }
        try {
            when (t) {
                "mm" -> { val (x, y) = px(m.optDouble("x"), m.optDouble("y")); lastX = x; lastY = y; inp.pointer(x, y, "move") }
                "md" -> when (m.optInt("b")) {
                    0 -> inp.pointer(lastX, lastY, "down")
                    3 -> inp.key("Back")
                }
                "mu" -> when (m.optInt("b")) {
                    0 -> inp.pointer(lastX, lastY, "up")
                    2 -> inp.pointer(lastX, lastY, "rightclick")
                }
                "click" -> {
                    val (x, y) = px(m.optDouble("x"), m.optDouble("y")); lastX = x; lastY = y
                    when (m.optInt("b")) {
                        0 -> inp.pointer(x, y, if (m.optInt("n", 1) >= 2) "dblclick" else "click")
                        2 -> inp.pointer(x, y, "rightclick")
                    }
                }
                "wh" -> inp.scroll((m.optDouble("dx") / 120.0).toFloat(), (m.optDouble("dy") / 120.0).toFloat())
                "text" -> { val s = m.optString("s"); if (s.length <= 64 shl 10 && s.isNotEmpty()) inp.text(s) }
                "key" -> keyName(m.opt("k"))?.let { pressKey(inp, it) }
                "kd" -> keyName(m.opt("k"))?.let { k ->
                    when (val a = keys.down(k, m.opt("ch") as? String)) {
                        is KeyAction.Text -> inp.text(a.s)
                        is KeyAction.Key -> pressKey(inp, a.name)
                        is KeyAction.Edit -> inp.edit(a.k)
                        null -> {}
                    }
                }
                "ku" -> keyName(m.opt("k"))?.let { keys.up(it) }
                "combo" -> {
                    val a = m.optJSONArray("k") ?: return
                    // Android has no modifier chords; act on a single key, and on those for copy and paste
                    val ks = (0 until minOf(a.length(), 6)).map { a.optString(it) }
                    if (ks.none { it in MODIFIERS } && ks.size == 1) pressKey(inp, ks[0])
                    else if (ks.size == 2 && ks[0] == "Control" && ks[1] in KeyState.EDITS) inp.edit(ks[1])
                }
                "action" -> when (m.optString("a")) {
                    "desktop" -> inp.key("Home")
                    "taskmgr" -> inp.key("Recents")
                    "lock" -> inp.lock()
                }
            }
        } catch (e: Exception) { host.log("input: ${e.message}") }
    }

    private fun keyName(o: Any?): String? = (o as? String)?.takeIf { it.isNotEmpty() }

    private fun pressKey(inp: InputSink, k: String) {
        when {
            k == "Escape" -> inp.key("Back")
            k.codePointCount(0, k.length) == 1 -> inp.text(k)
            else -> inp.key(k)
        }
    }

    // ---------------- capture ----------------

    /**
     * Warns a minute before, then ends a session nobody used for the configured time. Called from the capture
     * thread; the setting is read every time, so a change applies to open sessions. Also says why no picture comes.
     */
    private fun checkIdle() {
        updateIdle()
        val msg = when {
            idleWarned -> "This session ends in a minute because nothing is happening. Move the mouse or press a key to stay."
            noFrameSince != 0L && System.nanoTime() - noFrameSince >= NO_FRAME_MS * 1_000_000 ->
                if (!hadFrame) "Waiting for someone at the phone to allow screen sharing."
                else "The phone is locked or stopped sharing its screen. The picture comes back when someone there unlocks it and allows sharing."
            else -> ""
        }
        if (msg == statusTold) return
        statusTold = msg
        sendJson(JSONObject().put("t", "status").put("msg", msg))
    }

    private fun gotFrame() { noFrameSince = 0L; hadFrame = true }

    /** No picture to send right now. */
    private fun noFrame(ms: Long) {
        if (noFrameSince == 0L) noFrameSince = System.nanoTime()
        sleep(ms)
    }

    private fun updateIdle() {
        val t = System.nanoTime()
        if (t - idleChecked < host.idleTickMs * 1_000_000) return
        idleChecked = t
        val min = host.idleMinutes
        val limit = min * 60_000L
        val idle = host.clock() - active
        when {
            limit > 0 && idle >= limit -> {
                host.log("session $name ($ip) ended: idle for $min minutes")
                host.end(this, "nothing happened for $min minutes")
            }
            else -> idleWarned = limit > 0 && idle >= limit - IDLE_WARN_MS
        }
    }

    private fun waitForSlot(): Boolean {
        val deadline = System.nanoTime() + ACK_TIMEOUT_MS * 1_000_000
        while (inFlight.get() >= MAX_IN_FLIGHT) {
            checkIdle()
            if (stopped.get()) return false
            val left = deadline - System.nanoTime()
            if (left <= 0) { inFlight.set(0); forceKey.set(true); return true }
            ackSignal.poll(minOf(left, 100_000_000L), TimeUnit.NANOSECONDS)
        }
        return !stopped.get()
    }

    private fun captureLoop() {
        var enc: TileEncoder? = null
        var outW = 0
        var outH = 0
        var seq = 0L
        val src = host.screen
        var v: VideoOut? = null // this hello's mode: the video track, or JPEG frames with acks
        var toldAudio = false // what the last hello offered
        var toldDraw = false
        var toldNoInput: String? = null

        fun setup(): Boolean {
            val sw = src.width
            val sh = src.height
            if (sw <= 0 || sh <= 0) return false
            val sc: Double
            val q: Int
            val f: Int
            v = if (noVideo.get()) null else video
            val vo = v
            synchronized(lock) { sc = scale; q = quality; f = if (vo != null) fps else minOf(fps, MAX_JPEG_FPS) }
            screenW = sw; screenH = sh
            // The viewer gives up on video when no picture follows a video hello, and on a phone capture
            // may still be waiting for the user to allow it: say "video" only once there is a frame.
            if (vo != null && !src.ready()) return false
            if (vo != null) vo.size(sc).let { outW = it.first; outH = it.second }
            else {
                video?.stop()
                val nw = if (sc >= 1.0) sw else maxOf(16, Math.round(sw * sc).toInt()) and 1.inv()
                val nh = if (sc >= 1.0) sh else maxOf(16, Math.round(sh * sc).toInt()) and 1.inv()
                if (enc == null || nw != outW || nh != outH) enc = TileEncoder(nw, nh)
                outW = nw; outH = nh
            }
            val p = perm
            val hello = JSONObject()
                .put("t", "hello").put("host", host.deviceName())
                .put("monitors", JSONArray().put(JSONObject().put("i", 0).put("x", 0).put("y", 0).put("w", sw).put("h", sh).put("primary", true)))
                .put("monitor", 0).put("w", outW).put("h", outH).put("quality", q).put("fps", f).put("scale", sc)
                .put("viewOnly", !p.input).put("perm", p.toJson())
            if (v != null) hello.put("video", true)
            val au = audioOk()
            if (toldAudio && !au) sound?.setOn(false)
            toldAudio = au
            toldDraw = host.input.canDraw()
            toldNoInput = noInput()
            if (au) hello.put("audio", true)
            if (toldDraw) hello.put("draw", true)
            if (host.wakeTargets().isNotEmpty()) hello.put("wake", true)
            hello.put("switch", true).put("sidebuttons", true).put("touch", true) // a touch screen, without a pointer
            toldNoInput?.let { hello.put("noinput", it) }
            if (host.sysinfo != null) hello.put("sysinfo", true)
            sendJson(hello)
            forceKey.set(true)
            vo?.start(outW, outH, f, maxBitrate(outW, outH, f, q))
            return true
        }

        while (!stopped.get()) {
            checkIdle()
            if (stopped.get()) return
            // permission, screen capture or the accessibility service came or went
            if (audioOk() != toldAudio || host.input.canDraw() != toldDraw || noInput() != toldNoInput) reconfig.set(true)
            if (reconfig.getAndSet(false)) {
                if (!setup()) { reconfig.set(true); noFrame(200); continue }
            }
            val vo = v
            if (vo != null) { // the track paces itself; this thread only watches
                if (!src.ready()) { noFrame(50); continue }
                gotFrame()
                if (src.width != screenW || src.height != screenH) { reconfig.set(true); continue }
                if (forceKey.getAndSet(false)) vo.refresh()
                sleep(50)
                continue
            }
            val q: Int
            val f: Int
            synchronized(lock) { q = quality; f = minOf(fps, MAX_JPEG_FPS) }
            val start = System.nanoTime()
            if (!waitForSlot()) return
            val frame = src.frame()
            if (frame == null) { noFrame(50); continue }
            gotFrame()
            if (src.width != screenW || src.height != screenH) { reconfig.set(true); continue }
            val e = enc ?: continue
            val packed = TileEncoder.pack(frame, outW, outH)
            val d = e.diff(packed, forceKey.getAndSet(false))
            if (d.rects.isNotEmpty()) {
                val pf = ScreenFrame(outW, outH, outW * 4, 4, java.nio.ByteBuffer.wrap(packed))
                val jpegs = try { host.encodeRects(pf, d.rects, q) } catch (ex: Exception) { host.log("encode: ${ex.message}"); continue }
                seq++
                val bytes = TileEncoder.packFrame(seq, d.key, outW, outH, d.rects, jpegs)
                inFlight.incrementAndGet()
                try { ch.send(Mdp.INNER_FRAME, bytes) } catch (ex: IOException) { return }
            }
            val gap = 1_000_000_000L / f - (System.nanoTime() - start)
            if (gap > 0) sleep(gap / 1_000_000)
        }
    }

    private fun sleep(ms: Long) {
        try { Thread.sleep(ms) } catch (e: InterruptedException) { if (!stopped.get()) Thread.currentThread().interrupt() }
    }

    companion object {
        const val MAX_FPS = 60
        const val MAX_JPEG_FPS = 30

        /** Bitrate cap from the quality setting: about 0.02-0.12 bits per pixel and frame, at most 12 Mbit/s (as on Windows). */
        fun maxBitrate(w: Int, h: Int, fps: Int, quality: Int): Int {
            val bpp = 0.02 + (quality.coerceIn(10, 95) - 10) / 85.0 * 0.10
            return minOf(12_000_000.0, w.toDouble() * h * fps * bpp).toInt()
        }

        const val MAX_IN_FLIGHT = 2
        const val ACK_TIMEOUT_MS = 3000L
        private const val IDLE_WARN_MS = 60_000L
        private const val NO_FRAME_MS = 2_000L // turning the phone also costs a moment without one
        private val INPUT_MSGS = setOf("mm", "md", "mu", "click", "wh", "text", "key", "kd", "ku", "combo", "action")
        private val MODIFIERS = setOf("Shift", "Control", "Alt", "Meta")
    }
}

private val OFFER_ID = Regex("[1-9][0-9]{9}")
