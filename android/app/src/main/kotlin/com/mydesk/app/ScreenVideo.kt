package com.mydesk.app

import com.mydesk.core.VideoOut
import org.webrtc.RtpParameters
import org.webrtc.RtpSender
import org.webrtc.VideoFrame
import org.webrtc.VideoSource

/**
 * The screen as a WebRTC video track: [ScreenCapturer]'s texture -> libwebrtc's encoder (the hardware H.264 encoder
 * where the phone has one), without a copy through the CPU. libwebrtc also does bandwidth estimation and key frames
 * on PLI.
 */
internal class ScreenVideo(
    private val screen: ScreenCapturer, private val source: VideoSource, private val sender: RtpSender, private val maxEdge: Int,
) : VideoOut {
    private val lock = Any()
    private var closed = false
    private var w = 0
    private var h = 0
    private var fps = 1
    private var sentStamp = 0L
    private var sentAt = 0L
    private var startedAt = 0L
    private var livelyUntil = 0L
    private var asked = false

    init { source.capturerObserver.onCapturerStarted(true) }

    override fun size(scale: Double): Pair<Int, Int> {
        val rw = screen.realW
        val rh = screen.realH
        val s = minOf(1.0, maxEdge.toDouble() / maxOf(rw, rh)) * scale
        return ((rw * s).toInt() and 1.inv()).coerceAtLeast(16) to ((rh * s).toInt() and 1.inv()).coerceAtLeast(16)
    }

    override fun start(w: Int, h: Int, fps: Int, maxBitrate: Int) {
        synchronized(lock) {
            if (closed) return
            if (w != this.w || h != this.h) startedAt = System.nanoTime()
            this.w = w
            this.h = h
            this.fps = fps
        }
        try {
            val p = sender.parameters
            // the viewer only draws video of the size its hello names: never scale down, drop frames instead
            p.degradationPreference = RtpParameters.DegradationPreference.MAINTAIN_RESOLUTION
            p.encodings.firstOrNull()?.maxBitrateBps = maxBitrate
            sender.setParameters(p)
        } catch (_: Exception) {}
        refresh()
    }

    override fun refresh() {
        synchronized(lock) {
            if (closed || w == 0) return
            asked = true
            livelyUntil = System.nanoTime() + START_NS
        }
        screen.add(this)
    }

    override fun stop() {
        screen.remove(this)
        synchronized(lock) { w = 0; h = 0 }
    }

    /**
     * [b] is what the screen shows, [stamp] changes with its content. Sends it if it is due, and returns when
     * (nanoTime) to be asked next even if nothing changes. On the texture's thread.
     */
    fun offer(b: VideoFrame.TextureBuffer, stamp: Long, now: Long): Long {
        synchronized(lock) {
            if (closed || w == 0) return Long.MAX_VALUE
            if ((b.width > b.height) != (w > h)) return now + REPEAT_NS // turned: the session is about to say the new size
            val fresh = asked || stamp != sentStamp
            val gap = when {
                !fresh -> if (now < livelyUntil) REPEAT_NS else STILL_NS
                now - startedAt < CALM_NS -> REPEAT_NS // a browser queues only a few frames while its decoder starts
                else -> 1_000_000_000L / fps - 2_000_000 // the screen's own rhythm is not that exact
            }
            if (now - sentAt < gap) return sentAt + gap
            // after a change the same picture goes out a few more times: the encoder makes it sharper each time
            if (stamp != sentStamp) livelyUntil = maxOf(livelyUntil, now + SHARPEN_NS)
            sentStamp = stamp
            sentAt = now
            asked = false
            val f = VideoFrame(b.cropAndScale(0, 0, b.width, b.height, w, h), 0, now)
            try { source.capturerObserver.onFrameCaptured(f) } finally { f.release() }
            return now + if (now < livelyUntil) REPEAT_NS else STILL_NS
        }
    }

    /** Before the PeerConnection is disposed: no frame may reach a disposed source. */
    fun close() {
        screen.remove(this)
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

    private companion object {
        const val STILL_NS = 1_000_000_000L // a still screen
        const val REPEAT_NS = 100_000_000L
        const val SHARPEN_NS = 600_000_000L
        const val CALM_NS = 600_000_000L
        /** After a start or refresh a viewer may ask for a key frame, which only leaves with the next picture. */
        const val START_NS = 3_000_000_000L
    }
}
