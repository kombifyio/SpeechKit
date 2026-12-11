package io.kombify.speechkit.ime

import io.kombify.speechkit.audio.AudioCapture
import io.kombify.speechkit.audio.PcmPlaybackException
import io.kombify.speechkit.audio.PcmPlaybackQueue
import io.kombify.speechkit.log.VoiceLog
import io.kombify.speechkit.domain.ExecutionFailure
import io.kombify.speechkit.domain.ExecutionFailureKind
import io.kombify.speechkit.net.SpeechKitApiException
import io.kombify.speechkit.net.VoiceErrorClass
import io.kombify.speechkit.net.VoiceAgentEvent
import io.kombify.speechkit.net.VoiceAgentSessionDriver
import io.kombify.speechkit.net.VoiceAgentStartFrame
import io.kombify.speechkit.net.VoiceAgentUiState
import io.kombify.speechkit.net.VoiceAgentAudio
import io.kombify.speechkit.net.VoiceAgentSetupException
import io.kombify.speechkit.net.VoiceAgentWsClient
import io.kombify.speechkit.net.safeVoiceAgentCode
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import java.util.Locale

/**
 * Voice Agent mode for the input method: a spoken conversation inside the
 * keyboard window.
 *
 * The hard rule that separates it from dictation: **nothing is ever written
 * into the editor**. Dictation is a keyboard replacement and commits what you
 * said; the agent is a conversation you have while the editor waits
 * untouched. Mixing the two would put the agent's answers into whatever field
 * happened to have focus.
 *
 * The panel draws the shared `:voice-ui-compose` orb. Session phases map
 * through `toAuraState()` in this module so `:voice-ui-compose` never depends
 * on `:net`. `:ime` still must not depend on `:assistant`.
 */
class ImeVoiceAgentController(
    private val scope: CoroutineScope,
    private val controllerFactory: () -> VoiceAgentSessionDriver,
    private val audioCapture: AudioCapture,
    private val micPermission: MicPermissionGate,
    private val onReadyGreeting: (suspend (String, Locale) -> Unit)? = null,
    private val onCancelGreeting: (() -> Unit)? = null,
    private val onTurnCommitted: ((VoiceAgentUiState.Speaker, String) -> Unit)? = null,
) {

    private val _state = MutableStateFlow(VoiceAgentUiState())
    val state: StateFlow<VoiceAgentUiState> = _state.asStateFlow()
    private val _inputLevel = MutableStateFlow(0f)
    val inputLevel: StateFlow<Float> = _inputLevel.asStateFlow()
    private val _outputLevel = MutableStateFlow(0f)
    val outputLevel: StateFlow<Float> = _outputLevel.asStateFlow()
    private val _holding = MutableStateFlow(false)
    val holding: StateFlow<Boolean> = _holding.asStateFlow()

    // Controls never wait for the loudspeaker. The shared bound includes active playback.
    private val playback = PcmPlaybackQueue(VoiceAgentAudio.SERVER_SAMPLE_RATE)
    private var playbackFlush: (() -> Unit)? = null

    private var controller: VoiceAgentSessionDriver? = null
    private var eventsJob: Job? = null
    private var captureJob: Job? = null
    private var driverOutputLevelJob: Job? = null
    private var greetingJob: Job? = null
    private var policyListener: java.io.Closeable? = null
    private var ready = false
    private var holdRequested = false
    private var activeGreetingText: String? = null
    // A hands-free conversation (autoListen) reopens the microphone once an answer has finished
    // playing; otherwise the panel reads Listening while nothing is captured.
    private var handsFree = false
    private var answered = false

    // The permission answer comes back asynchronously through a trampoline
    // activity, so the provider the user picked before the dialog appeared has
    // to survive until the grant arrives.
    private var awaitingPermission = false
    private var pendingProvider: String? = null
    private var pendingModel: String? = null
    private var pendingLocale: String? = null
    private var pendingAutoGreet = false
    private var pendingAutoListen = false

    val isLive: Boolean get() = controller != null

    // The session's own phase follows the provider, which finishes a turn long
    // before the loudspeaker does (realtime models stream faster than playback).
    // The panel shows what the person hears: while reply audio is playing, the
    // phase reads Speaking, and it returns to the session's phase when it stops.
    private var sessionState = VoiceAgentUiState()
    private var audible = false
    private var audibleEnd: Job? = null

    private fun publish(state: VoiceAgentUiState = sessionState) {
        sessionState = state
        val heard = audible && !_holding.value &&
            state.phase in setOf(VoiceAgentUiState.Phase.Listening, VoiceAgentUiState.Phase.Processing)
        _state.value = if (heard) state.copy(phase = VoiceAgentUiState.Phase.Speaking) else state
    }

    private fun setAudible(value: Boolean) {
        if (audible == value) return
        audible = value
        publish()
        // The track still drains its buffer after the last write; the microphone (no echo
        // canceller on this source) opens once the loudspeaker has gone quiet.
        if (!value) scope.launch { kotlinx.coroutines.delay(HANDS_FREE_REOPEN_MS); resumeHandsFree() }
    }

    private fun resumeHandsFree() {
        val live = controller ?: return
        if (!handsFree || !answered || !ready || audible || live.capturesOwnAudio ||
            captureJob?.isActive == true || greetingJob?.isActive == true ||
            sessionState.phase != VoiceAgentUiState.Phase.Listening) return
        answered = false
        beginTurn()
    }

    /** One host consumer; playback runs in the queue's cancelable per-frame lifetime. */
    suspend fun consumeAudio(flush: () -> Unit = {}, play: suspend (ByteArray) -> Unit) {
        playbackFlush = flush
        try {
            playback.consume { pcm ->
                audibleEnd?.cancel()
                setAudible(true)
                _outputLevel.value = pcmLevel(pcm)
                try { play(pcm) } finally {
                    _outputLevel.value = 0f
                    // The next frame normally follows at once; a short gap means the reply ended.
                    audibleEnd = scope.launch { kotlinx.coroutines.delay(AUDIBLE_TAIL_MS); setAudible(false) }
                }
            }
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (failure: PcmPlaybackException) {
            fail(safeVoiceAgentCode(failure.code, "playback_failed"), "Voice playback failed")
        } finally {
            if (playbackFlush === flush) {
                playbackFlush = null
                stop()
                flush()
            }
        }
    }

    /**
     * Opens a conversation on [provider] — one of the realtime backend names
     * the server registers ("deepgram", "assemblyai", "openai", "gemini", …), or null
     * for whatever that server configured as its default. No-op while a
     * conversation is already live.
     *
     * When [autoGreet] is true (normal tap start), the agent speaks a brief
     * greeting as soon as `session_ready` arrives and opens the microphone
     * automatically right afterwards when [autoListen] is true. Push-to-talk
     * hold starts disable [autoGreet] so the agent never talks over the user.
     */
    fun start(
        provider: String? = null,
        model: String? = null,
        locale: String? = Locale.getDefault().toLanguageTag(),
        autoGreet: Boolean = true,
        autoListen: Boolean = true,
    ) {
        if (controller != null) return
        policyListener?.close()
        policyListener = io.kombify.speechkit.net.NetworkUseGuard.listen {
            val jobs = listOfNotNull(captureJob, eventsJob, greetingJob)
            stop()
            jobs
        }
        if (!micPermission.isGranted()) {
            awaitingPermission = true
            pendingProvider = provider
            pendingModel = model
            pendingLocale = locale
            pendingAutoGreet = autoGreet
            pendingAutoListen = autoListen
            micPermission.request()
            return
        }
        awaitingPermission = false
        open(provider, model, locale, autoGreet, autoListen)
    }

    /**
     * Result relay from [MicPermissionTrampolineActivity] via the host, so the
     * conversation the user asked for actually opens once the microphone is
     * granted instead of dead-ending at the permission prompt.
     */
    fun onMicPermissionResult(granted: Boolean) {
        // The host feeds every result to both controllers; only the one that
        // asked may act on it.
        if (!awaitingPermission) return
        awaitingPermission = false
        val provider = pendingProvider
        val model = pendingModel
        val locale = pendingLocale
        val autoGreet = pendingAutoGreet
        val autoListen = pendingAutoListen
        pendingProvider = null
        pendingModel = null
        pendingLocale = null
        pendingAutoGreet = false
        pendingAutoListen = false
        if (granted) {
            open(provider, model, locale, autoGreet, autoListen)
        } else {
            publish(sessionState.copy(
                phase = VoiceAgentUiState.Phase.Ended,
                error = "microphone permission denied",
                errorCode = ERROR_MIC_DENIED,
                errorClass = null,
            ))
        }
    }

    /** Streams the microphone while the user holds the talk control. */
    fun beginTurn() {
        greetingJob?.cancel()
        greetingJob = null
        onCancelGreeting?.invoke()
        holdRequested = true
        val live = controller ?: return
        if (!ready) return
        _holding.value = true
        if (sessionState.phase == VoiceAgentUiState.Phase.Speaking && activeGreetingText != null) {
            publish(sessionState.copy(phase = VoiceAgentUiState.Phase.Listening))
        } else {
            publish()
        }
        captureJob?.cancel()
        captureJob = scope.launch {
            runCatching {
                if (sessionState.phase == VoiceAgentUiState.Phase.Speaking || audible) live.cancelReply()
                live.startTurn()
                if (live.capturesOwnAudio) {
                    val driverLevel = live.inputLevel
                    if (driverLevel != null) {
                        driverLevel.collect { level -> _inputLevel.value = level }
                    }
                } else {
                    audioCapture.frames().collect { frame ->
                        _inputLevel.value = pcmLevel(frame)
                        live.sendAudio(frame)
                    }
                }
            }.onFailure { error ->
                _holding.value = false
                if (error is CancellationException) throw error
                if (controller !== live) return@launch
                VoiceLog.e(VoiceLog.AUDIO, "ime voice agent capture failed")
                fail("capture_failed", "Voice capture failed")
            }
            _inputLevel.value = 0f
        }
    }

    /** A held gesture cannot resume automatically after its permission dialog. */
    fun cancelPendingHoldPermission() {
        awaitingPermission = false
        pendingProvider = null
        pendingModel = null
        pendingLocale = null
        pendingAutoGreet = false
        pendingAutoListen = false
        holdRequested = false
        _holding.value = false
    }

    /** Sends an out-of-band text message (for example attached screen context) to the live session. */
    fun sendText(text: String) {
        val live = controller ?: return
        val trimmed = text.trim()
        if (trimmed.isEmpty()) return
        scope.launch { runCatching { live.sendText(trimmed) } }
    }

    /** Release: the user's turn ends, the agent answers, the session stays. */
    fun endTurn() {
        holdRequested = false
        _holding.value = false
        publish()
        captureJob?.cancel()
        captureJob = null
        _inputLevel.value = 0f
        val live = controller ?: return
        scope.launch { runCatching { live.endTurn() } }
    }

    /** Ends the conversation and releases the socket. */
    fun stop() {
        policyListener?.close(); policyListener = null
        ready = false
        handsFree = false
        answered = false
        holdRequested = false
        activeGreetingText = null
        _holding.value = false
        _inputLevel.value = 0f
        greetingJob?.cancel()
        greetingJob = null
        onCancelGreeting?.invoke()
        captureJob?.cancel()
        captureJob = null
        driverOutputLevelJob?.cancel()
        driverOutputLevelJob = null
        eventsJob?.cancel()
        eventsJob = null
        awaitingPermission = false
        pendingProvider = null
        pendingModel = null
        pendingLocale = null
        pendingAutoGreet = false
        pendingAutoListen = false
        discardPendingAudio()
        val live = controller ?: return
        controller = null
        scope.launch { runCatching { live.stop() } }
        // Keep whatever error the state already carries: a start that failed
        // calls stop() to clean up, and resetting to a fresh state here would
        // swallow the only explanation the panel has to show.
        val phase = if (sessionState.errorCode == ERROR_NO_SERVER) {
            VoiceAgentUiState.Phase.Inactive
        } else {
            VoiceAgentUiState.Phase.Ended
        }
        publish(sessionState.copy(phase = phase))
    }

    /**
     * Cancels active and queued speech, then flushes the registered host player.
     */
    fun discardPendingAudio() {
        _outputLevel.value = 0f
        playback.clear()
        playbackFlush?.invoke()
        audibleEnd?.cancel()
        setAudible(false)
    }

    private fun fail(code: String, message: String) {
        publish(sessionState.copy(phase = VoiceAgentUiState.Phase.Ended,
            error = message, errorCode = code, errorClass = null))
        stop()
    }

    private fun open(
        provider: String?,
        model: String?,
        locale: String?,
        autoGreet: Boolean,
        autoListen: Boolean,
    ) {
        // A new conversation starts from nothing: transcripts, queued speech
        // and the error of the previous one must not surface while this one
        // connects.
        discardPendingAudio()
        greetingJob?.cancel()
        greetingJob = null
        activeGreetingText = null
        publish(VoiceAgentUiState(phase = VoiceAgentUiState.Phase.Connecting))
        val live = controllerFactory()
        controller = live
        ready = false
        handsFree = autoListen
        answered = false
        val collecting = scope.launch(start = CoroutineStart.LAZY) {
            runCatching {
                val events = live.start(
                    VoiceAgentStartFrame(
                        provider = provider,
                        model = model,
                        locale = locale?.takeIf { it.isNotBlank() },
                    ),
                )
                if (controller !== live) return@launch
                ready = true
                driverOutputLevelJob?.cancel()
                driverOutputLevelJob = live.outputLevel?.let { levelFlow ->
                    scope.launch {
                        levelFlow.collect { level -> _outputLevel.value = level }
                    }
                }
                if (holdRequested) {
                    beginTurn()
                } else if (autoGreet) {
                    val targetLocale = locale?.takeIf { it.isNotBlank() }?.let(Locale::forLanguageTag) ?: Locale.getDefault()
                    val greeting = readyGreetingFor(targetLocale)
                    activeGreetingText = greeting
                    publish(sessionState.copy(
                        phase = VoiceAgentUiState.Phase.Speaking,
                        agentText = greeting,
                        latestSpeaker = VoiceAgentUiState.Speaker.AGENT,
                    ))
                    greetingJob = scope.launch {
                        runCatching { onReadyGreeting?.invoke(greeting, targetLocale) }
                        if (controller !== live) return@launch
                        if (sessionState.phase == VoiceAgentUiState.Phase.Speaking && activeGreetingText == greeting) {
                            publish(sessionState.copy(phase = VoiceAgentUiState.Phase.Listening))
                        }
                        if (autoListen && !_holding.value && !holdRequested) {
                            beginTurn()
                        }
                    }
                } else if (autoListen) {
                    beginTurn()
                }
                events.collect { event ->
                    if (controller !== live) return@collect
                    live.accept(event)
                    val next = live.state.value
                    val greeting = activeGreetingText
                    val greetingSpeaking = greetingJob?.isActive == true
                    val hasRealTranscript = next.userText.isNotBlank() || next.agentText.isNotBlank()
                    if (hasRealTranscript) {
                        activeGreetingText = null
                        publish(next)
                    } else if (greeting != null && next.phase == VoiceAgentUiState.Phase.Listening) {
                        publish(next.copy(
                            phase = if (greetingSpeaking) VoiceAgentUiState.Phase.Speaking else VoiceAgentUiState.Phase.Listening,
                            agentText = greeting,
                            latestSpeaker = VoiceAgentUiState.Speaker.AGENT,
                        ))
                    } else {
                        publish(next)
                    }
                    if (next.phase == VoiceAgentUiState.Phase.Processing || next.phase == VoiceAgentUiState.Phase.Speaking) {
                        answered = true
                        holdRequested = false
                        _holding.value = false
                        captureJob?.cancel()
                        captureJob = null
                        _inputLevel.value = 0f
                    }
                    when (event) {
                        is VoiceAgentEvent.Transcript -> {
                            if (event.done && event.text.isNotBlank()) {
                                val speaker = if (event.input) {
                                    VoiceAgentUiState.Speaker.USER
                                } else {
                                    VoiceAgentUiState.Speaker.AGENT
                                }
                                onTurnCommitted?.invoke(speaker, event.text.trim())
                            }
                        }
                        is VoiceAgentEvent.Audio -> {
                            activeGreetingText = null
                            if (!playback.offer(event.pcm)) {
                                fail(VoiceAgentWsClient.OVERFLOW_CODE, "Voice playback capacity exceeded")
                            }
                        }
                        VoiceAgentEvent.Interrupted -> discardPendingAudio()
                        is VoiceAgentEvent.Closed -> stop()
                        is VoiceAgentEvent.Failure -> if (event.fatal) stop()
                        else -> Unit
                    }
                    if (controller === live && next.phase == VoiceAgentUiState.Phase.Listening) resumeHandsFree()
                }
            }.onFailure { error ->
                // Ending a conversation cancels this job, and a cancellation is
                // not a failure to report: without this the panel's error line
                // showed "StandaloneCoroutine was cancelled" in red as the last
                // thing the user saw. Rethrowing rather than returning also
                // keeps the coroutine's cancellation contract, which
                // runCatching would otherwise swallow.
                if (error is CancellationException) throw error
                if (controller !== live) return@launch
                if (error is ExecutionFailure && error.message == io.kombify.speechkit.net.LOCAL_VOICE_HANDOFF_MESSAGE) {
                    stop()
                    return@launch
                }
                val setup = error as? VoiceAgentSetupException
                val execFailure = error as? ExecutionFailure
                val apiError = error as? SpeechKitApiException
                val noServer = setup == null && execFailure == null && error is IllegalStateException
                val planCode = VoicePanelController.planDenialCode(error)
                val execClass = when (execFailure?.kind) {
                    ExecutionFailureKind.AUTHORIZATION, ExecutionFailureKind.SAFETY -> VoiceErrorClass.RIGHT
                    ExecutionFailureKind.POLICY_DENIED -> VoiceErrorClass.LIMIT
                    ExecutionFailureKind.TRANSIENT, ExecutionFailureKind.UNAVAILABLE -> VoiceErrorClass.OUTAGE
                    else -> null
                }
                val apiClass = apiError?.errorClass ?: when (apiError?.httpStatus) {
                    401 -> VoiceErrorClass.OUTAGE
                    403 -> VoiceErrorClass.RIGHT
                    in 500..599 -> VoiceErrorClass.OUTAGE
                    else -> null
                }
                val resolvedClass = if (planCode == null) {
                    (setup?.errorClass ?: execClass ?: apiClass ?: VoiceErrorClass.forCode(setup?.code))?.shown()
                } else {
                    null
                }
                val resolvedCode = if (setup != null) {
                    safeVoiceAgentCode(setup.code, VoiceAgentWsClient.SETUP_FAILURE_CODE)
                } else if (noServer) {
                    ERROR_NO_SERVER
                } else if (execFailure != null) {
                    "firebase_live_${execFailure.kind.name.lowercase()}"
                } else {
                    planCode ?: "voice_session_failed"
                }
                VoiceLog.e(
                    VoiceLog.AGENT,
                    "ime conversation failed type=${error.javaClass.simpleName} http=${apiError?.httpStatus ?: "-"} code=$resolvedCode class=${resolvedClass?.wire ?: "-"}",
                )
                publish(sessionState.copy(
                    // Nothing finished: a missing server is a setup gap, not
                    // the end of a conversation. "Ended" reads as "Beendet".
                    phase = if (noServer) {
                        VoiceAgentUiState.Phase.Inactive
                    } else {
                        VoiceAgentUiState.Phase.Ended
                    },
                    error = when {
                        noServer -> "Voice Agent needs a configured server"
                        execFailure != null -> execFailure.message ?: "Voice conversation failed"
                        else -> "Voice conversation failed"
                    },
                    errorClass = resolvedClass,
                    // A profile without a server throws before a single frame
                    // moves; with no code the panel could only show the raw
                    // exception text, which reads like a server outage.
                    errorCode = resolvedCode,
                ))
                stop()
            }
        }
        eventsJob = collecting
        collecting.start()
    }

    companion object {
        private fun readyGreetingFor(locale: Locale): String =
            if (locale.language.equals("de", ignoreCase = true)) {
                "Hey, was kann ich für dich tun?"
            } else {
                "Hey, what can I do for you?"
            }

        private const val AUDIBLE_TAIL_MS = 350L
        private const val HANDS_FREE_REOPEN_MS = 250L

        /** Speech-calibrated PCM16 RMS; ambient floor stays zero. */
        private fun pcmLevel(pcm: ByteArray): Float {
            if (pcm.size < 2) return 0f
            var sum = 0.0
            for (i in 0 until pcm.size - 1 step 2) {
                val sample = ((pcm[i].toInt() and 255) or (pcm[i + 1].toInt() shl 8)).toShort().toDouble() / 32768.0
                sum += sample * sample
            }
            val rms = kotlin.math.sqrt(sum / (pcm.size / 2))
            if (rms < 0.008) return 0f
            return (kotlin.math.sqrt(rms) * 2.2).toFloat().coerceIn(0f, 1f)
        }

        /** The conversation never opened: no server is paired. */
        const val ERROR_NO_SERVER = "no_server"

        /** Same refusal as dictation's, so both panels can share one label. */
        const val ERROR_MIC_DENIED = VoicePanelController.ERROR_MIC_DENIED

        /** The mint was refused for plan reasons, same codes as dictation. */
        const val ERROR_PLAN_DENIED = VoicePanelController.ERROR_PLAN_DENIED
        const val ERROR_PLAN_BUDGET = VoicePanelController.ERROR_PLAN_BUDGET
    }
}
