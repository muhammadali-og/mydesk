package com.mydesk.app

import android.content.Context
import android.media.MediaCodecList
import com.mydesk.core.DataChannelLike
import com.mydesk.core.IceServer
import com.mydesk.core.RtcEvents
import com.mydesk.core.RtcFactory
import com.mydesk.core.RtcSession
import com.mydesk.core.SoundOut
import com.mydesk.core.VideoOut
import com.mydesk.core.opusStereo
import org.webrtc.DataChannel
import org.webrtc.DefaultVideoDecoderFactory
import org.webrtc.DefaultVideoEncoderFactory
import org.webrtc.HardwareVideoEncoderFactory
import org.webrtc.MediaStreamTrack
import org.webrtc.RtpTransceiver
import org.webrtc.IceCandidate
import org.webrtc.MediaConstraints
import org.webrtc.MediaStream
import org.webrtc.PeerConnection
import org.webrtc.PeerConnectionFactory
import org.webrtc.RTCStatsReport
import org.webrtc.SdpObserver
import org.webrtc.SessionDescription
import java.nio.ByteBuffer
import java.util.LinkedList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

class WebRtcFactory(private val ctx: Context, private val screenCapture: ScreenCapturer) : RtcFactory {
    private lateinit var playback: PlaybackSound // set with [factory]
    private val factory: PeerConnectionFactory by lazy {
        // For screen content libwebrtc paces at exactly the estimated rate and lets packets queue for up to 2.9 s.
        // That is a lag after every big change; the first two numbers are what it uses for camera video, or less.
        PeerConnectionFactory.initialize(
            PeerConnectionFactory.InitializationOptions.builder(ctx.applicationContext)
                .setFieldTrials("WebRTC-ProbingScreenshareBwe/2.5,500,80,40,-60,3/").createInitializationOptions(),
        )
        // The decoders are only there so that codec preferences (which are checked against them) can be set;
        // nothing is received.
        playback = PlaybackSound(ctx, screenCapture)
        PeerConnectionFactory.builder()
            .setAudioDeviceModule(playback.module) // instead of the default one, which records the microphone
            .setVideoEncoderFactory(DefaultVideoEncoderFactory(screenCapture.egl.eglBaseContext, true, false))
            .setVideoDecoderFactory(DefaultVideoDecoderFactory(null))
            .createPeerConnectionFactory()
    }
    /** 1920 where a hardware H.264 encoder does that at 60 frames a second; for software (VP8) less is enough work. */
    private val maxEdge: Int by lazy {
        val fast = try {
            HardwareVideoEncoderFactory(screenCapture.egl.eglBaseContext, false, false).supportedCodecs.any { it.name == "H264" } &&
                MediaCodecList(MediaCodecList.REGULAR_CODECS).codecInfos.any { c ->
                    c.isEncoder && !c.name.startsWith("OMX.google.") && !c.name.startsWith("c2.android.") && H264 in c.supportedTypes &&
                        c.getCapabilitiesForType(H264).videoCapabilities.areSizeAndRateSupported(1920, 1080, 60.0)
                }
        } catch (_: Exception) { false }
        if (fast) 1920 else 1280
    }
    private val exec = Executors.newCachedThreadPool { r -> Thread(r, "mydesk-rtc").apply { isDaemon = true } }

    override fun answer(offerSdp: String, ice: List<IceServer>, events: RtcEvents): RtcSession {
        val servers = ice.map { s ->
            PeerConnection.IceServer.builder(s.urls).apply {
                s.username?.let { setUsername(it) }
                s.credential?.let { setPassword(it) }
            }.createIceServer()
        }
        val cfg = PeerConnection.RTCConfiguration(servers).apply {
            sdpSemantics = PeerConnection.SdpSemantics.UNIFIED_PLAN
            continualGatheringPolicy = PeerConnection.ContinualGatheringPolicy.GATHER_ONCE
            enableCpuOveruseDetection = false // takes the time a frame spends in a hardware encoder for load, and halves the frame rate
        }
        val gathered = CountDownLatch(1)
        val closedSent = AtomicBoolean(false)
        val holder = arrayOfNulls<DcAdapter>(1)
        val pcRef = arrayOfNulls<PeerConnection>(1)

        fun notifyClosed() {
            if (closedSent.compareAndSet(false, true)) {
                try { events.onClosed() } catch (_: Exception) {}
            }
        }

        val observer = object : PeerConnection.Observer {
            override fun onSignalingChange(s: PeerConnection.SignalingState) {}
            override fun onIceConnectionChange(s: PeerConnection.IceConnectionState) {}
            override fun onIceConnectionReceivingChange(b: Boolean) {}
            override fun onIceGatheringChange(s: PeerConnection.IceGatheringState) {
                if (s == PeerConnection.IceGatheringState.COMPLETE) gathered.countDown()
            }
            override fun onIceCandidate(c: IceCandidate) {}
            override fun onIceCandidatesRemoved(c: Array<out IceCandidate>) {}
            override fun onAddStream(s: MediaStream) {}
            override fun onRemoveStream(s: MediaStream) {}
            override fun onRenegotiationNeeded() {}
            override fun onConnectionChange(s: PeerConnection.PeerConnectionState) {
                if (s == PeerConnection.PeerConnectionState.FAILED || s == PeerConnection.PeerConnectionState.CLOSED) {
                    holder[0]?.fireClosed()
                    notifyClosed()
                }
            }
            override fun onDataChannel(dc: DataChannel) {
                if (dc.label() != "mydesk" || holder[0] != null) { dc.close(); return }
                val ad = DcAdapter(dc, pcRef, exec, events)
                holder[0] = ad
                ad.attach()
            }
        }

        val pc = factory.createPeerConnection(cfg, observer) ?: throw IllegalStateException("PeerConnection creation failed")
        pcRef[0] = pc
        var video: Pair<ScreenVideo, RtpTransceiver>? = null
        var sound: Pair<SoundTrack, RtpTransceiver>? = null
        try {
            await("setRemoteDescription") { o -> pc.setRemoteDescription(o, SessionDescription(SessionDescription.Type.OFFER, offerSdp)) }
            val ts = pc.transceivers // read once: every read disposes the objects the last one returned
            video = try { attachVideo(ts) } catch (_: Exception) { null }
            sound = try { attachSound(ts) } catch (_: Exception) { null }
            val created = await("createAnswer") { o -> pc.createAnswer(o, MediaConstraints()) }
                ?: throw IllegalStateException("no answer")
            val ans = if (sound == null) created else SessionDescription(created.type, opusStereo(created.description))
            sound?.first?.setOn(false) // before and after: nothing may record until the viewer asks
            await("setLocalDescription") { o -> pc.setLocalDescription(o, ans) }
            sound?.first?.setOn(false)
            if (video != null) pc.setBitrate(null, START_BITRATE, null) // the default, 300 kbit/s, makes the first seconds poor
            gathered.await(4, TimeUnit.SECONDS) // non-trickle: whatever was gathered by then goes into the SDP
            val sdp = pc.localDescription?.description ?: ans.description
            fun <T> kept(t: Pair<T, RtpTransceiver>?) = t?.takeIf { it.second.currentDirection == RtpTransceiver.RtpTransceiverDirection.SEND_ONLY }?.first
            return Session(pc, holder, sdp, kept(video), video?.first, kept(sound), sound?.first)
        } catch (e: Exception) {
            video?.first?.close()
            sound?.first?.close()
            try { pc.close(); pc.dispose() } catch (_: Exception) {}
            video?.first?.dispose()
            sound?.first?.dispose()
            throw e
        }
    }

    /** Sends the screen on the viewer's recvonly video transceiver, H.264 first (docs/PROTOCOL_P2P.md). */
    private fun attachVideo(ts: List<RtpTransceiver>): Pair<ScreenVideo, RtpTransceiver>? {
        val t = ts.firstOrNull { it.mediaType == MediaStreamTrack.MediaType.MEDIA_TYPE_VIDEO } ?: return null
        val codecs = factory.getRtpSenderCapabilities(MediaStreamTrack.MediaType.MEDIA_TYPE_VIDEO).codecs
        val (h264, rest) = codecs.partition { it.name.equals("H264", ignoreCase = true) }
        try { t.setCodecPreferences(h264 + rest) } catch (_: Exception) {} // else the offer's order
        val source = factory.createVideoSource(true) // screencast: keeps detail over frame rate
        val track = factory.createVideoTrack("screen", source)
        if (!t.sender.setTrack(track, true) || !t.setDirection(RtpTransceiver.RtpTransceiverDirection.SEND_ONLY)) {
            track.dispose()
            source.dispose()
            return null
        }
        return ScreenVideo(screenCapture, source, t.sender, maxEdge) to t
    }

    /** The phone's sound on the viewer's recvonly audio transceiver, unprocessed (no echo/noise/gain control). */
    private fun attachSound(ts: List<RtpTransceiver>): Pair<SoundTrack, RtpTransceiver>? {
        if (!playback.supported) return null
        val t = ts.firstOrNull { it.mediaType == MediaStreamTrack.MediaType.MEDIA_TYPE_AUDIO } ?: return null
        val raw = MediaConstraints()
        for (k in listOf("googEchoCancellation", "googAutoGainControl", "googNoiseSuppression", "googHighpassFilter")) {
            raw.mandatory.add(MediaConstraints.KeyValuePair(k, "false"))
        }
        val source = factory.createAudioSource(raw)
        val track = factory.createAudioTrack("sound", source)
        if (!t.sender.setTrack(track, true) || !t.setDirection(RtpTransceiver.RtpTransceiverDirection.SEND_ONLY)) {
            track.dispose()
            source.dispose()
            return null
        }
        return SoundTrack(playback, source, track, t.sender) to t
    }

    private fun await(what: String, call: (SdpObserver) -> Unit): SessionDescription? {
        val latch = CountDownLatch(1)
        var result: SessionDescription? = null
        var err: String? = null
        call(object : SdpObserver {
            override fun onCreateSuccess(d: SessionDescription) { result = d; latch.countDown() }
            override fun onSetSuccess() { latch.countDown() }
            override fun onCreateFailure(e: String?) { err = e ?: "failed"; latch.countDown() }
            override fun onSetFailure(e: String?) { err = e ?: "failed"; latch.countDown() }
        })
        if (!latch.await(4, TimeUnit.SECONDS)) throw IllegalStateException("$what timed out")
        err?.let { throw IllegalStateException("$what: $it") }
        return result
    }

    private companion object {
        const val H264 = "video/avc"
        const val START_BITRATE = 4_000_000 // as on Windows
    }

    private class Session(
        private val pc: PeerConnection,
        private val holder: Array<DcAdapter?>,
        override val answerSdp: String,
        override val video: VideoOut?, // only when the answer kept the track
        private val screen: ScreenVideo?,
        override val sound: SoundOut?, // likewise
        private val soundTrack: SoundTrack?,
    ) : RtcSession {
        private val closed = AtomicBoolean(false)
        override fun close() {
            if (!closed.compareAndSet(false, true)) return
            screen?.close() // no frame after this point
            soundTrack?.close()
            try { holder[0]?.dispose() } catch (_: Exception) {}
            try { pc.close() } catch (_: Exception) {}
            try { pc.dispose() } catch (_: Exception) {} // also disposes the track the sender owns
            screen?.dispose()
            soundTrack?.dispose()
        }
    }

    /** Wraps a WebRTC DataChannel; queues messages until core's onChannelOpen has returned. */
    private class DcAdapter(
        private val dc: DataChannel,
        private val pcRef: Array<PeerConnection?>,
        private val exec: java.util.concurrent.ExecutorService,
        private val events: RtcEvents,
    ) : DataChannelLike {
        private val lock = Any()
        private val queue = LinkedList<ByteArray>()
        private var ready = false
        private val opened = AtomicBoolean(false)
        private val closedFired = AtomicBoolean(false)
        @Volatile private var ip: String? = null

        override var onMessage: ((ByteArray) -> Unit)? = null
        override var onClose: (() -> Unit)? = null
        override val remoteIp: String? get() = ip
        override val bufferedAmount: Long get() = try { dc.bufferedAmount() } catch (_: Exception) { 0L }

        fun attach() {
            dc.registerObserver(object : DataChannel.Observer {
                override fun onBufferedAmountChange(prev: Long) {}
                override fun onStateChange() {
                    when (dc.state()) {
                        DataChannel.State.OPEN -> opened()
                        DataChannel.State.CLOSING, DataChannel.State.CLOSED -> fireClosed()
                        else -> {}
                    }
                }
                override fun onMessage(buffer: DataChannel.Buffer) {
                    val b = ByteArray(buffer.data.remaining())
                    buffer.data.get(b)
                    deliver(b)
                }
            })
            if (dc.state() == DataChannel.State.OPEN) opened()
        }

        private fun deliver(b: ByteArray) {
            synchronized(lock) {
                if (!ready) { queue.add(b); return }
            }
            onMessage?.invoke(b)
        }

        private fun opened() {
            if (!opened.compareAndSet(false, true)) return
            // never block the WebRTC signaling thread: stats callbacks need it
            exec.execute {
                ip = selectedRemoteIp()
                try { events.onChannelOpen(this) } catch (_: Exception) {}
                while (true) {
                    val m = synchronized(lock) { queue.poll() ?: run { ready = true; null } } ?: break
                    onMessage?.invoke(m)
                }
            }
        }

        private fun selectedRemoteIp(): String? {
            val pc = pcRef[0] ?: return null
            val latch = CountDownLatch(1)
            var found: String? = null
            try {
                pc.getStats { report: RTCStatsReport ->
                    try { found = pickRemoteIp(report) } catch (_: Exception) {}
                    latch.countDown()
                }
                latch.await(1500, TimeUnit.MILLISECONDS)
            } catch (_: Exception) {}
            return found
        }

        private fun pickRemoteIp(report: RTCStatsReport): String? {
            val stats = report.statsMap
            var pairId = stats.values.firstOrNull { it.type == "transport" }?.members?.get("selectedCandidatePairId") as? String
            if (pairId == null) {
                pairId = stats.values.firstOrNull {
                    it.type == "candidate-pair" && it.members["state"] == "succeeded" && it.members["nominated"] == true
                }?.id
            }
            val pair = stats[pairId] ?: return null
            val remote = stats[pair.members["remoteCandidateId"] as? String] ?: return null
            return (remote.members["address"] ?: remote.members["ip"]) as? String
        }

        override fun send(msg: ByteArray): Boolean = try {
            dc.send(DataChannel.Buffer(ByteBuffer.wrap(msg), true))
        } catch (_: Exception) { false }

        fun fireClosed() {
            if (closedFired.compareAndSet(false, true)) {
                // never on the signaling thread: closing waits for calls that other threads make to it (a deadlock)
                exec.execute { try { onClose?.invoke() } catch (_: Exception) {} }
            }
        }

        override fun close() {
            try { dc.close() } catch (_: Exception) {}
        }

        fun dispose() {
            try { dc.close() } catch (_: Exception) {}
            try { dc.unregisterObserver() } catch (_: Exception) {}
            try { dc.dispose() } catch (_: Exception) {}
        }
    }
}
