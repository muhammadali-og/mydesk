package com.mydesk.core

import java.nio.ByteBuffer

/** ICE server description handed to [RtcFactory]. */
data class IceServer(val urls: List<String>, val username: String? = null, val credential: String? = null)

/** AND-app: org.webrtc implementation. Called on a core worker thread (may block, up to ~4 s for gathering). */
interface RtcFactory {
    /** Apply [offerSdp], create the answer, wait for ICE gathering (max 4 s) and return a session whose answerSdp is complete (non-trickle). */
    fun answer(offerSdp: String, ice: List<IceServer>, events: RtcEvents): RtcSession
}

interface RtcSession {
    /** Complete answer SDP after gathering. */
    val answerSdp: String
    /** The screen's video track, when the offer asked for one and it was negotiated; else JPEG frames. */
    val video: VideoOut? get() = null
    /** The sound's audio track, when the offer asked for one and this device can send sound. */
    val sound: SoundOut? get() = null
    fun close()
}

/** The screen as a WebRTC video track (docs/PROTOCOL_P2P.md "Video track"). AND-app: libwebrtc's encoder. */
interface VideoOut {
    /** The picture size for the screen as it is now, at [scale] (0.25-1). */
    fun size(scale: Double): Pair<Int, Int>
    /**
     * From now on the screen goes out at this size: every change, at most [fps] a second, and a still screen once
     * a second. Called again when anything here changes. [maxBitrate] in bits/s.
     */
    fun start(w: Int, h: Int, fps: Int, maxBitrate: Int)
    /** Sends a picture now, also of a still screen. */
    fun refresh()
    /** No more pictures until the next [start]. */
    fun stop()
}

/** The device's sound as a WebRTC audio track (docs/PROTOCOL_P2P.md "Audio track"); starts switched off. */
interface SoundOut {
    /** Whether sound can be captured right now (permission given, screen capture running). Cheap. */
    fun available(): Boolean
    fun setOn(on: Boolean)
}

interface RtcEvents {
    /** The data channel labelled "mydesk" opened. Core installs onMessage/onClose inside this call; the app must not
     *  deliver messages received before this callback returns (queue them) or they will be lost. */
    fun onChannelOpen(ch: DataChannelLike)
    fun onClosed()
}

/** Raw data channel messages; the `flag||payload` framing lives in core. */
interface DataChannelLike {
    fun send(msg: ByteArray): Boolean
    val bufferedAmount: Long
    /** Remote IP of the selected ICE candidate pair, or null if unknown. */
    val remoteIp: String?
    var onMessage: ((ByteArray) -> Unit)?
    var onClose: (() -> Unit)?
    fun close()
}

/** Pixel buffer; 4 bytes per pixel (RGBA or ARGB, whatever the JpegEncoder expects). */
class ScreenFrame(val w: Int, val h: Int, val rowStride: Int, val pixelStride: Int, val buf: ByteBuffer)

interface ScreenSource {
    val width: Int
    val height: Int
    /** Whether the screen can be seen right now. Cheap, unlike [frame]. */
    fun ready(): Boolean = frame() != null
    /** Latest frame or null if none is available yet. May return the same frame repeatedly. */
    fun frame(): ScreenFrame?
}

/** Must be safe to call from several threads concurrently. Frames passed in are packed (pixelStride 4, rowStride w*4). */
interface JpegEncoder {
    fun encode(frame: ScreenFrame, x: Int, y: Int, w: Int, h: Int, quality: Int): ByteArray
}

/**
 * Input injection. Pointer coordinates are PIXELS in the ScreenSource coordinate space (width x height).
 * Scroll is in wheel notches (1.0 = one notch, positive = content scrolls down).
 * key() names: DOM names mapped to Android: "Back", "Home", "Recents", "Enter", "Backspace", "Tab", "Delete",
 * "ArrowUp/Down/Left/Right", "PageUp", "PageDown", "MoveHome" (the Home key of a real keyboard), others passed through.
 */
interface InputSink {
    fun pointer(x: Float, y: Float, action: String /* move|down|up|click|dblclick|rightclick */)
    fun scroll(dx: Float, dy: Float)
    fun text(s: String)
    fun key(name: String)
    /** Ctrl+A, C, X or V in the text field that has the focus; [k] is the letter. */
    fun edit(k: String) {}
    fun available(): Boolean
    /** False where this build can never control the device. */
    val controllable: Boolean get() = true
    /** Locks the screen; false if this device can't. */
    fun lock(): Boolean = false
    /** Whether viewers' drawings can be shown on the screen. */
    fun canDraw(): Boolean = false
    /** [board] changed: show what is on it. */
    fun drawing(board: DrawBoard) {}
}

/** [why]: one sentence for the viewer's user when what was copied can't be sent. */
class ClipText(val text: String, val why: String = "")

interface ClipboardSink {
    fun get(): ClipText
    fun set(text: String)
}

interface HostUi {
    /** Ask the device owner. Call [answer] with "accept" | "view" | "reject" (or use MyDeskHost.respond(rid, action)). */
    fun askUser(name: String, ip: String, answer: (String) -> Unit)
    /** State changed (sessions/pending/chat/presence); re-read stateJson(). May be called from any thread. */
    fun changed()
    fun log(s: String)
    /** Tell the device owner something they should see (a session started, sign-in was locked). */
    fun notice(title: String, text: String) {}
    /** A viewer wrote to the device owner. */
    fun chat(name: String, text: String) {}
}

interface Store {
    fun get(k: String): String?
    fun put(k: String, v: String?)
}

/** ECDSA P-256 identity. The app may back this with AndroidKeyStore. */
interface IdentityKey {
    /** SubjectPublicKeyInfo DER of the P-256 public key. */
    val spki: ByteArray
    /** ECDSA-P256-SHA256 over msg as raw 64-byte r||s. */
    fun signRaw(msg: ByteArray): ByteArray
}
