package io.kombify.speechkit.app.voice

import android.content.Context
import android.graphics.Bitmap
import android.os.SystemClock
import io.kombify.speechkit.app.hybrid.HybridRuntime
import io.kombify.speechkit.domain.ExecutionFailure
import io.kombify.speechkit.log.VoiceLog
import io.kombify.speechkit.net.LocalSpeechAdapters
import io.kombify.speechkit.net.VoiceAgentEvent
import io.kombify.speechkit.net.VoiceAgentSessionDriver
import io.kombify.speechkit.net.VoiceAgentStartFrame
import io.kombify.speechkit.net.VoiceAgentStates
import io.kombify.speechkit.net.VoiceAgentUiState
import io.kombify.speechkit.net.reduceVoiceAgentState
import io.kombify.speechkit.stt.LocalSpeechAudio
import io.kombify.speechkit.stt.LocalSpeechLimits
import io.kombify.speechkit.stt.streaming.DictationSegmentOptions
import io.kombify.speechkit.stt.streaming.TranscriptEvent
import io.kombify.speechkit.stt.system.SystemSpeechRecognizerSession
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.receiveAsFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.ByteArrayOutputStream
import java.util.Locale
import kotlin.math.sin
import kotlin.math.sqrt

/**
 * Fully on-device inline Voice Agent driver for the keyboard panel.
 *
 * Keeps the user inside the keyboard's Opal Voice Agent surface in Local mode
 * instead of redirecting to Settings or `HybridActivity`:
 * 1. Captures speech locally via [LocalSpeechAdapters] PCM router when available,
 *    or falls back to Android's on-device [SystemSpeechRecognizerSession] (with
 *    live partial transcripts and live `onRmsChanged` audio levels).
 * 2. Generates a concise spoken reply on-device with Gemini Nano via
 *    [HybridRuntime.model] (which probes `STABLE` / `PREVIEW` / `PREVIEW_FAST`).
 * 3. Speaks the reply aloud via [ReadyGreetingSpeaker] (downloaded neural voice
 *    first, platform TTS fallback) with barge-in support on [cancelReply].
 */
internal class LocalVoiceAgentSessionDriver(
    context: Context,
    private val defaultLocale: Locale = Locale.getDefault(),
    private val screenContextProvider: () -> Bitmap? = { null },
    initialHistory: List<Pair<String, String>> = emptyList(),
) : VoiceAgentSessionDriver {

    private val appContext = context.applicationContext
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)

    private val _state = MutableStateFlow(VoiceAgentUiState())
    override val state: StateFlow<VoiceAgentUiState> = _state.asStateFlow()

    private val _inputLevel = MutableStateFlow(0f)
    override val inputLevel: StateFlow<Float> = _inputLevel.asStateFlow()

    private val _outputLevel = MutableStateFlow(0f)
    override val outputLevel: StateFlow<Float> = _outputLevel.asStateFlow()

    @Volatile
    private var useSystemRecognizer: Boolean = false

    override val capturesOwnAudio: Boolean
        get() = useSystemRecognizer

    private val events = Channel<VoiceAgentEvent>(Channel.UNLIMITED)
    private val pcmLock = Any()
    private val pcmBuffer = ByteArrayOutputStream()
    private var activeLocale: Locale = defaultLocale
    private var segmentOptions: DictationSegmentOptions = DictationSegmentOptions(language = defaultLocale.toLanguageTag())

    private var systemSession: SystemSpeechRecognizerSession? = null
    private var systemEventsJob: Job? = null
    private var systemLevelJob: Job? = null
    private var turnJob: Job? = null
    private var silenceWatchJob: Job? = null
    private var speakPulseJob: Job? = null

    private var turnActive = false
    private var hasSpokenInTurn = false
    private var lastSpeechAtMs = 0L

    private val history = ArrayList<Pair<String, String>>(initialHistory.takeLast(MAX_HISTORY_TURNS))

    override suspend fun start(options: VoiceAgentStartFrame): Flow<VoiceAgentEvent> {
        activeLocale = options.locale?.takeIf { it.isNotBlank() }?.let(Locale::forLanguageTag) ?: defaultLocale
        segmentOptions = DictationSegmentOptions(language = activeLocale.toLanguageTag())

        // Prefer PCM-based local router (Parakeet / ML Kit) when available; otherwise
        // fall back seamlessly to Android's on-device SpeechRecognizer so local Voice
        // Agent works out of the box without requiring a separate model download.
        val routerReady = withContext(Dispatchers.IO) {
            runCatching { LocalSpeechAdapters.router(appContext)?.available(segmentOptions) == true }
                .getOrDefault(false)
        }
        useSystemRecognizer = !routerReady
        VoiceLog.i(VoiceLog.AGENT, "local inline voice agent ready capture=${if (useSystemRecognizer) "system_stt" else "pcm_router"}")
        events.trySend(VoiceAgentEvent.State(VoiceAgentStates.LISTENING, "session_ready"))
        return events.receiveAsFlow()
    }

    override fun accept(event: VoiceAgentEvent) {
        _state.value = reduceVoiceAgentState(_state.value, event)
    }

    override suspend fun startTurn() {
        cancelReply()
        synchronized(pcmLock) { pcmBuffer.reset() }
        turnActive = true
        hasSpokenInTurn = false
        lastSpeechAtMs = SystemClock.elapsedRealtime()
        events.trySend(VoiceAgentEvent.State(VoiceAgentStates.LISTENING))

        if (useSystemRecognizer) {
            startSystemTurn()
        } else {
            startPcmSilenceWatchdog()
        }
    }

    override suspend fun sendAudio(pcm: ByteArray) {
        if (useSystemRecognizer || !turnActive || pcm.isEmpty()) return
        synchronized(pcmLock) {
            if (pcmBuffer.size() + pcm.size <= LocalSpeechLimits.MAX_PCM_BYTES) {
                pcmBuffer.write(pcm)
            }
        }
        val level = normalizedPcmLevel(pcm)
        if (level >= SPEECH_THRESHOLD) {
            hasSpokenInTurn = true
            lastSpeechAtMs = SystemClock.elapsedRealtime()
        }
    }

    override suspend fun endTurn() {
        if (!turnActive) return
        turnActive = false
        silenceWatchJob?.cancel()
        silenceWatchJob = null

        if (useSystemRecognizer) {
            runCatching { systemSession?.finishSegment() }
            return
        }

        val audioBytes = synchronized(pcmLock) {
            val copy = pcmBuffer.toByteArray()
            pcmBuffer.reset()
            copy
        }
        if (audioBytes.size < MIN_PCM_BYTES || !hasSpokenInTurn) {
            events.trySend(VoiceAgentEvent.State(VoiceAgentStates.LISTENING))
            return
        }
        processPcmTurn(audioBytes)
    }

    override suspend fun sendText(text: String) {
        val trimmed = text.trim()
        if (trimmed.isEmpty()) return
        cancelReply()
        events.trySend(VoiceAgentEvent.Transcript(input = true, text = trimmed, done = true))
        answerPrompt(trimmed)
    }

    override suspend fun respondToTool(id: String, name: String, response: Map<String, Any?>) = Unit

    override suspend fun advanceStep(reason: String?) = Unit

    override suspend fun cancelReply() {
        turnJob?.cancel()
        turnJob = null
        speakPulseJob?.cancel()
        speakPulseJob = null
        _outputLevel.value = 0f
        ReadyGreetingSpeaker.stop(appContext)
        if (_state.value.phase == VoiceAgentUiState.Phase.Speaking) {
            events.trySend(VoiceAgentEvent.Interrupted)
            events.trySend(VoiceAgentEvent.State(VoiceAgentStates.LISTENING))
        }
    }

    override suspend fun stop() {
        turnActive = false
        silenceWatchJob?.cancel()
        silenceWatchJob = null
        turnJob?.cancel()
        turnJob = null
        speakPulseJob?.cancel()
        speakPulseJob = null
        _inputLevel.value = 0f
        _outputLevel.value = 0f
        ReadyGreetingSpeaker.stop(appContext)
        val oldSystem = systemSession
        systemSession = null
        systemLevelJob?.cancel()
        systemLevelJob = null
        systemEventsJob?.cancel()
        systemEventsJob = null
        if (oldSystem != null) {
            runCatching { oldSystem.close() }
        }
        synchronized(pcmLock) { pcmBuffer.reset() }
        events.close()
        scope.cancel()
        _state.value = _state.value.copy(phase = VoiceAgentUiState.Phase.Ended)
    }

    private fun startPcmSilenceWatchdog() {
        silenceWatchJob?.cancel()
        silenceWatchJob = scope.launch {
            while (isActive && turnActive) {
                delay(250L)
                val now = SystemClock.elapsedRealtime()
                val elapsed = now - lastSpeechAtMs
                if (hasSpokenInTurn && elapsed >= LOCAL_TURN_PAUSE_MS) {
                    endTurn()
                    return@launch
                }
            }
        }
    }

    private suspend fun startSystemTurn() {
        releaseSystemSession()
        val session = SystemSpeechRecognizerSession(appContext, preferOffline = true, requireOnDevice = false)
        systemSession = session
        systemLevelJob = scope.launch {
            session.inputLevel.collect { level ->
                _inputLevel.value = level
            }
        }
        systemEventsJob = scope.launch {
            session.events.collect { event ->
                if (systemSession !== session) return@collect
                when (event) {
                    is TranscriptEvent.SegmentReady -> Unit
                    is TranscriptEvent.Draft -> {
                        if (event.text.isNotBlank()) {
                            events.trySend(VoiceAgentEvent.Transcript(input = true, text = event.text, done = false))
                        }
                    }
                    is TranscriptEvent.Final -> {
                        turnActive = false
                        _inputLevel.value = 0f
                        val spoken = event.text.trim()
                        if (spoken.isNotEmpty()) {
                            events.trySend(VoiceAgentEvent.Transcript(input = true, text = spoken, done = true))
                            answerPrompt(spoken)
                        } else {
                            events.trySend(VoiceAgentEvent.State(VoiceAgentStates.LISTENING))
                        }
                    }
                    is TranscriptEvent.SegmentDone -> Unit
                    is TranscriptEvent.Failure -> {
                        turnActive = false
                        _inputLevel.value = 0f
                        events.trySend(
                            VoiceAgentEvent.Failure(
                                code = event.code,
                                message = event.message,
                                fatal = false,
                            ),
                        )
                        events.trySend(VoiceAgentEvent.State(VoiceAgentStates.LISTENING))
                    }
                    is TranscriptEvent.Closed -> Unit
                }
            }
        }
        session.startSegment(segmentOptions)
    }

    private fun releaseSystemSession() {
        systemLevelJob?.cancel()
        systemLevelJob = null
        systemEventsJob?.cancel()
        systemEventsJob = null
        val old = systemSession
        systemSession = null
        _inputLevel.value = 0f
        if (old != null) {
            scope.launch { runCatching { old.close() } }
        }
    }

    private fun processPcmTurn(pcm: ByteArray) {
        turnJob?.cancel()
        turnJob = scope.launch {
            events.trySend(VoiceAgentEvent.State(VoiceAgentStates.PROCESSING))
            val spoken = try {
                withContext(Dispatchers.IO) {
                    val router = LocalSpeechAdapters.router(appContext)
                        ?: error("No local speech engine available")
                    router.transcribe(LocalSpeechAudio.Pcm16(pcm), segmentOptions).text.trim()
                }
            } catch (cancelled: CancellationException) {
                throw cancelled
            } catch (error: Exception) {
                VoiceLog.w(VoiceLog.AGENT, "local voice agent transcription failed: ${error.javaClass.simpleName}")
                events.trySend(
                    VoiceAgentEvent.Failure(
                        code = "local_stt_failed",
                        message = error.message ?: "Local speech recognition failed",
                        fatal = false,
                    ),
                )
                events.trySend(VoiceAgentEvent.State(VoiceAgentStates.LISTENING))
                return@launch
            } finally {
                pcm.fill(0)
            }
            if (spoken.isEmpty()) {
                events.trySend(VoiceAgentEvent.State(VoiceAgentStates.LISTENING))
                return@launch
            }
            events.trySend(VoiceAgentEvent.Transcript(input = true, text = spoken, done = true))
            answerPrompt(spoken)
        }
    }

    private fun answerPrompt(userUtterance: String) {
        turnJob?.cancel()
        turnJob = scope.launch {
            events.trySend(VoiceAgentEvent.State(VoiceAgentStates.PROCESSING))
            val screenBitmap = screenContextProvider()?.takeUnless { it.isRecycled }
            val reply = try {
                withContext(Dispatchers.IO) {
                    val prompt = buildConversationalPrompt(userUtterance, hasScreen = screenBitmap != null)
                    val model = HybridRuntime.model(appContext)
                    if (screenBitmap != null) {
                        try {
                            model.generateOnDevice(prompt, image = screenBitmap).text.trim()
                        } catch (cancelled: CancellationException) {
                            throw cancelled
                        } catch (_: Exception) {
                            // Fall back cleanly to text-only if on-device multimodal is unavailable on this hardware.
                            model.generateOnDevice(buildConversationalPrompt(userUtterance, hasScreen = false)).text.trim()
                        }
                    } else {
                        model.generateOnDevice(prompt).text.trim()
                    }
                }
            } catch (cancelled: CancellationException) {
                throw cancelled
            } catch (error: ExecutionFailure) {
                VoiceLog.w(VoiceLog.AGENT, "local voice agent inference failed kind=${error.kind}")
                val fallbackMsg = unavailableReply(activeLocale)
                events.trySend(VoiceAgentEvent.Transcript(input = false, text = fallbackMsg, done = true))
                speakReply(fallbackMsg)
                return@launch
            } catch (error: Exception) {
                VoiceLog.w(VoiceLog.AGENT, "local voice agent inference failed: ${error.javaClass.simpleName}")
                val fallbackMsg = unavailableReply(activeLocale)
                events.trySend(VoiceAgentEvent.Transcript(input = false, text = fallbackMsg, done = true))
                speakReply(fallbackMsg)
                return@launch
            }
            val cleanReply = reply.ifBlank { unavailableReply(activeLocale) }
            history.add(userUtterance to cleanReply)
            if (history.size > MAX_HISTORY_TURNS) history.removeAt(0)
            events.trySend(VoiceAgentEvent.Transcript(input = false, text = cleanReply, done = true))
            speakReply(cleanReply)
        }
    }

    private suspend fun speakReply(text: String) {
        events.trySend(VoiceAgentEvent.State(VoiceAgentStates.SPEAKING))
        speakPulseJob?.cancel()
        speakPulseJob = scope.launch {
            var t = 0.0
            while (isActive) {
                _outputLevel.value = (0.48 + 0.32 * sin(t) + 0.14 * sin(t * 2.3)).toFloat().coerceIn(0.2f, 0.95f)
                t += 0.35
                delay(45L)
            }
        }
        try {
            ReadyGreetingSpeaker.speak(appContext, text, activeLocale, maxWaitMs = MAX_REPLY_TTS_WAIT_MS)
        } finally {
            speakPulseJob?.cancel()
            speakPulseJob = null
            _outputLevel.value = 0f
        }
        events.trySend(VoiceAgentEvent.State(VoiceAgentStates.LISTENING))
    }

    private fun buildConversationalPrompt(utterance: String, hasScreen: Boolean = false): String = buildString {
        val german = activeLocale.language.equals("de", ignoreCase = true)
        if (german) {
            appendLine("Du bist der lokale SpeechKit-Sprachassistent.")
            appendLine("Antworte kurz, natürlich und direkt auf Deutsch in 1 bis 3 Sätzen ohne Markdown.")
            if (hasScreen) {
                appendLine("Der Nutzer hat einen Screenshot des aktuellen Bildschirms beigefügt. Beziehe dich direkt auf den sichtbaren Bildschirminhalt.")
            }
        } else {
            appendLine("You are the local SpeechKit voice assistant.")
            appendLine("Reply concisely and naturally in 1 to 3 spoken sentences without markdown.")
            if (hasScreen) {
                appendLine("The user attached a screenshot of their current screen. Answer directly using what is visible on the screen.")
            }
        }
        if (history.isNotEmpty()) {
            appendLine()
            for ((u, a) in history) {
                appendLine("User: $u")
                appendLine("Assistant: $a")
            }
        }
        appendLine()
        append("User: ")
        appendLine(utterance)
        append("Assistant:")
    }

    private fun unavailableReply(locale: Locale): String =
        if (locale.language.equals("de", ignoreCase = true)) {
            "On-Device-KI ist auf diesem Gerät gerade nicht bereit. Prüfe das Gemini-Nano-Modell auf dem Startbildschirm oder wechsle in den Cloud-Modus."
        } else {
            "On-device AI is not ready on this device yet. Check Gemini Nano on the Home screen or switch to Cloud mode."
        }

    private companion object {
        const val SPEECH_THRESHOLD = 0.14f
        const val LOCAL_TURN_PAUSE_MS = 2_400L
        const val MIN_PCM_BYTES = 16_000 * 2 / 3 // ~330 ms
        const val MAX_HISTORY_TURNS = 4
        const val MAX_REPLY_TTS_WAIT_MS = 18_000L

        fun normalizedPcmLevel(pcm: ByteArray): Float {
            if (pcm.size < 2) return 0f
            var sum = 0.0
            for (i in 0 until pcm.size - 1 step 2) {
                val sample = ((pcm[i].toInt() and 255) or (pcm[i + 1].toInt() shl 8)).toShort().toDouble() / 32768.0
                sum += sample * sample
            }
            val rms = sqrt(sum / (pcm.size / 2))
            if (rms < 0.008) return 0f
            return (sqrt(rms) * 2.2).toFloat().coerceIn(0f, 1f)
        }
    }
}
