package org.sagarsetu.app.media

import android.content.Context
import android.media.MediaRecorder
import android.os.Build
import java.io.File

/**
 * Voice notes for reporters who prefer speaking to typing. AAC mono at
 * 16 kHz / 24 kbit/s is about 180 KB per minute, intelligible speech that
 * fits through 2G. Capped at 60 s.
 */
class VoiceRecorder(private val context: Context) {
    private var recorder: MediaRecorder? = null
    private var file: File? = null

    val isRecording get() = recorder != null

    fun start(output: File) {
        check(recorder == null) { "already recording" }
        val r = if (Build.VERSION.SDK_INT >= 31) MediaRecorder(context) else @Suppress("DEPRECATION") MediaRecorder()
        r.setAudioSource(MediaRecorder.AudioSource.MIC)
        r.setOutputFormat(MediaRecorder.OutputFormat.MPEG_4)
        r.setAudioEncoder(MediaRecorder.AudioEncoder.AAC)
        r.setAudioChannels(1)
        r.setAudioSamplingRate(16_000)
        r.setAudioEncodingBitRate(24_000)
        r.setMaxDuration(MAX_MILLIS)
        r.setOutputFile(output.absolutePath)
        r.prepare()
        r.start()
        recorder = r
        file = output
    }

    /** Returns the recorded file, or null if it was too short to be useful. */
    fun stop(): File? {
        val r = recorder ?: return null
        val f = file
        recorder = null
        file = null
        return try {
            r.stop()
            f?.takeIf { it.length() > 0 }
        } catch (e: RuntimeException) { // stop() right after start(): no data
            f?.delete()
            null
        } finally {
            r.release()
        }
    }

    companion object {
        const val MAX_MILLIS = 60_000
    }
}
