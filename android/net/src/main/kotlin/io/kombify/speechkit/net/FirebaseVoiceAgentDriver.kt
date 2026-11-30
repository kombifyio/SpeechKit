package io.kombify.speechkit.net

import android.content.Context
import com.google.firebase.ai.type.ActivityDetectionConfig
import com.google.firebase.ai.type.AudioTranscriptionConfig
import com.google.firebase.ai.type.InlineData
import com.google.firebase.ai.type.InlineDataPart
import com.google.firebase.ai.type.LiveGenerationConfig
import com.google.firebase.ai.type.LiveServerContent
import com.google.firebase.ai.type.LiveSession
import com.google.firebase.ai.type.RealtimeInputConfig
import com.google.firebase.ai.type.ResponseModality
import com.google.firebase.ai.type.InvalidAPIKeyException
import com.google.firebase.ai.type.PermissionMissingException
import com.google.firebase.ai.type.QuotaExceededException
import com.google.firebase.ai.type.PromptBlockedException
import com.google.firebase.ai.type.ContentBlockedException
import com.google.firebase.ai.type.RequestTimeoutException
import com.google.firebase.ai.type.ServerException
import com.google.firebase.ai.type.SpeechConfig
import com.google.firebase.ai.type.Voice
import io.kombify.speechkit.domain.ConnectionProfile
import io.kombify.speechkit.domain.ExecutionPolicy
import io.kombify.speechkit.domain.ExecutionMode
import io.kombify.speechkit.domain.ExecutionFailure
import io.kombify.speechkit.domain.ExecutionFailureKind
import kotlinx.coroutines.*
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import java.io.Closeable

/** Firebase AI Logic transport; media capture and playback remain owned by the host. */
@OptIn(com.google.firebase.ai.type.PublicPreviewAPI::class)
class FirebaseVoiceAgentDriver(
    private val profile: ConnectionProfile.Firebase,
    private val context: Context,
    private val localHandoff: (() -> Unit)? = null,
    private val localReady: suspend () -> Boolean = { false },
    private val policyOverride: ExecutionPolicy? = null,
) : VoiceAgentSessionDriver {
    private val stateValue = MutableStateFlow(VoiceAgentUiState())
    override val state: StateFlow<VoiceAgentUiState> = stateValue.asStateFlow()
    private val queue = VoiceAgentEventQueue()
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private var listener: Closeable? = null
    private var job: Job? = null
    @Volatile private var session: LiveSession? = null
    private var holding = false
    @Volatile private var generating = false
    private var input = ""
    private var output = ""

    private fun effectivePolicy(): ExecutionPolicy {
        val saved = StoredExecutionPolicy(context).read(profile)
        val requested = policyOverride ?: return saved
        require(saved.mode != ExecutionMode.DEVICE_ONLY || requested.mode == ExecutionMode.DEVICE_ONLY) { "A gesture cannot enable a remote destination" }
        require(saved.mode != ExecutionMode.ENDPOINT_ONLY || requested.mode == ExecutionMode.ENDPOINT_ONLY) { "A gesture cannot enable a local destination" }
        return requested.copy(allowNetwork = saved.allowNetwork && requested.allowNetwork)
    }

    private fun requireCurrent() {
        StoredConnectionSelection(context).requireCurrent(profile)
        val policy = effectivePolicy()
        check(policy.allowNetwork && policy.mode != ExecutionMode.DEVICE_ONLY) { "Network use is disabled" }
        NetworkUseGuard.checkAllowed()
    }

    override suspend fun start(options: VoiceAgentStartFrame): Flow<VoiceAgentEvent> {
        val policy = effectivePolicy()
        if (policy.mode == ExecutionMode.DEVICE_ONLY || !policy.allowNetwork) {
            localHandoff?.invoke(); throw localVoiceHandoffFailure()
        }
        if (policy.mode == ExecutionMode.PREFER_DEVICE && localHandoff != null && localReady()) {
            localHandoff.invoke(); throw localVoiceHandoffFailure()
        }
        requireCurrent()
        check(options.sequenceId == null && options.personaId == null && options.roleId == null) { "Managed agent options are unavailable for Firebase Live" }
        check(job == null) { "Voice session already started" }
        stateValue.value = VoiceAgentUiState(phase = VoiceAgentUiState.Phase.Connecting)
        val ready = CompletableDeferred<Unit>()
        val work = scope.launch(start = CoroutineStart.LAZY) {
            try {
                val config = LiveGenerationConfig.Builder()
                    .setResponseModality(ResponseModality.AUDIO)
                    .setSpeechConfig(SpeechConfig(Voice(profile.voice)))
                    .setInputAudioTranscription(AudioTranscriptionConfig())
                    .setOutputAudioTranscription(AudioTranscriptionConfig())
                    // Gemini's own end-of-speech detection decides when a turn is over: the hands-free
                    // Voice Agent never sends an explicit end, and speaking over an answer interrupts it.
                    // A sensitive end detector with a short silence answers like a dialog, not after a pause.
                    .setRealtimeInputConfig(RealtimeInputConfig.builder()
                        .setAutomaticActivityDetection(ActivityDetectionConfig.builder()
                            .setEndSensitivity(ActivityDetectionConfig.Sensitivity.HIGH)
                            .setSilenceDurationMs(END_OF_SPEECH_SILENCE_MS).build())
                        .setActivityHandling(RealtimeInputConfig.ActivityHandling.INTERRUPT).build())
                    .build()
                val ai = FirebaseAiServices.get(context, FirebaseAiProject(profile.applicationId, profile.projectId, profile.apiKey, true, profile.debugAppCheck))
                val live = ai.liveModel(profile.liveModel, config).connect()
                session = live
                requireCurrent()
                ready.complete(Unit)
                queue.offer(VoiceAgentEvent.State(VoiceAgentStates.LISTENING, "session_ready"))
                live.receive().collect { message ->
                    if (message is LiveServerContent) {
                        if (message.interrupted) {
                            generating = false
                            output = ""
                            queue.offer(VoiceAgentEvent.Interrupted)
                            queue.offer(VoiceAgentEvent.State(VoiceAgentStates.LISTENING))
                        }
                        message.inputTranscription?.text?.takeIf { it.isNotEmpty() }?.let { fragment ->
                            input = accumulateVoiceAgentTranscript(input, fragment).takeLast(16 * 1024)
                            queue.offer(VoiceAgentEvent.Transcript(true, input, false))
                        }
                        message.outputTranscription?.text?.takeIf { it.isNotEmpty() }?.let { fragment ->
                            output = accumulateVoiceAgentTranscript(output, fragment).takeLast(16 * 1024)
                            queue.offer(VoiceAgentEvent.Transcript(false, output, false))
                        }
                        message.content?.parts?.filterIsInstance<InlineDataPart>()?.forEach { part ->
                            require(part.mimeType.startsWith("audio/pcm", ignoreCase = true)) { "Unsupported Firebase audio format" }
                            generating = true
                            queue.offer(VoiceAgentEvent.State(VoiceAgentStates.SPEAKING))
                            if (!queue.offer(VoiceAgentEvent.Audio(part.inlineData))) throw IllegalStateException("Voice stream capacity exceeded")
                        }
                        if (message.turnComplete) {
                            generating = false
                            queue.settle()
                            if (input.isNotEmpty()) queue.offer(VoiceAgentEvent.Transcript(true, input, true))
                            if (output.isNotEmpty()) queue.offer(VoiceAgentEvent.Transcript(false, output, true))
                            input = ""; output = ""
                            queue.offer(VoiceAgentEvent.State(VoiceAgentStates.LISTENING))
                        }
                    }
                }
                if (!ready.isCompleted) ready.completeExceptionally(VoiceAgentSetupException("firebase_live_closed"))
                queue.finish(VoiceAgentEndReasons.CLIENT)
            } catch (cancelled: CancellationException) {
                ready.cancel(cancelled); throw cancelled
            } catch (failure: Throwable) {
                val causes = generateSequence(failure as Throwable?) { it.cause }.take(12).toList()
                val kind = when {
                    causes.any {
                        it is InvalidAPIKeyException || it is PermissionMissingException || it is SecurityException ||
                            (it is ServerException && it.message?.contains("App Check", ignoreCase = true) == true)
                    } -> ExecutionFailureKind.AUTHORIZATION
                    causes.any { it is PromptBlockedException || it is ContentBlockedException } -> ExecutionFailureKind.SAFETY
                    causes.any { it is QuotaExceededException } -> ExecutionFailureKind.POLICY_DENIED
                    causes.any { it is RequestTimeoutException || it is java.io.IOException } -> ExecutionFailureKind.TRANSIENT
                    else -> ExecutionFailureKind.OTHER
                }
                val errorClass = when (kind) {
                    ExecutionFailureKind.AUTHORIZATION, ExecutionFailureKind.SAFETY -> VoiceErrorClass.RIGHT
                    ExecutionFailureKind.POLICY_DENIED -> VoiceErrorClass.LIMIT
                    ExecutionFailureKind.TRANSIENT, ExecutionFailureKind.UNAVAILABLE -> VoiceErrorClass.OUTAGE
                    else -> null
                }
                ready.completeExceptionally(ExecutionFailure(kind, "Firebase Live setup failed (${kind.name.lowercase()})", failure))
                queue.finish(
                    VoiceAgentEndReasons.ERROR,
                    VoiceAgentEvent.Failure("firebase_live_${kind.name.lowercase()}", "Firebase voice connection failed", fatal = true, errorClass = errorClass),
                )
            } finally {
                withContext(NonCancellable) { runCatching { session?.close() }; session = null }
            }
        }
        val registration = StoredConnectionSelection(context).withCurrent(profile) {
            NetworkUseGuard.listenIfAllowed { ready.cancel(); work.cancel(); listOf(work) }
        } ?: throw IllegalStateException("Network destination is not permitted")
        listener = registration; job = work; work.start()
        try {
            if (withTimeoutOrNull(20_000) { ready.await(); true } == null)
                throw ExecutionFailure(ExecutionFailureKind.TRANSIENT, "Firebase Live setup timed out")
        } catch (failure: Throwable) {
            withContext(NonCancellable) { work.cancelAndJoin(); registration.close(); listener = null; job = null }
            if (failure is ExecutionFailure && failure.kind in setOf(ExecutionFailureKind.TRANSIENT, ExecutionFailureKind.UNAVAILABLE) &&
                policy.mode == ExecutionMode.PREFER_ENDPOINT && localHandoff != null && localReady()) {
                localHandoff.invoke(); throw localVoiceHandoffFailure()
            }
            throw failure
        }
        return queue.events
    }
    override fun accept(event: VoiceAgentEvent) { stateValue.value = reduceVoiceAgentState(stateValue.value, event) }
    override suspend fun sendAudio(pcm: ByteArray) {
        requireCurrent(); require(pcm.size <= 64_000 && pcm.size % 2 == 0)
        val live = checkNotNull(session)
        holding = true
        live.sendAudioRealtime(InlineData(pcm, "audio/pcm;rate=16000"))
    }
    override suspend fun endTurn() {
        requireCurrent()
        if (!holding) return
        holding = false
        // A released push-to-talk turn ends abruptly; trailing silence lets the server detect the end of speech.
        val live = checkNotNull(session)
        repeat(END_OF_TURN_SILENCE_FRAMES) { live.sendAudioRealtime(InlineData(ByteArray(SILENCE_FRAME_BYTES), "audio/pcm;rate=16000")) }
        queue.offer(VoiceAgentEvent.State(VoiceAgentStates.PROCESSING))
    }
    override suspend fun sendText(text: String) { requireCurrent(); require(text.length <= 16_384); checkNotNull(session).send(text) }
    override suspend fun respondToTool(id: String, name: String, response: Map<String, Any?>) { throw UnsupportedOperationException("Tools are unavailable for Firebase Live") }
    override suspend fun advanceStep(reason: String?) { throw UnsupportedOperationException("Sequences are unavailable for Firebase Live") }
    // Speaking over the answer interrupts it on the server; locally the queued speech is dropped at once.
    // Only a reply still being generated waits for the server's acknowledgement: a finished one gets
    // none, and muting until then would silence every later answer.
    override suspend fun cancelReply() { requireCurrent(); if (generating) queue.interrupt() else queue.offer(VoiceAgentEvent.Interrupted) }
    override suspend fun stop() {
        withContext(NonCancellable) { job?.cancelAndJoin(); job = null; listener?.close(); listener = null; scope.cancel() }
        queue.finish(VoiceAgentEndReasons.CLIENT)
        stateValue.value = stateValue.value.copy(phase = VoiceAgentUiState.Phase.Ended)
    }

    private companion object {
        /** 100 ms of 16 kHz PCM16 silence. */
        const val SILENCE_FRAME_BYTES = 3_200
        /** Trailing silence after a released push-to-talk turn; longer than [END_OF_SPEECH_SILENCE_MS]. */
        const val END_OF_TURN_SILENCE_FRAMES = 6
        const val END_OF_SPEECH_SILENCE_MS = 400
    }
}

/** A Firebase Live handshake only; no microphone capture or generated turn. */
suspend fun testFirebaseLiveConnection(profile: ConnectionProfile.Firebase, context: Context) {
    val driver = FirebaseVoiceAgentDriver(profile, context)
    try { driver.start() } finally { driver.stop() }

}
