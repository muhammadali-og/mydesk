package com.mydesk.app

import android.content.Context
import android.graphics.Bitmap
import android.graphics.PixelFormat
import android.hardware.display.DisplayManager
import android.hardware.display.VirtualDisplay
import android.media.ImageReader
import android.media.projection.MediaProjection
import android.os.Handler
import android.os.Looper
import android.util.DisplayMetrics
import com.mydesk.core.JpegEncoder
import com.mydesk.core.ScreenFrame
import com.mydesk.core.ScreenSource
import java.io.ByteArrayOutputStream
import java.nio.ByteBuffer

/** MediaProjection -> VirtualDisplay -> ImageReader (RGBA_8888), long edge <= 1280. Also the JPEG encoder. */
class ScreenCapturer(ctx: Context) : ScreenSource, JpegEncoder {
    private val main = Handler(Looper.getMainLooper())
    private val dm = ctx.getSystemService(DisplayManager::class.java)
    private val lock = Any()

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
    private var reader: ImageReader? = null
    private var bufs = arrayOfNulls<ByteBuffer>(3)
    private var bufIdx = 0
    private var latest: ScreenFrame? = null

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
            val r = ImageReader.newInstance(w, h, PixelFormat.RGBA_8888, 2)
            reader = r
            vd = p.createVirtualDisplay("MyDesk", w, h, dpi, DisplayManager.VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR, r.surface, null, null)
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
        try { reader?.close() } catch (_: Exception) {}
        reader = null
        latest = null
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
            val old = reader
            val r = ImageReader.newInstance(w, h, PixelFormat.RGBA_8888, 2)
            try {
                v.resize(w, h, dpi)
                v.surface = r.surface
                reader = r
                latest = null
                bufs = arrayOfNulls(3)
                try { old?.close() } catch (_: Exception) {}
            } catch (_: Exception) { r.close() }
        }
    }

    override fun frame(): ScreenFrame? = synchronized(lock) {
        val r = reader ?: return null
        val img = try { r.acquireLatestImage() } catch (_: Exception) { null }
        if (img != null) {
            try {
                val plane = img.planes[0]
                val iw = img.width
                val ih = img.height
                val rs = plane.rowStride
                if (plane.pixelStride == 4) {
                    bufIdx = (bufIdx + 1) % bufs.size
                    var dst = bufs[bufIdx]
                    if (dst == null || dst.capacity() != iw * ih * 4) {
                        dst = ByteBuffer.allocateDirect(iw * ih * 4)
                        bufs[bufIdx] = dst
                    }
                    dst.clear()
                    val src = plane.buffer
                    for (row in 0 until ih) {
                        val pos = row * rs
                        src.limit(minOf(src.capacity(), pos + iw * 4))
                        src.position(pos)
                        dst.put(src)
                    }
                    dst.clear()
                    latest = ScreenFrame(iw, ih, iw * 4, 4, dst)
                }
            } finally { img.close() }
        }
        latest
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

    companion object { const val MAX_EDGE = 1280 }
}
