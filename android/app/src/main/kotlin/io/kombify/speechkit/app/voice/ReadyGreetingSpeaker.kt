package io.kombify.speechkit.app.voice

import android.content.Context
import android.speech.tts.TextToSpeech
import android.speech.tts.UtteranceProgressListener
import kotlinx.coroutines.CancellableContinuation
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeoutOrNull
import java.util.Locale
import java.util.UUID
import kotlin.coroutines.resume

/**
 * Speaks a short ready greeting when Voice Agent connects (`session_ready`).
 *
 * Uses SpeechKit's downloaded on-device neural voice ([NeuralVoiceEngine]) first,
 * falling back to Android's platform [TextToSpeech] with a strict timeout so a
 * missing TTS engine never delays opening the microphone.
 */
internal object ReadyGreetingSpeaker {
    private const val MAX_TTS_WAIT_MS = 3_500L

    @Volatile
    private var activeTts: TextToSpeech? = null

    suspend fun speak(
        context: Context,
        text: String,
        locale: Locale,
        maxWaitMs: Long = MAX_TTS_WAIT_MS,
    ) {
        if (text.isBlank()) return
        val appContext = context.applicationContext
        val spokeNeural = runCatching {
            NeuralVoiceEngine.get(appContext).speak(text, locale)
        }.getOrDefault(false)
        if (spokeNeural) return
        withTimeoutOrNull(maxWaitMs) {
            speakPlatformTts(appContext, text, locale)
        }
    }

    fun stop(context: Context) {
        runCatching { NeuralVoiceEngine.get(context.applicationContext).stop() }
        val current = activeTts
        activeTts = null
        runCatching {
            current?.stop()
            current?.shutdown()
        }
    }

    private suspend fun speakPlatformTts(context: Context, text: String, locale: Locale) {
        withContext(Dispatchers.Main) {
            suspendCancellableCoroutine<Unit> { cont ->
                val utteranceId = "speechkit-greeting-${UUID.randomUUID()}"
                var ttsRef: TextToSpeech? = null
                fun finish() {
                    val instance = ttsRef
                    if (activeTts === instance) activeTts = null
                    runCatching { instance?.shutdown() }
                    resumeOnce(cont)
                }
                val engine = TextToSpeech(context) { status ->
                    val instance = ttsRef
                    if (status != TextToSpeech.SUCCESS || instance == null || !cont.isActive) {
                        finish()
                        return@TextToSpeech
                    }
                    runCatching { instance.language = locale }
                    instance.setOnUtteranceProgressListener(object : UtteranceProgressListener() {
                        override fun onStart(id: String?) = Unit
                        override fun onDone(id: String?) {
                            if (id == utteranceId) finish()
                        }
                        @Deprecated("Deprecated in Java")
                        override fun onError(id: String?) {
                            if (id == utteranceId) finish()
                        }
                        override fun onError(id: String?, errorCode: Int) {
                            if (id == utteranceId) finish()
                        }
                    })
                    val queued = runCatching {
                        instance.speak(text, TextToSpeech.QUEUE_FLUSH, null, utteranceId)
                    }.getOrDefault(TextToSpeech.ERROR)
                    if (queued != TextToSpeech.SUCCESS) {
                        finish()
                    }
                }
                ttsRef = engine
                activeTts = engine
                cont.invokeOnCancellation {
                    if (activeTts === engine) activeTts = null
                    runCatching {
                        engine.stop()
                        engine.shutdown()
                    }
                }
            }
        }
    }

    private fun resumeOnce(cont: CancellableContinuation<Unit>) {
        if (cont.isActive) cont.resume(Unit)
    }
}
