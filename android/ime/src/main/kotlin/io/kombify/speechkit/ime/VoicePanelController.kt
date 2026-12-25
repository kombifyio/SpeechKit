package io.kombify.speechkit.ime

import android.os.SystemClock
import android.view.inputmethod.EditorInfo
import android.view.inputmethod.ExtractedTextRequest
import android.view.inputmethod.InputConnection
import io.kombify.speechkit.audio.AudioCapture
import io.kombify.speechkit.ime.host.VoiceInputHost
import io.kombify.speechkit.ime.host.isDictationBlocked
import io.kombify.speechkit.log.VoiceLog
import io.kombify.speechkit.net.PlanDenial
import io.kombify.speechkit.net.SpeechKitApiException
import io.kombify.speechkit.net.VoiceErrorClass
import io.kombify.speechkit.stt.LANGUAGE_MULTI
import io.kombify.speechkit.stt.streaming.DictationSegmentOptions
import io.kombify.speechkit.stt.streaming.StreamingSttSession
import io.kombify.speechkit.stt.streaming.TranscriptEvent
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.isActive
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.withContext
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock

/** Panel FSM states. See [VoicePanelController] for the transition map. */
sealed interface VoicePanelState {
    /** Bound to an editor, mic idle, ready to dictate. */
    data object Idle : VoicePanelState

    /** Password/TYPE_NULL editor: dictation refused, mic disabled. */
    data object Blocked : VoicePanelState

    /** Waiting for the RECORD_AUDIO grant (trampoline in flight). */
    data object NeedsMicPermission : VoicePanelState

    /** Session mint + WS handshake in flight. */
    data object Connecting : VoicePanelState

    /** Mic open, audio streaming; [draft] is the live composing text. */
    data class Listening(val draft: String = "") : VoicePanelState

    /** Mic released; waiting for the segment's final transcript. */
    data object Finishing : VoicePanelState

    /** Final committed to the editor; transient until SegmentDone. */
    data class Committed(val text: String) : VoicePanelState

    /** Recoverable failure; [retryable] gates the one-tap retry chip. */
    data class Error(
        val code: String,
        val message: String,
        val retryable: Boolean = true,
    ) : VoicePanelState
}

/** Runtime-permission seam; the real gate launches the trampoline activity. */
interface MicPermissionGate {
    fun isGranted(): Boolean

    /** Fire-and-forget; the answer arrives via [VoicePanelController.onMicPermissionResult]. */
    fun request()
}

/**
 * UI-agnostic FSM driving one voice-input panel:
 *
 * ```
 * Idle -> NeedsMicPermission -> Connecting -> Listening(draft) -> Finishing
 *      -> Committed -> Idle            (happy path)
 *      -> Error(retryable) -> Connecting (one-tap retry)
 * Blocked                              (password/TYPE_NULL editors, terminal
 *                                       until the next showPanel)
 * ```
 *
 * InputConnection semantics (the part hosts must not re-implement):
 * - Draft  -> atomic diff replacement (`beginBatchEdit` / `deleteSurroundingText`
 *   / `commitText`) verified against `getTextBeforeCursor`, never relying on
 *   `setComposingText` (which HeliBoard's `InputLogic.onUpdateSelection` clears
 *   on external cursor moves, otherwise causing cumulative drafts to duplicate).
 * - Final  -> atomic replacement of any live draft into the final transcript,
 *   with automatic leading-space separation when appending to existing text.
 * - Failure -> removes any unverified live draft if still intact at the cursor
 *   and calls `finishComposingText()` defensively.
 * - Target check -> the field is read when the transcript is about to land, not
 *   on a timer: a message sent while the segment was still transcribing (the
 *   field emptied after it held text, or the text before the cursor at the
 *   press is gone from it) never receives that segment, so a Send can never
 *   carry the transcript into the next message ([noteTargetText],
 *   [onTargetSent]).
 *
 * One warm [StreamingSttSession] is reused across mic presses while the
 * panel is shown (the controller-side keepalive lives in `:net`); the session
 * is released on [hidePanel]/[shutdown] so it never pins the server's
 * per-identity slot while the keyboard is away.
 */
class VoicePanelController(
    private val scope: CoroutineScope,
    private val sessionFactory: suspend (DictationSegmentOptions) -> StreamingSttSession,
    private val audioCapture: AudioCapture,
    private val micPermission: MicPermissionGate,
    initialLanguage: String = LANGUAGE_MULTI,
) : VoiceInputHost {

    private val _state = MutableStateFlow<VoicePanelState>(VoicePanelState.Idle)
    val state: StateFlow<VoicePanelState> = _state.asStateFlow()

    private val _language = MutableStateFlow(initialLanguage)
    val language: StateFlow<String> = _language.asStateFlow()

    private val _inputLevel = MutableStateFlow(0f)
    val inputLevel: StateFlow<Float> = _inputLevel.asStateFlow()

    override var listener: VoiceInputHost.Listener? = null

    private var inputConnection: InputConnection? = null
    private var session: StreamingSttSession? = null
    private var sessionOptions: DictationSegmentOptions? = null
    private var eventsJob: Job? = null
    private var captureJob: Job? = null
    private var levelJob: Job? = null
    private var silenceWatchJob: Job? = null
    private var openingJob: Job? = null
    private var policyListener: java.io.Closeable? = null
    private var hasSpokenInSegment = false
    private var finishWhenOpen = false

    /**
     * The speech of a press whose session never opened. [retry] sends it with
     * the next session, so an unreachable server costs a tap and not the words.
     * In memory only; a new press, another field or a closed panel drops it.
     */
    private var unsentSpeech: List<ByteArray> = emptyList()
    private var lastActivityAtMs = 0L
    private var lastDraftText = ""
    private var editorDraftText = ""
    private var editorLeadingSpace: String? = null
    private var lastCommittedSegmentId = -1L
    private var lastCommittedText: String? = null

    /** Up to [TARGET_ANCHOR_CHARS] of the text before the cursor when the press started. */
    private var targetAnchor: String? = null

    /** The target field held text at some point of this segment (before it, or our own draft). */
    private var targetHadText = false

    /** This segment's message was sent (or cleared) before its transcript landed. */
    private var targetSent = false

    /**
     * Called on the main thread when the segment's target message was sent
     * before its transcript landed; the host closes the panel, as after a Send.
     */
    var onTargetSent: (() -> Unit)? = null

    // ---- VoiceInputHost ----------------------------------------------------

    override fun showPanel(inputConnection: InputConnection, editorInfo: EditorInfo) {
        unsentSpeech = emptyList()
        policyListener?.close()
        policyListener = io.kombify.speechkit.net.NetworkUseGuard.listen {
            val jobs = listOfNotNull(captureJob, eventsJob)
            hidePanel()
            jobs
        }
        // A focus change mid-dictation abandons the old field's segment; its
        // composing text must not leak into the new editor.
        abandonActiveSegment()
        releaseSession()
        editorDraftText = ""
        editorLeadingSpace = null
        lastCommittedSegmentId = -1L
        lastCommittedText = null
        this.inputConnection = inputConnection
        _state.value = if (isDictationBlocked(editorInfo.inputType)) {
            VoicePanelState.Blocked
        } else {
            VoicePanelState.Idle
        }
    }

    override fun hidePanel() { cancelAndDiscard() }

    /** Abandon a gesture without finalizing or transmitting the buffered segment. */
    fun cancelAndDiscard() {
        policyListener?.close(); policyListener = null
        unsentSpeech = emptyList()
        abandonActiveSegment()
        inputConnection = null
        releaseSession()
        _state.value = VoicePanelState.Idle
    }

    /**
     * The host's observation of the target field's length while a segment is in
     * flight. A field that held text and is now empty was sent or cleared: the
     * segment ends without writing into it.
     */
    fun noteTargetText(length: Int) {
        val inFlight = state.value is VoicePanelState.Connecting ||
            state.value is VoicePanelState.Listening ||
            state.value is VoicePanelState.Finishing
        if (!inFlight) return
        if (length > 0) {
            targetHadText = true
        } else if (targetHadText) {
            targetSent = true
            endForSentTarget()
        }
    }

    // ---- UI intents --------------------------------------------------------

    /** The big mic button: starts a segment when idle, finishes it when live. */
    fun toggleMic() {
        when (state.value) {
            is VoicePanelState.Idle,
            is VoicePanelState.Committed,
            is VoicePanelState.Error,
            -> beginDictation()

            is VoicePanelState.Listening -> finishDictation()

            // The microphone has recorded since the press: a tap while the
            // session still opens ends the segment, it never drops it.
            is VoicePanelState.Connecting -> finishWhileConnecting()

            // Blocked stays blocked; transient states debounce the tap.
            is VoicePanelState.Blocked,
            is VoicePanelState.NeedsMicPermission,
            is VoicePanelState.Finishing,
            -> Unit
        }
    }

    /** Confirms dictation is complete: flushes & commits the active segment cleanly. */
    fun confirmDone() {
        when (state.value) {
            is VoicePanelState.Listening -> finishDictation()
            is VoicePanelState.Connecting -> finishWhileConnecting()
            else -> Unit
        }
    }

    /** One-tap retry from the error chip: continues with the speech the failed press already recorded. */
    fun retry() {
        if (state.value !is VoicePanelState.Error) return
        val unsent = unsentSpeech
        beginDictation(unsent)
        // The permission dialog comes back through onMicPermissionResult.
        if (state.value is VoicePanelState.NeedsMicPermission) unsentSpeech = unsent
    }

    /**
     * Applies the dictation language configured in SpeechKit Settings.
     * Dictation language is owned by app Settings rather than an inline
     * keyboard switcher.
     */
    fun setLanguage(language: String) {
        val normalized = language.trim().ifEmpty { LANGUAGE_MULTI }
        if (_language.value == normalized) return
        _language.value = normalized
        if (state.value !is VoicePanelState.Connecting &&
            state.value !is VoicePanelState.Listening &&
            state.value !is VoicePanelState.Finishing
        ) {
            // Recognition family selection can depend on language. A warm
            // session keeps its capture family, so release it while idle and
            // let the next mic press open with the newly selected language.
            val committed = state.value is VoicePanelState.Committed
            releaseSession()
            if (committed) _state.value = VoicePanelState.Idle
        }
    }

    /** Result relay from [MicPermissionTrampolineActivity] via the service. */
    fun onMicPermissionResult(granted: Boolean) {
        if (state.value != VoicePanelState.NeedsMicPermission) return
        if (granted) {
            startDictation(unsentSpeech)
        } else {
            _state.value = VoicePanelState.Error(
                code = ERROR_MIC_DENIED,
                message = "microphone permission denied",
                retryable = true,
            )
        }
    }

    /** Terminal teardown from the service's onDestroy. */
    fun shutdown() {
        policyListener?.close(); policyListener = null
        openingJob?.cancel()
        openingJob = null
        silenceWatchJob?.cancel()
        silenceWatchJob = null
        levelJob?.cancel()
        levelJob = null
        captureJob?.cancel()
        captureJob = null
        eventsJob?.cancel()
        eventsJob = null
        inputConnection = null
        releaseSession()
    }

    // ---- FSM internals -----------------------------------------------------

    private fun beginDictation(resume: List<ByteArray> = emptyList()) {
        if (inputConnection == null) return
        unsentSpeech = emptyList()
        if (!micPermission.isGranted()) {
            _state.value = VoicePanelState.NeedsMicPermission
            micPermission.request()
            return
        }
        startDictation(resume)
    }

    private fun startDictation(resume: List<ByteArray>) {
        unsentSpeech = emptyList()
        armTarget()
        _state.value = VoicePanelState.Connecting
        // Capture is the primitive (golden rule 1): the microphone opens on the
        // press, and its frames wait until the session that takes them has
        // started, also while a bearer is renewed or the hosted mint answers.
        hasSpokenInSegment = resume.isNotEmpty()
        finishWhenOpen = false
        lastActivityAtMs = SystemClock.elapsedRealtime()
        openingJob?.cancel()
        val held = startHeldCapture(resume)
        val capture = captureJob
        openingJob = scope.launch {
            val options = DictationSegmentOptions(language = _language.value)
            if (session != null && sessionOptions != options) releaseSession()
            val open = session ?: runCatching { sessionFactory(options) }
                .onSuccess { opened ->
                    if (!isActive) {
                        withContext(kotlinx.coroutines.NonCancellable) { opened.close() }
                        return@launch
                    }
                    session = opened
                    sessionOptions = options
                    eventsJob = scope.launch { collectEvents(opened) }
                }
                .getOrElse { error ->
                    if (error is CancellationException) throw error
                    // A press that was abandoned meanwhile keeps its new state.
                    ensureActive()
                    finishWhenOpen = false
                    stopHeldCapture(capture, held)
                    VoiceLog.w(VoiceLog.DICTATION, "voice panel session open failed", error)
                    // A plan denial is not a hiccup: retrying cannot change it.
                    // The panel offers the plans page instead.
                    val planCode = planDenialCode(error)
                    // SpeechKit names the reason class of its own refusals (the
                    // stream cap is a limit, a 503 an outage): the panel says that,
                    // never the server's English sentence.
                    // A bearer that could not be renewed is never the person's to fix.
                    val errorClass = (error as? SpeechKitApiException)?.let { failure ->
                        (failure.errorClass ?: VoiceErrorClass.OUTAGE.takeIf { failure.httpStatus == 401 })?.shown()
                    }
                    _state.value = VoicePanelState.Error(
                        code = planCode
                            ?: errorClass?.let(::classPanelCode)
                            ?: (error as? SpeechKitApiException)?.code
                            ?: ERROR_CONNECT_FAILED,
                        message = error.message ?: "session open failed",
                        retryable = planCode == null && errorClass != VoiceErrorClass.RIGHT &&
                            errorClass != VoiceErrorClass.CONSENT,
                    )
                    return@launch
                }

            // A system recognizer that cannot read our recording (below API 33)
            // listens itself: release the microphone before it starts.
            if (open.capturesOwnAudio) {
                capture?.cancelAndJoin()
                if (captureJob === capture) captureJob = null
                VoiceLog.i(VoiceLog.AUDIO, "voice panel released ${held.release().size} frames to the system recognizer")
                if (finishWhenOpen) {
                    // The person stopped before the recognizer could listen, and it
                    // takes no recorded audio: say so instead of an empty result.
                    finishWhenOpen = false
                    _state.value = VoicePanelState.Error(
                        code = ERROR_AUDIO_CAPTURE,
                        message = "stopped before the system recognizer listened",
                        retryable = true,
                    )
                    return@launch
                }
            }
            // Sequence startSegment -> held frames -> live frames: the session
            // never gets PCM before its start frame (same rule as the dev
            // screen's pipeline).
            try {
                open.startSegment(sessionOptions ?: options)
            } catch (error: CancellationException) {
                throw error
            } catch (error: Exception) {
                ensureActive()
                finishWhenOpen = false
                VoiceLog.w(VoiceLog.DICTATION, "voice panel segment start failed", error)
                stopHeldCapture(capture, held)
                if (session === open) releaseSession()
                val planCode = planDenialCode(error)
                val errorClass = (error as? SpeechKitApiException)?.errorClass?.shown()
                _state.value = VoicePanelState.Error(
                    code = planCode
                        ?: errorClass?.let(::classPanelCode)
                        ?: (error as? SpeechKitApiException)?.code
                        ?: ERROR_CONNECT_FAILED,
                    message = error.message ?: "segment start failed",
                    retryable = planCode == null && errorClass != VoiceErrorClass.RIGHT &&
                        errorClass != VoiceErrorClass.CONSENT,
                )
                return@launch
            }
            currentCoroutineContext().ensureActive()
            lastDraftText = ""
            editorDraftText = ""
            editorLeadingSpace = null
            // The person already stopped while the session opened: the held
            // frames are the whole segment. Send them, then finish it.
            if (finishWhenOpen && state.value is VoicePanelState.Finishing) {
                finishOpenedSegment(open, capture, held)
                return@launch
            }
            // A recognizer can report an open/start failure as an event before
            // startSegment returns. Keep that host error instead of replacing
            // it with Listening.
            if (state.value !is VoicePanelState.Connecting) {
                finishWhenOpen = false
                stopHeldCapture(capture, held)
                return@launch
            }
            if (!open.capturesOwnAudio) {
                // Replay what was said while the session opened before the panel
                // turns to Listening: a stop during the replay still finishes after
                // the last held frame.
                try {
                    attachHeldCapture(held, open)
                } catch (error: CancellationException) {
                    throw error
                } catch (error: Exception) {
                    ensureActive()
                    failOpenedSegment(open, capture, held, error)
                    return@launch
                }
                if (finishWhenOpen && state.value is VoicePanelState.Finishing) {
                    finishOpenedSegment(open, capture, held)
                    return@launch
                }
                if (state.value !is VoicePanelState.Connecting) {
                    // A result or failure arrived during the replay: this press is over.
                    finishWhenOpen = false
                    capture?.cancel()
                    if (captureJob === capture) {
                        captureJob = null
                        _inputLevel.value = 0f
                    }
                    return@launch
                }
            }
            lastActivityAtMs = SystemClock.elapsedRealtime()
            _state.value = VoicePanelState.Listening()
            startSilenceWatchdog()
            if (open.capturesOwnAudio) {
                // The session records the microphone itself (system
                // SpeechRecognizer tier, B-M2b): collect its live onRmsChanged
                // level flow when exposed so the Orbit aura & wave react live.
                levelJob?.cancel()
                val sessionLevel = open.inputLevel
                if (sessionLevel != null) {
                    levelJob = scope.launch {
                        sessionLevel.collect { level ->
                            _inputLevel.value = level
                            if (level >= SPEECH_LEVEL_THRESHOLD) {
                                hasSpokenInSegment = true
                                lastActivityAtMs = SystemClock.elapsedRealtime()
                            }
                        }
                    }
                }
            }
        }
    }

    /**
     * Finishes a segment the person stopped before its session opened: the
     * recording has ended, its held frames go out (unless the replay already
     * sent them), then the segment ends. A failure here is an error the person
     * can retry, never a panel stuck in Finishing.
     */
    private suspend fun finishOpenedSegment(open: StreamingSttSession, capture: Job?, held: HeldCapture) {
        capture?.cancelAndJoin()
        if (captureJob === capture) captureJob = null
        try {
            if (!stillFinishing(open)) return
            if (!open.capturesOwnAudio && held.sink == null) {
                attachHeldCapture(held, open)
                if (!stillFinishing(open)) return
            }
            finishWhenOpen = false
            open.finishSegment()
        } catch (error: CancellationException) {
            throw error
        } catch (error: Exception) {
            currentCoroutineContext().ensureActive()
            failOpenedSegment(open, null, held, error)
        }
    }

    /**
     * Whether a segment stopped while connecting still waits for its finish on
     * [open]; a result, failure or close that arrived meanwhile ended it.
     */
    private fun stillFinishing(open: StreamingSttSession): Boolean {
        if (state.value is VoicePanelState.Finishing && session === open) return true
        finishWhenOpen = false
        return false
    }

    /** Ends a press whose held frames could not reach [open]: a retryable error, the session released. */
    private suspend fun failOpenedSegment(open: StreamingSttSession, capture: Job?, held: HeldCapture, error: Exception) {
        finishWhenOpen = false
        stopHeldCapture(capture, held)
        VoiceLog.w(VoiceLog.DICTATION, "voice panel could not send the segment spoken while connecting", error)
        // A Final that landed before the failure is in the field: the panel
        // goes Idle like after its SegmentDone, which the released session
        // can no longer deliver.
        if (state.value is VoicePanelState.Committed) {
            if (session === open) releaseSession()
            _state.value = VoicePanelState.Idle
            return
        }
        abandonComposingText()
        if (session === open) releaseSession()
        if (state.value is VoicePanelState.Connecting || state.value is VoicePanelState.Finishing) {
            _state.value = VoicePanelState.Error(
                code = ERROR_SESSION_CLOSED,
                message = error.message ?: "segment send failed",
                retryable = true,
            )
        }
    }

    /** Frames captured before the session that takes them has started. */
    private class HeldCapture {
        val lock = Mutex()
        val frames = ArrayList<ByteArray>()
        var bytes = 0
        var sink: StreamingSttSession? = null

        /** What is held right now: the one number that says the opening words travelled. */
        fun summary(): String = "${frames.size} frames/${bytes} bytes"

        /** Ends the hold without a sink; returns what it held. */
        suspend fun release(): List<ByteArray> = lock.withLock {
            val released = frames.toList()
            frames.clear()
            bytes = 0
            released
        }
    }

    private fun startHeldCapture(resume: List<ByteArray>): HeldCapture {
        val held = HeldCapture()
        held.frames += resume
        held.bytes = resume.sumOf { it.size }
        captureJob?.cancel()
        captureJob = scope.launch {
            runCatching {
                audioCapture.frames().collect { pcm ->
                    val level = dictationPcmLevel(pcm)
                    _inputLevel.value = level
                    if (level >= SPEECH_LEVEL_THRESHOLD) {
                        hasSpokenInSegment = true
                        lastActivityAtMs = SystemClock.elapsedRealtime()
                    }
                    val sink = held.lock.withLock {
                        val target = held.sink
                        if (target == null && held.bytes + pcm.size <= MAX_HELD_BYTES) {
                            held.frames += pcm.copyOf()
                            held.bytes += pcm.size
                        }
                        target
                    }
                    sink?.sendAudio(pcm)
                }
            }.onFailure { error ->
                _inputLevel.value = 0f
                if (error is CancellationException) throw error
                VoiceLog.w(VoiceLog.AUDIO, "voice panel capture failed", error)
                abandonComposingText()
                _state.value = VoicePanelState.Error(
                    code = ERROR_AUDIO_CAPTURE,
                    message = error.message ?: "audio capture failed",
                    retryable = true,
                )
            }
            _inputLevel.value = 0f
        }
        return held
    }

    /** Sends the held frames to [open] after its segment started, then every live frame. */
    private suspend fun attachHeldCapture(held: HeldCapture, open: StreamingSttSession) {
        val replayed = held.lock.withLock {
            val summary = held.summary()
            held.frames.forEach { open.sendAudio(it) }
            held.frames.clear()
            held.bytes = 0
            held.sink = open
            summary
        }
        VoiceLog.i(VoiceLog.AUDIO, "voice panel replayed $replayed spoken before the session opened")
    }

    /** Ends a capture whose session never started and keeps its speech for [retry]; a newer press keeps its own. */
    private suspend fun stopHeldCapture(capture: Job?, held: HeldCapture) {
        val current = capture != null && captureJob === capture
        capture?.cancel()
        if (current) {
            captureJob = null
            _inputLevel.value = 0f
        }
        val frames = held.release()
        // captureJob is null when the person already stopped (finishWhileConnecting).
        if (hasSpokenInSegment && (current || captureJob == null)) unsentSpeech = frames
        VoiceLog.i(VoiceLog.AUDIO, "voice panel kept ${unsentSpeech.size} of ${frames.size} frames: the segment never started")
    }

    /**
     * The person stopped (a mic tap, done, or the end of a held press) before the
     * session opened. Recording ends now; what it held stays and becomes the
     * whole segment once the session has started (golden rule 1: a slow
     * connection never costs the words spoken into it).
     */
    private fun finishWhileConnecting() {
        if (finishWhenOpen) return
        finishWhenOpen = true
        _state.value = VoicePanelState.Finishing
        _inputLevel.value = 0f
        captureJob?.cancel()
        captureJob = null
    }

    private fun startSilenceWatchdog() {
        silenceWatchJob?.cancel()
        silenceWatchJob = scope.launch {
            while (isActive && state.value is VoicePanelState.Listening) {
                delay(250L)
                if (state.value !is VoicePanelState.Listening) return@launch
                val idleMs = SystemClock.elapsedRealtime() - lastActivityAtMs
                val timeoutMs = if (hasSpokenInSegment) SILENCE_AFTER_SPEECH_MS else NO_SPEECH_TIMEOUT_MS
                if (idleMs >= timeoutMs) {
                    finishDictation()
                    return@launch
                }
            }
        }
    }

    private fun finishDictation() {
        _state.value = VoicePanelState.Finishing
        _inputLevel.value = 0f
        silenceWatchJob?.cancel()
        silenceWatchJob = null
        levelJob?.cancel()
        levelJob = null
        captureJob?.cancel()
        captureJob = null
        val open = session ?: run {
            _state.value = VoicePanelState.Idle
            return
        }
        scope.launch { runCatching { open.finishSegment() } }
    }

    private suspend fun collectEvents(open: StreamingSttSession) {
        open.events.collect { event ->
            if (session !== open) return@collect
            when (event) {
                is TranscriptEvent.SegmentReady -> Unit

                is TranscriptEvent.Draft -> {
                    if (state.value is VoicePanelState.Listening ||
                        state.value is VoicePanelState.Finishing
                    ) {
                        if (event.text.isNotBlank() && event.text != lastDraftText) {
                            lastDraftText = event.text
                            hasSpokenInSegment = true
                            lastActivityAtMs = SystemClock.elapsedRealtime()
                        }
                        applyLiveDraftToEditor(event.text)
                        // The draft found its message sent: the segment is over.
                        if (session !== open) return@collect
                        listener?.onDraft(event.text)
                        if (state.value is VoicePanelState.Listening) {
                            _state.value = VoicePanelState.Listening(event.text)
                        }
                    }
                }

                is TranscriptEvent.Final -> {
                    silenceWatchJob?.cancel()
                    silenceWatchJob = null
                    levelJob?.cancel()
                    levelJob = null
                    _inputLevel.value = 0f
                    if (!commitFinalToEditor(event.segmentId, event.text)) {
                        endForSentTarget()
                        return@collect
                    }
                    listener?.onFinal(event.text)
                    _state.value = VoicePanelState.Committed(event.text)
                }

                is TranscriptEvent.SegmentDone -> {
                    // A segment stopped before its session opened is not sent yet:
                    // a SegmentDone now belongs to the one before it.
                    if (finishWhenOpen && state.value is VoicePanelState.Finishing) return@collect
                    if (state.value is VoicePanelState.Committed ||
                        state.value is VoicePanelState.Finishing
                    ) {
                        // A segment that ended without a stop (a rescue that
                        // transcribed a full buffer) leaves no microphone open.
                        captureJob?.cancel()
                        captureJob = null
                        silenceWatchJob?.cancel()
                        silenceWatchJob = null
                        _inputLevel.value = 0f
                        _state.value = VoicePanelState.Idle
                    }
                    if (state.value is VoicePanelState.Idle &&
                        sessionOptions != DictationSegmentOptions(language = _language.value)
                    ) {
                        // A language change made during capture applies to the
                        // next segment. Retire this session only after the
                        // current segment has completed.
                        releaseSession()
                    }
                }

                is TranscriptEvent.Failure -> {
                    captureJob?.cancel()
                    captureJob = null
                    abandonComposingText()
                    listener?.onError(event.code, event.message)
                    if (open.capturesOwnAudio) {
                        // The system recognizer owns the microphone and cannot
                        // provide PCM for replay. A retry must create a fresh
                        // recognizer session rather than pretending to fall
                        // back seamlessly to another capture path.
                        releaseSession()
                    }
                    _state.value = VoicePanelState.Error(
                        code = event.code,
                        message = event.message,
                        retryable = true,
                    )
                }

                is TranscriptEvent.Closed -> {
                    session = null
                    sessionOptions = null
                    captureJob?.cancel()
                    captureJob = null
                    when (state.value) {
                        is VoicePanelState.Connecting,
                        is VoicePanelState.Listening,
                        is VoicePanelState.Finishing,
                        -> {
                            abandonComposingText()
                            _state.value = VoicePanelState.Error(
                                code = ERROR_SESSION_CLOSED,
                                message = event.reason ?: "session closed",
                                retryable = true,
                            )
                        }

                        // Idle/Committed/Error/Blocked: nothing in flight —
                        // the next mic press simply mints a fresh session.
                        else -> Unit
                    }
                }
            }
        }
    }

    private fun abandonActiveSegment() {
        val active = state.value is VoicePanelState.Connecting ||
            state.value is VoicePanelState.Listening ||
            state.value is VoicePanelState.Finishing
        finishWhenOpen = false
        _inputLevel.value = 0f
        silenceWatchJob?.cancel()
        silenceWatchJob = null
        levelJob?.cancel()
        levelJob = null
        openingJob?.cancel()
        openingJob = null
        captureJob?.cancel()
        captureJob = null
        if (active) abandonComposingText()
    }

    /**
     * Replaces the current segment's live draft inside the editor atomically.
     *
     * Avoids `InputConnection.setComposingText`: HeliBoard's `InputLogic.onUpdateSelection`
     * calls `finishComposingText()` whenever an external cursor move occurs, which previously
     * froze every partial draft and made every subsequent cumulative draft + final multiply text.
     */
    private fun applyLiveDraftToEditor(rawText: String) {
        val ic = inputConnection ?: return
        if (rawText.isEmpty()) return
        // Only mirror live drafts into the editor when it exposes surrounding text so we
        // can verify and replace them cleanly; otherwise drafts stay in the SpeechKit strip
        // and Final commits once.
        if (editorDraftText.isEmpty()) {
            // The first draft write of a segment (or one after the draft was
            // edited away) goes in only while the message is still the one the
            // person dictates into.
            if (targetWasSent(ic)) {
                endForSentTarget()
                return
            }
            val probe = runCatching { ic.getTextBeforeCursor(1, 0) }.getOrNull() ?: return
            editorLeadingSpace = computeLeadingSpace(probe.toString(), rawText)
        }
        val desired = (editorLeadingSpace ?: "") + rawText
        if (desired == editorDraftText) return
        replaceEditorText(ic, desired, isFinal = false)
        if (editorDraftText.isNotEmpty()) targetHadText = true
    }

    /** Commits a Final; false when its message was already sent, so nothing was written. */
    private fun commitFinalToEditor(segmentId: Long, rawText: String): Boolean {
        if (segmentId == lastCommittedSegmentId && rawText == lastCommittedText && editorDraftText.isEmpty()) {
            return true
        }
        val ic = inputConnection ?: return true
        if (rawText.isEmpty()) {
            clearEditorDraft(ic)
            editorLeadingSpace = null
            return true
        }
        // A live draft still intact at the cursor proves the field is the same
        // message; without one, the field is checked now, at the commit.
        if (!draftIntact(ic) && targetWasSent(ic)) return false
        val leading = editorLeadingSpace ?: run {
            val before = runCatching { ic.getTextBeforeCursor(1, 0)?.toString() }.getOrNull().orEmpty()
            computeLeadingSpace(before, rawText)
        }
        val desired = leading + rawText
        replaceEditorText(ic, desired, isFinal = true)
        lastCommittedSegmentId = segmentId
        lastCommittedText = rawText
        editorDraftText = ""
        editorLeadingSpace = null
        targetHadText = true
        return true
    }

    /** Records the target field as the press found it; the commit-time check compares against it. */
    private fun armTarget() {
        targetSent = false
        val ic = inputConnection
        val before = ic?.let { runCatching { it.getTextBeforeCursor(TARGET_ANCHOR_CHARS, 0)?.toString() }.getOrNull() }
        val after = ic?.let { runCatching { it.getTextAfterCursor(1, 0)?.toString() }.getOrNull() }
        targetAnchor = before?.takeIf { it.isNotEmpty() }
        targetHadText = !before.isNullOrEmpty() || !after.isNullOrEmpty() || ic?.let(::hasSelection) == true
    }

    private fun draftIntact(ic: InputConnection): Boolean {
        val draft = editorDraftText
        if (draft.isEmpty()) return false
        return runCatching { ic.getTextBeforeCursor(draft.length, 0)?.toString() }.getOrNull() == draft
    }

    /**
     * Whether this segment's message was sent (or cleared) since the press: the
     * field is empty although it held text, or not even the first half of the
     * text that stood before the cursor at the press is left in it (a send and a
     * new message start; a moved cursor or a few deleted characters keep it). A
     * field that cannot be read counts as the same message, as before this check.
     */
    private fun targetWasSent(ic: InputConnection): Boolean {
        if (targetSent) return true
        val before = runCatching { ic.getTextBeforeCursor(TARGET_ANCHOR_CHARS, 0)?.toString() }.getOrNull() ?: return false
        val after = runCatching { ic.getTextAfterCursor(1, 0)?.toString() }.getOrNull() ?: return false
        // A selection (Select All before dictating) is text the cursor reads
        // around: the field is not empty.
        val sent = if (before.isEmpty() && after.isEmpty() && !hasSelection(ic)) {
            targetHadText
        } else {
            val anchor = targetAnchor
            if (anchor == null || before.endsWith(anchor)) {
                false
            } else {
                val field = runCatching { ic.getExtractedText(ExtractedTextRequest(), 0)?.text?.toString() }.getOrNull()
                field != null && !field.contains(anchor.take(maxOf(1, anchor.length / 2)))
            }
        }
        if (sent) targetSent = true
        return sent
    }

    private fun hasSelection(ic: InputConnection): Boolean =
        !runCatching { ic.getSelectedText(0) }.getOrNull().isNullOrEmpty()

    /**
     * The segment's message left before its transcript landed: nothing more is
     * written into the field, the capture and session end, and the host closes
     * the panel the way a Send does.
     */
    private fun endForSentTarget() {
        VoiceLog.i(VoiceLog.DICTATION, "voice panel target message was sent; the segment does not write into the next one")
        abandonActiveSegment()
        releaseSession()
        _state.value = VoicePanelState.Idle
        onTargetSent?.invoke()
    }

    private fun replaceEditorText(ic: InputConnection, desired: String, isFinal: Boolean) {
        runCatching {
            ic.beginBatchEdit()
            try {
                if (editorDraftText.isNotEmpty()) {
                    val before = ic.getTextBeforeCursor(editorDraftText.length, 0)?.toString()
                    if (before == editorDraftText) {
                        val common = commonPrefixLength(editorDraftText, desired)
                        val deleteCount = editorDraftText.length - common
                        val append = desired.substring(common)
                        if (deleteCount > 0 || append.isNotEmpty()) dropHostComposingRegion(ic)
                        if (deleteCount > 0) {
                            ic.deleteSurroundingText(deleteCount, 0)
                        }
                        if (append.isNotEmpty()) {
                            ic.commitText(append, 1)
                        }
                        editorDraftText = if (isFinal) "" else desired
                        return
                    }
                    // Cursor moved or host app cleared/edited the field: never delete
                    // unrelated user text.
                    editorDraftText = ""
                    if (!isFinal) return
                }
                if (desired.isNotEmpty()) {
                    dropHostComposingRegion(ic)
                    ic.commitText(desired, 1)
                }
                editorDraftText = if (isFinal) "" else desired
            } finally {
                ic.endBatchEdit()
            }
        }
    }

    /**
     * HeliBoard treats our raw commits as external cursor moves and, shortly after, re-marks the
     * word at the cursor as composing ("resume suggestions" on the word touched by the cursor).
     * `commitText` replaces a composing region, so the next draft/final would overwrite that word
     * of the previous draft or previous round; the editor then diverges from [editorDraftText],
     * verification fails and the following draft/final is committed whole next to the stale text,
     * which duplicates phrases across rounds. Called only right before an edit that moves the
     * cursor, so HeliBoard's onUpdateSelection resets its own composing word as well.
     */
    private fun dropHostComposingRegion(ic: InputConnection) {
        ic.finishComposingText()
    }

    private fun clearEditorDraft(ic: InputConnection) {
        val draft = editorDraftText
        editorDraftText = ""
        if (draft.isEmpty()) return
        runCatching {
            ic.beginBatchEdit()
            try {
                val before = ic.getTextBeforeCursor(draft.length, 0)?.toString()
                if (before == draft) {
                    ic.deleteSurroundingText(draft.length, 0)
                }
            } finally {
                ic.endBatchEdit()
            }
        }
    }

    /** Removes any unverified live draft if still intact at the cursor and clears composing state. */
    private fun abandonComposingText() {
        inputConnection?.let(::clearEditorDraft)
        editorLeadingSpace = null
        runCatching { inputConnection?.finishComposingText() }
    }

    private fun releaseSession() {
        eventsJob?.cancel()
        eventsJob = null
        val open = session
        session = null
        sessionOptions = null
        open ?: return
        scope.launch(start = CoroutineStart.UNDISPATCHED) {
            withContext(kotlinx.coroutines.NonCancellable) { runCatching { open.close() } }
        }
    }

    companion object {
        private const val SPEECH_LEVEL_THRESHOLD = 0.14f

        /** How much text before the cursor identifies the message a segment dictates into. */
        private const val TARGET_ANCHOR_CHARS = 32

        /** At most one minute of 16 kHz mono PCM16 waits for a session to start. */
        private const val MAX_HELD_BYTES = 16_000 * 2 * 60
        /** Stay active across short thinking pauses; auto-stop cleanly on a longer pause. */
        private const val SILENCE_AFTER_SPEECH_MS = 4_500L
        /** Auto-stop when the mic was opened but no speech ever arrived. */
        private const val NO_SPEECH_TIMEOUT_MS = 8_500L

        const val ERROR_CONNECT_FAILED = "connect_failed"
        const val ERROR_SESSION_CLOSED = "session_closed"
        const val ERROR_AUDIO_CAPTURE = "audio_capture_failed"
        const val ERROR_MIC_DENIED = "mic_permission_denied"
        const val ERROR_NOT_CONFIGURED = "not_configured"

        /** The kombify plan does not include dictation (or the Gateway refused it for plan reasons). */
        const val ERROR_PLAN_DENIED = "plan_denied"

        /** The plan includes it, but the hosted voice minutes are used up. */
        const val ERROR_PLAN_BUDGET = "plan_budget_exhausted"

        /** Panel codes of SpeechKit's served reason classes ([VoiceErrorClass]). */
        const val ERROR_LIMIT = "class_limit"
        const val ERROR_OUTAGE = "class_outage"
        const val ERROR_RIGHT = "class_right"
        const val ERROR_CONSENT = "class_consent"
        const val ERROR_EXPIRED = "class_expired"

        /** The stable panel code of a served reason class. */
        fun classPanelCode(errorClass: VoiceErrorClass): String = when (errorClass) {
            VoiceErrorClass.LIMIT -> ERROR_LIMIT
            VoiceErrorClass.OUTAGE -> ERROR_OUTAGE
            VoiceErrorClass.RIGHT -> ERROR_RIGHT
            VoiceErrorClass.CONSENT -> ERROR_CONSENT
            // Never an expired or sign-in text for voice (VoiceErrorClass.shown).
            VoiceErrorClass.EXPIRED -> ERROR_OUTAGE
        }

        /** Whether [code] is one of the plan denial codes: the panel offers the plans page, not a retry. */
        fun isPlanDenialCode(code: String?): Boolean =
            code == ERROR_PLAN_DENIED || code == ERROR_PLAN_BUDGET

        /** The stable panel code for a plan denial, or null when [error] is something else. */
        fun planDenialCode(error: Throwable): String? =
            (error as? SpeechKitApiException)?.denial?.let { denial ->
                if (denial.kind == PlanDenial.Kind.BUDGET) ERROR_PLAN_BUDGET else ERROR_PLAN_DENIED
            }
    }
}

/** Speech-calibrated PCM16 RMS; ambient floor stays zero while normal speech spans 0.25..0.95. */
private fun dictationPcmLevel(pcm: ByteArray): Float {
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

private fun commonPrefixLength(a: String, b: String): Int {
    val limit = minOf(a.length, b.length)
    var i = 0
    while (i < limit && a[i] == b[i]) i++
    return i
}

private fun computeLeadingSpace(beforeCursor: String, nextText: String): String {
    if (beforeCursor.isEmpty() || nextText.isEmpty()) return ""
    val prev = beforeCursor.last()
    val first = nextText.first()
    if (prev.isWhitespace() || prev in "([{„\"'«—–-/\n\r") return ""
    if (first.isWhitespace() || first in ".,!?;:)]}\"'»") return ""
    return " "
}
