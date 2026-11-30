package io.kombify.speechkit.app.keyboard

import android.content.Context
import io.kombify.speechkit.audio.AudioCapture
import io.kombify.speechkit.audio.MicAudioCapture
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.flow.flowOn
import kotlinx.coroutines.isActive
import java.io.File

/**
 * Development builds only: a recording bridge for virtual devices whose microphone and
 * speaker cannot carry real-time audio. Inactive unless `files/demo-audio/enabled` exists.
 *
 * When active, the keyboard microphone becomes a real-time paced 16 kHz mono source that
 * plays each WAV/PCM file dropped into `files/demo-audio/in/` once (silence otherwise),
 * and every Voice Agent playback chunk is also appended to `files/demo-audio/out/` with
 * its wall-clock time, so the spoken reply can be laid under the screen recording.
 * Nothing changes what is sent to or received from a provider.
 */
internal object DemoAudioBridge {
    private const val RATE = 16_000
    private const val CHUNK = RATE * 2 / 10

    private fun root(context: Context) = File(context.filesDir, "demo-audio")
    private fun active(context: Context) = File(root(context), "enabled").exists()

    fun capture(context: Context): AudioCapture {
        val app = context.applicationContext
        if (!active(app)) return MicAudioCapture()
        return AudioCapture {
            flow {
                val inbox = File(root(app), "in").apply { mkdirs() }
                val log = File(root(app), "events.log")
                var pending: ByteArray? = null
                var offset = 0
                var next = System.nanoTime()
                log.appendText("${System.currentTimeMillis()} capture_open\n")
                try {
                    while (currentCoroutineContext().isActive) {
                        if (pending == null) {
                            inbox.listFiles()?.minByOrNull { it.name }?.let { file ->
                                val bytes = file.readBytes()
                                pending = if (file.name.endsWith(".wav")) bytes.copyOfRange(44, bytes.size) else bytes
                                offset = 0
                                file.delete()
                                log.appendText("${System.currentTimeMillis()} inject_start ${file.name}\n")
                            }
                        }
                        val chunk = ByteArray(CHUNK)
                        pending?.let { source ->
                            val count = minOf(CHUNK, source.size - offset)
                            System.arraycopy(source, offset, chunk, 0, count)
                            offset += count
                            if (offset >= source.size) {
                                pending = null
                                log.appendText("${System.currentTimeMillis()} inject_end\n")
                            }
                        }
                        emit(chunk)
                        next += 100_000_000L
                        val wait = (next - System.nanoTime()) / 1_000_000L
                        if (wait > 0) delay(wait)
                    }
                } finally {
                    log.appendText("${System.currentTimeMillis()} capture_close\n")
                }
            }.flowOn(Dispatchers.IO)
        }
    }

    fun tee(context: Context, pcm: ByteArray) {
        val app = context.applicationContext
        if (!active(app)) return
        val out = File(root(app), "out").apply { mkdirs() }
        val data = File(out, "agent-24k.pcm")
        File(out, "agent-24k.index").appendText("${System.currentTimeMillis()} ${data.length()} ${pcm.size}\n")
        data.appendBytes(pcm)
    }
}
