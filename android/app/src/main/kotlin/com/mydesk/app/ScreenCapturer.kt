package com.mydesk.app

import android.content.Context
import android.graphics.Bitmap
import android.graphics.Matrix
import android.hardware.display.DisplayManager
import android.hardware.display.VirtualDisplay
import android.media.projection.MediaProjection
import android.opengl.GLES20
import android.os.Handler
import android.os.Looper
import android.os.Process
import android.util.DisplayMetrics
import android.view.Surface
import com.mydesk.core.JpegEncoder
import com.mydesk.core.ScreenFrame
import com.mydesk.core.ScreenSource
import org.webrtc.EglBase
import org.webrtc.GlRectDrawer
import org.webrtc.GlTextureFrameBuffer
import org.webrtc.GlUtil
import org.webrtc.RendererCommon
import org.webrtc.SurfaceTextureHelper
import org.webrtc.ThreadUtils
import org.webrtc.VideoFrame
import java.io.ByteArrayOutputStream
import java.nio.ByteBuffer
import java.util.concurrent.Callable
import java.util.concurrent.CopyOnWriteArrayList

/**
 * MediaProjection -> VirtualDisplay in the phone's own size -> one texture for every viewer (Android 14 allows one
 * display per projection). The video tracks ([ScreenVideo]) take the texture as it is; for JPEG viewers it is read
 * back, long edge <= 1280. Also the JPEG encoder.
 */
class ScreenCapturer(ctx: Context) : ScreenSource, JpegEncoder {
    private val main = Handler(Looper.getMainLooper())
    private val dm = ctx.getSystemService(DisplayManager::class.java)
    private val lock = Any()

    /** Shared with libwebrtc's encoders, so that they can read the texture. */
    val egl: EglBase by lazy { EglBase.create() }

    @Volatile var realW = 1080
        private set
    @Volatile var realH = 1920
        private set
    @Volatile private var dpi = 320
    @Volatile private var w = 720
    @Volatile private var h = 1280
    override val width: Int get() = w
    override val height: Int get() = h

    private var projection: MediaProjection? = null
    private var vd: VirtualDisplay? = null
    private var surface: Surface? = null
    @Volatile private var texture: SurfaceTextureHelper? = null
    private val videos = CopyOnWriteArrayList<ScreenVideo>()

    // the picture in the texture: its time stamp (0 = none yet), and the last one from before a turn of the phone
    @Volatile private var stamp = 0L
    @Volatile private var stale = 0L
    @Volatile private var wanted = 0L // when a viewer last looked
    private var asleep = false

    // reading back for JPEG, on the texture's thread
    private var drawer: GlRectDrawer? = null
    private var target: GlTextureFrameBuffer? = null
    private var texId = 0
    private var texMatrix = Matrix()
    private var bufs = arrayOfNulls<ByteBuffer>(3)
    private var bufIdx = 0
    private var latest: ScreenFrame? = null
    private var latestStamp = 0L

    /** Called (on the main thread) when the system or user ends the projection. */
    @Volatile var onStopped: (() -> Unit)? = null
    val active: Boolean get() = synchronized(lock) { projection != null }

    /** Runs [block] with the running projection (playback capture shares it); null without one. */
    fun <T> withProjection(block: (MediaProjection) -> T): T? = synchronized(lock) { projection?.let(block) }

    init { computeSize() }

    private val projCb = object : MediaProjection.Callback() {
        override fun onStop() {
            val cb = onStopped
            stop()
            cb?.invoke()
        }
    }

    private val dispCb = object : DisplayManager.DisplayListener {
        override fun onDisplayAdded(displayId: Int) {}
        override fun onDisplayRemoved(displayId: Int) {}
        override fun onDisplayChanged(displayId: Int) { if (displayId == 0) resizeIfNeeded() }
    }

    @Suppress("DEPRECATION")
    private fun computeSize(): Boolean {
        val d = dm.getDisplay(0) ?: return false
        val m = DisplayMetrics()
        d.getRealMetrics(m)
        val rw = m.widthPixels.coerceAtLeast(2)
        val rh = m.heightPixels.coerceAtLeast(2)
        val s = minOf(1.0, MAX_EDGE.toDouble() / maxOf(rw, rh))
        val nw = ((rw * s).toInt() and 1.inv()).coerceAtLeast(2)
        val nh = ((rh * s).toInt() and 1.inv()).coerceAtLeast(2)
        val changed = nw != w || nh != h || rw != realW || rh != realH
        realW = rw; realH = rh; dpi = m.densityDpi; w = nw; h = nh
        return changed
    }

    fun start(p: MediaProjection) {
        synchronized(lock) {
            stopLocked()
            projection = p
            computeSize()
            p.registerCallback(projCb, main) // must precede createVirtualDisplay on Android 14+
            val t = SurfaceTextureHelper.create("mydesk-screen", egl.eglBaseContext) ?: throw IllegalStateException("no texture")
            texture = t
            t.handler.post { Process.setThreadPriority(Process.THREAD_PRIORITY_DISPLAY) }
            t.setTextureSize(realW, realH)
            t.startListening(::onTexture)
            wanted = System.nanoTime()
            val s = Surface(t.surfaceTexture)
            surface = s
            vd = p.createVirtualDisplay("MyDesk", realW, realH, dpi, DisplayManager.VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR, s, null, null)
            dm.registerDisplayListener(dispCb, main)
        }
    }

    fun stop() { synchronized(lock) { stopLocked() } }

    private fun stopLocked() {
        val p = projection
        projection = null
        try { dm.unregisterDisplayListener(dispCb) } catch (_: Exception) {}
        try { vd?.release() } catch (_: Exception) {}
        vd = null
        texture?.let { t ->
            texture = null
            try {
                ThreadUtils.invokeAtFrontUninterruptibly(t.handler, Runnable { drawer?.release(); target?.release() })
            } catch (_: Exception) {}
            t.stopListening()
            t.dispose() // its thread ends once the encoders have given the texture back
        }
        drawer = null
        target = null
        surface?.release()
        surface = null
        asleep = false
        stamp = 0L
        stale = 0L
        latest = null
        latestStamp = 0L
        bufs = arrayOfNulls(3)
        if (p != null) {
            try { p.unregisterCallback(projCb) } catch (_: Exception) {}
            try { p.stop() } catch (_: Exception) {}
        }
    }

    private fun resizeIfNeeded() {
        synchronized(lock) {
            val v = vd ?: return
            if (!computeSize()) return
            stale = stamp
            bufs = arrayOfNulls(3)
            try {
                texture?.setTextureSize(realW, realH)
                v.resize(realW, realH, dpi)
            } catch (e: Exception) { android.util.Log.w("MyDesk", "resize: ${e.message}") }
        }
    }

    // ---------------------------------------------------------------- the texture

    /** On the texture's thread. The next picture comes only after everyone released [f]. */
    private fun onTexture(f: VideoFrame) {
        val t = texture ?: return
        if (f.timestampNs == 0L) return // asked for before there was a picture
        val now = System.nanoTime()
        stamp = f.timestampNs
        val b = f.buffer as VideoFrame.TextureBuffer
        texId = b.textureId
        texMatrix = b.transformMatrix
        if (now - wanted > SLEEP_NS) { main.post { sleepIfUnused() }; return }
        if (stamp == stale) return // the new picture asks again
        val next = videos.minOfOrNull { it.offer(b, stamp, now) } ?: return
        t.handler.removeCallbacks(again)
        if (next != Long.MAX_VALUE) t.handler.postDelayed(again, ((next - now) / 1_000_000).coerceAtLeast(1))
    }

    private val again = Runnable { texture?.forceFrame() }

    internal fun add(v: ScreenVideo) {
        videos.addIfAbsent(v)
        texture?.forceFrame()
    }

    internal fun remove(v: ScreenVideo) { videos.remove(v) }

    /** Nobody has looked for a while ("always" mode): the phone need not copy its screen. */
    private fun sleepIfUnused() {
        synchronized(lock) {
            if (asleep || System.nanoTime() - wanted <= SLEEP_NS) return
            asleep = true
            vd?.surface = null
        }
    }

    override fun ready(): Boolean {
        val rested = System.nanoTime() - wanted > SLEEP_NS
        wanted = System.nanoTime()
        if (rested) synchronized(lock) {
            if (asleep) {
                asleep = false
                stale = stamp
                vd?.surface = surface // a new picture follows
            }
        }
        return stamp != 0L && stamp != stale
    }

    override fun frame(): ScreenFrame? = synchronized(lock) {
        val t = texture
        if (!ready() || t == null) return null
        if (latestStamp == stamp) return latest
        try { ThreadUtils.invokeAtFrontUninterruptibly(t.handler, Callable { readBack() }) } catch (e: Exception) {
            android.util.Log.w("MyDesk", "read back: ${e.message}")
            null
        }
    }

    private fun readBack(): ScreenFrame {
        bufIdx = (bufIdx + 1) % bufs.size
        val dst = bufs[bufIdx] ?: ByteBuffer.allocateDirect(w * h * 4).also { bufs[bufIdx] = it }
        val fb = target ?: GlTextureFrameBuffer(GLES20.GL_RGBA).also { target = it }
        val d = drawer ?: GlRectDrawer().also { drawer = it }
        fb.setSize(w, h)
        val m = Matrix(texMatrix) // upside down: glReadPixels starts with the bottom row
        m.preTranslate(0.5f, 0.5f)
        m.preScale(1f, -1f)
        m.preTranslate(-0.5f, -0.5f)
        GLES20.glBindFramebuffer(GLES20.GL_FRAMEBUFFER, fb.frameBufferId)
        d.drawOes(texId, RendererCommon.convertMatrixFromAndroidGraphicsMatrix(m), w, h, 0, 0, w, h)
        dst.clear()
        GLES20.glReadPixels(0, 0, w, h, GLES20.GL_RGBA, GLES20.GL_UNSIGNED_BYTE, dst)
        GLES20.glBindFramebuffer(GLES20.GL_FRAMEBUFFER, 0)
        GlUtil.checkNoGLES2Error("read back")
        latestStamp = stamp
        return ScreenFrame(w, h, w * 4, 4, dst).also { latest = it }
    }

    // ---------------------------------------------------------------- JPEG

    private class Scratch(val bmp: Bitmap, val buf: ByteBuffer)
    private val scratch = ThreadLocal<Scratch?>()

    override fun encode(frame: ScreenFrame, x: Int, y: Int, w: Int, h: Int, quality: Int): ByteArray {
        val rx = x.coerceIn(0, frame.w - 1)
        val ry = y.coerceIn(0, frame.h - 1)
        val rw = w.coerceIn(1, frame.w - rx)
        val rh = h.coerceIn(1, frame.h - ry)
        var s = scratch.get()
        if (s == null || s.bmp.width != rw || s.bmp.height != rh) {
            s?.bmp?.recycle()
            s = Scratch(Bitmap.createBitmap(rw, rh, Bitmap.Config.ARGB_8888), ByteBuffer.allocateDirect(rw * rh * 4))
            scratch.set(s)
        }
        val src = frame.buf.duplicate()
        val dst = s.buf
        dst.clear()
        for (row in 0 until rh) {
            val pos = (ry + row) * frame.rowStride + rx * frame.pixelStride
            src.clear()
            src.limit(pos + rw * 4)
            src.position(pos)
            dst.put(src)
        }
        dst.rewind()
        s.bmp.copyPixelsFromBuffer(dst)
        val out = ByteArrayOutputStream(maxOf(1024, rw * rh / 6))
        s.bmp.compress(Bitmap.CompressFormat.JPEG, quality.coerceIn(1, 100), out)
        return out.toByteArray()
    }

    private companion object {
        const val MAX_EDGE = 1280
        const val SLEEP_NS = 5_000_000_000L // sessions look several times a second
    }
}
