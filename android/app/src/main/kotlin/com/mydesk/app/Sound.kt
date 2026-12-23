package com.mydesk.app

import android.Manifest
import android.annotation.SuppressLint
import android.content.Context
import android.content.pm.PackageManager
import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioManager
import android.media.AudioPlaybackCaptureConfiguration
import android.media.AudioRecord
import android.os.Build
import android.os.Handler
import android.os.Looper
import androidx.annotation.RequiresApi
import androidx.core.content.ContextCompat
import com.mydesk.core.SoundOut
import org.webrtc.AudioSource
import org.webrtc.AudioTrack
import org.webrtc.RtpSender
import org.webrtc.audio.JavaAudioDeviceModule
import java.lang.reflect.Field

/**
 * What the phone plays (AudioPlaybackCapture) as libwebrtc's recording device. The library only knows how to
 * record a microphone, and its audioRecordDataCallback setter is not wired up (1.3.10), so:
 *
 * The module is muted (the library then zeroes every buffer before the native side sees it). When its recording
 * thread starts, before its first read, the microphone AudioRecord is swapped for a playback-capture one, and
 * only after that succeeded is the module unmuted ([swapped]). Every other path stays muted: the microphone never
 * reaches a track. The library still opens the microphone for that instant; its samples are never read.
 *
 * Android records before the volume is applied, so a phone whose media volume is off would still be heard: then
 * the module is muted as well.
 *
 * shortcut: reflection on WebRtcAudioRecord.audioRecord; recheck [supported] and the read loop when the library
 * is updated or minification is switched on.
 */
internal class PlaybackSound(private val ctx: Context, private val screen: ScreenCapturer) {
    val module: JavaAudioDeviceModule = JavaAudioDeviceModule.builder(ctx.applicationContext)
        .setSampleRate(RATE)
        .setUseStereoInput(true)
        .setUseHardwareAcousticEchoCanceler(false)
        .setUseHardwareNoiseSuppressor(false)
        .setAudioRecordStateCallback(object : JavaAudioDeviceModule.AudioRecordStateCallback {
            override fun onWebRtcAudioRecordStart() = swap() // on the recording thread
            override fun onWebRtcAudioRecordStop() = stopped()
        })
        .createAudioDeviceModule()

    private val audio = ctx.getSystemService(AudioManager::class.java)
    private val main = Handler(Looper.getMainLooper())
    private var swapped = false // what is recorded is the playback, not the microphone
    private var silent = true
    private var recorder: Any? = null
    private var recordField: Field? = null

    init {
        module.setMicrophoneMute(true)
        try {
            val r = JavaAudioDeviceModule::class.java.getField("audioInput").get(module)!!
            recordField = r.javaClass.getDeclaredField("audioRecord").apply { isAccessible = true }
            recorder = r
        } catch (e: Exception) {
            android.util.Log.w("MyDesk", "sound is not available: $e")
        }
    }

    val supported: Boolean get() = Build.VERSION.SDK_INT >= 29 && recordField != null

    private fun permitted() = ContextCompat.checkSelfPermission(ctx, Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED

    fun available(): Boolean = supported && permitted() && screen.active

    /** Follows the media volume while recording. */
    private val followVolume = object : Runnable {
        override fun run() = synchronized(this@PlaybackSound) {
            if (!swapped) return
            val off = audio.isStreamMute(AudioManager.STREAM_MUSIC) || audio.getStreamVolume(AudioManager.STREAM_MUSIC) == 0
            if (off != silent) module.setMicrophoneMute(off)
            silent = off
            main.postDelayed(this, 500)
            Unit
        }
    }

    @Synchronized private fun stopped() {
        swapped = false
        silent = true
        main.removeCallbacks(followVolume)
        module.setMicrophoneMute(true)
    }

    @Synchronized private fun swap() {
        stopped()
        if (Build.VERSION.SDK_INT < 29 || !permitted()) return
        val f = recordField ?: return
        var mine: AudioRecord? = null
        try {
            val mic = f.get(recorder) as AudioRecord
            check(mic.sampleRate == RATE && mic.channelCount == 2) { "unexpected format" }
            val rec = playbackRecord() ?: return
            mine = rec
            rec.startRecording()
            check(rec.recordingState == AudioRecord.RECORDSTATE_RECORDING) { "playback capture did not start" }
            f.set(recorder, rec) // the library stops and releases whatever is in the field
            mine = null
            mic.stop()
            mic.release()
            check(f.get(recorder) === rec)
            swapped = true
            followVolume.run() // unmutes
        } catch (e: Exception) {
            android.util.Log.w("MyDesk", "playback capture: $e") // stays muted
        } finally {
            mine?.release()
        }
    }

    @RequiresApi(29)
    @SuppressLint("MissingPermission") // checked by the caller
    private fun playbackRecord(): AudioRecord? = screen.withProjection { p ->
        val config = AudioPlaybackCaptureConfiguration.Builder(p)
            .addMatchingUsage(AudioAttributes.USAGE_MEDIA)
            .addMatchingUsage(AudioAttributes.USAGE_GAME)
            .addMatchingUsage(AudioAttributes.USAGE_UNKNOWN)
            .build()
        val format = AudioFormat.Builder().setEncoding(AudioFormat.ENCODING_PCM_16BIT).setSampleRate(RATE)
            .setChannelMask(AudioFormat.CHANNEL_IN_STEREO).build()
        val min = AudioRecord.getMinBufferSize(RATE, AudioFormat.CHANNEL_IN_STEREO, AudioFormat.ENCODING_PCM_16BIT)
        AudioRecord.Builder().setAudioFormat(format).setBufferSizeInBytes(maxOf(min * 2, RATE / 5 * 4))
            .setAudioPlaybackCaptureConfig(config).build()
    }

    private companion object { const val RATE = 48_000 }
}

/** One connection's sound track. Off until the viewer asks: an inactive encoding records and sends nothing. */
internal class SoundTrack(
    private val capture: PlaybackSound, private val source: AudioSource, private val track: AudioTrack,
    private val sender: RtpSender,
) : SoundOut {
    private var closed = false

    override fun available() = capture.available()

    @Synchronized
    override fun setOn(on: Boolean) {
        if (closed) return
        try {
            track.setEnabled(on)
            val p = sender.parameters
            p.encodings.forEach { it.active = on }
            sender.setParameters(p)
        } catch (_: Exception) {}
    }

    /** Before the PeerConnection is disposed. */
    @Synchronized fun close() { closed = true }

    /** After the PeerConnection (which owns the track) is disposed. */
    fun dispose() {
        close()
        try { source.dispose() } catch (_: Exception) {}
    }
}
