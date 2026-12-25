package io.kombify.speechkit.stt.system

import android.content.Context
import android.os.Build
import androidx.annotation.RequiresApi
import io.kombify.speechkit.log.VoiceLog
import io.kombify.speechkit.stt.streaming.StreamingSttSession
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.withContext

/** Picks how the platform recognizer hears a host that records from the press on. */
object SystemRecognizerSessions {

    /** Whether this process already saw the recognizer read the host's audio, or ignore it. */
    @Volatile
    private var readsHostAudio: Boolean? = null

    /**
     * A session the host feeds with its own recording where the recognizer
     * reads one, else the session that records the microphone itself. The first
     * call on a device asks the recognizer with a moment of silence.
     */
    suspend fun open(
        context: Context,
        preferOffline: Boolean = true,
        requireOnDevice: Boolean = false,
    ): StreamingSttSession {
        val factory = AndroidSpeechRecognizerHandle.factory(context, requireOnDevice)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU && readsHostAudio(context, factory)) {
            return FedSpeechRecognizerSession(factory, preferOffline)
        }
        return SystemSpeechRecognizerSession(context, preferOffline, requireOnDevice)
    }

    @RequiresApi(Build.VERSION_CODES.TIRAMISU)
    private suspend fun readsHostAudio(context: Context, factory: SpeechRecognizerHandle.Factory): Boolean {
        readsHostAudio?.let { return it }
        // Support cannot be asked for: a service that does not know the extra
        // listens to the microphone instead. A yes holds for this system build;
        // a no is asked again after a restart, since the service updates by itself.
        val store = context.applicationContext.getSharedPreferences(STORE, Context.MODE_PRIVATE)
        if (store.getString(KEY_READS_HOST_AUDIO, null) == Build.FINGERPRINT) {
            readsHostAudio = true
            return true
        }
        val answer = probe(factory) ?: return false
        VoiceLog.i(VoiceLog.DICTATION, "system recognizer reads host audio: $answer")
        readsHostAudio = answer
        if (answer) store.edit().putString(KEY_READS_HOST_AUDIO, Build.FINGERPRINT).apply()
        return answer
    }

    /** True when the recognizer reads the offered pipe, false when it ignores it, null when it could not start. */
    @RequiresApi(Build.VERSION_CODES.TIRAMISU)
    private suspend fun probe(factory: SpeechRecognizerHandle.Factory): Boolean? = withContext(Dispatchers.Main.immediate) {
        coroutineScope {
            val handle = runCatching { factory.create() }.getOrNull() ?: return@coroutineScope null
            val pipe = PcmPipe(this)
            try {
                pipe.offer(ByteArray(PROBE_BYTES))
                while (pipe.unreadBytes() < PROBE_BYTES) delay(POLL_MS)
                var refused = false
                var listening = false
                handle.startListening(
                    RecognitionRequest(partialResults = false, audioSource = pipe.read),
                    object : SpeechRecognizerHandle.Callbacks {
                        override fun onReady() {
                            listening = true
                        }
                        override fun onPartial(text: String) = Unit
                        override fun onResult(text: String) = Unit
                        override fun onError(errorCode: Int) {
                            refused = true
                        }
                    },
                )
                // A recognizer that listens but leaves the pipe alone uses the
                // microphone; one that never answered says nothing about it.
                var waited = 0L
                var listened = 0L
                while (pipe.unreadBytes() == PROBE_BYTES && !refused && waited < START_MS && listened < READ_MS) {
                    delay(POLL_MS)
                    if (listening) listened += POLL_MS else waited += POLL_MS
                }
                when {
                    pipe.unreadBytes() < PROBE_BYTES -> true
                    listened >= READ_MS -> false
                    else -> null
                }
            } finally {
                runCatching { handle.cancel() }
                runCatching { handle.destroy() }
                pipe.end()
                pipe.abandon()
            }
        }
    }

    private const val STORE = "speechkit_system_recognizer"
    private const val KEY_READS_HOST_AUDIO = "reads_host_audio_build"

    /** Silence, as much as the pipe takes before the recognizer reads. */
    private const val PROBE_BYTES = MAX_AHEAD_BYTES
    private const val START_MS = 5_000L
    private const val READ_MS = 2_000L
    private const val POLL_MS = 20L
}
