package com.mydesk.app

import com.mydesk.core.ScreenFrame
import com.mydesk.core.VideoOut
import org.webrtc.JavaI420Buffer
import org.webrtc.RtpParameters
import org.webrtc.RtpSender
import org.webrtc.VideoFrame
import org.webrtc.VideoSource
import org.webrtc.YuvHelper
import java.nio.ByteBuffer

/**
 * The screen as a WebRTC video track: packed RGBA frames -> I420 -> libwebrtc's encoder (the hardware
 * H.264 encoder where the phone has one), which also does bandwidth estimation and key frames on PLI.
 */
internal class ScreenVideo(private val source: VideoSource, private val sender: RtpSender) : VideoOut {
    private val lock = Any()
    private var closed = false
    private var w = 0
    private var h = 0
    private var rgba: ByteBuffer? = null // YuvHelper needs a direct buffer

    init { source.capturerObserver.onCapturerStarted(true) }

    override fun configure(w: Int, h: Int, maxBitrate: Int) {
        synchronized(lock) {
            if (closed) return
            this.w = w
            this.h = h
            try {
                val p = sender.parameters
                // the viewer only draws video of the size its hello names: never scale down, drop frames instead
                p.degradationPreference = RtpParameters.DegradationPreference.MAINTAIN_RESOLUTION
                p.encodings.firstOrNull()?.maxBitrateBps = maxBitrate
                sender.setParameters(p)
            } catch (_: Exception) {}
        }
    }

    override fun send(frame: ScreenFrame): Boolean {
        synchronized(lock) {
            if (closed || frame.w != w || frame.h != h) return false
            val n = w * h * 4
            val src = rgba?.takeIf { it.capacity() == n } ?: ByteBuffer.allocateDirect(n).also { rgba = it }
            val fb = frame.buf.duplicate()
            fb.clear()
            fb.limit(n)
            src.clear()
            src.put(fb)
            src.flip()
            val buf = JavaI420Buffer.allocate(w, h)
            val vf = VideoFrame(buf, 0, System.nanoTime())
            return try {
                // RGBA bytes are libyuv's "ABGR" (a little-endian word)
                YuvHelper.ABGRToI420(src, w * 4, buf.dataY, buf.strideY, buf.dataU, buf.strideU, buf.dataV, buf.strideV, w, h)
                source.capturerObserver.onFrameCaptured(vf)
                true
            } catch (_: Exception) {
                false
            } finally {
                vf.release() // also releases buf
            }
        }
    }

    /** Before the PeerConnection is disposed: no frame may reach a disposed source. */
    fun close() {
        synchronized(lock) {
            if (closed) return
            closed = true
            try { source.capturerObserver.onCapturerStopped() } catch (_: Exception) {}
        }
    }

    /** After the PeerConnection (which owns the track) is disposed. */
    fun dispose() {
        close()
        try { source.dispose() } catch (_: Exception) {}
    }
}
