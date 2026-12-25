package io.kombify.speechkit.stt.system

import android.os.Build
import android.os.ParcelFileDescriptor
import android.os.SystemClock
import android.speech.SpeechRecognizer
import androidx.annotation.RequiresApi
import io.kombify.speechkit.log.VoiceLog
import io.kombify.speechkit.stt.streaming.DictationSegmentOptions
import io.kombify.speechkit.stt.streaming.StreamingSttSession
import io.kombify.speechkit.stt.streaming.TranscriptEvent
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.receiveAsFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.ByteArrayOutputStream
import java.io.FileInputStream
import java.io.IOException

/**
 * The platform recognizer fed with the host's own recording
 * (`RecognizerIntent.EXTRA_AUDIO_SOURCE`, API 33+): the host records from the
 * press and hands over every frame, so speech from before the recognizer
 * started reaches it too (golden rule 1). [SystemSpeechRecognizerSession]
 * stays the tier for recognizers that only listen to the microphone themselves;
 * [open] tells the two apart.
 *
 * Differences from the microphone-owning session:
 * - [capturesOwnAudio] is false and [sendAudio] carries the audio.
 * - The recognizer runs through pauses (`EXTRA_SEGMENTED_SESSION` over the
 *   audio source) and the segment ends only with [finishSegment]. A recognizer
 *   that stops at a pause anyway is started again on the same pipe. The words
 *   of all its results become one Final.
 * - A recognizer that fails mid-segment (busy, service disconnected) gets the
 *   whole segment again, up to [MAX_REPLAYS] times. No Final leaves before the
 *   end, so nothing is committed twice.
 *
 * All state is confined to [mainDispatcher]; only the pipe is written elsewhere.
 */
@RequiresApi(Build.VERSION_CODES.TIRAMISU)
class FedSpeechRecognizerSession internal constructor(
    private val handleFactory: SpeechRecognizerHandle.Factory,
    private val preferOffline: Boolean,
    private val mainDispatcher: CoroutineDispatcher = Dispatchers.Main.immediate,
) : StreamingSttSession {

    private val scope = CoroutineScope(SupervisorJob() + mainDispatcher)
    private val channel = Channel<TranscriptEvent>(Channel.UNLIMITED)
    override val events: Flow<TranscriptEvent> = channel.receiveAsFlow()

    private var handle: SpeechRecognizerHandle? = null
    private var segment: Segment? = null
    private var segmentId = 0L
    private var closed = false

    override suspend fun startSegment(options: DictationSegmentOptions): Unit = withContext(mainDispatcher) {
        check(!closed) { "session is closed" }
        check(segment == null) { "a segment is already active" }
        segmentId += 1
        val started = Segment(segmentId, options)
        segment = started
        started.listen()
    }

    override suspend fun sendAudio(pcm: ByteArray): Unit = withContext(mainDispatcher) {
        segment?.take(pcm)
    }

    override suspend fun finishSegment(): Unit = withContext(mainDispatcher) {
        segment?.finish()
    }

    override suspend fun close(): Unit = withContext(mainDispatcher) {
        if (closed) return@withContext
        closed = true
        segment?.release()
        segment = null
        dropRecognizer()
        channel.trySend(TranscriptEvent.Closed(SystemSpeechRecognizerSession.CLOSE_REASON_CLIENT))
        channel.close()
        scope.cancel()
    }

    override fun toString(): String = "FedSpeechRecognizerSession(preferOffline=$preferOffline)"

    private fun dropRecognizer() {
        handle?.let { open ->
            runCatching { open.cancel() }
            runCatching { open.destroy() }
        }
        handle = null
    }

    /** One press: its audio, the recognizer runs over it and the words they returned. */
    private inner class Segment(private val id: Long, private val options: DictationSegmentOptions) {
        private val recording = ByteArrayOutputStream()
        private var recordingComplete = true
        private var source = PcmPipe(scope)

        /** Results of finished recognizer runs and of finished phrases in the current one. */
        private val phrases = ArrayList<String>()
        private var partial = ""
        private var sequence = 0L
        private var ready = false
        private var finishing = false
        private var replays = 0
        private var idleRuns = 0

        /** Identifies the current recognizer run; callbacks of an earlier one are ignored. */
        private var run = 0
        private var endWatch: Job? = null

        fun take(pcm: ByteArray) {
            if (finishing || pcm.isEmpty()) return
            if (recording.size() + pcm.size <= MAX_RECORDING_BYTES) recording.write(pcm) else recordingComplete = false
            source.offer(pcm.copyOf())
        }

        fun finish() {
            if (finishing) return
            finishing = true
            source.end()
            watchForEnd()
        }

        fun listen() {
            run += 1
            val current = run
            val open = handle ?: runCatching { handleFactory.create() }
                .onSuccess { handle = it }
                .getOrElse { error ->
                    end(
                        TranscriptEvent.Failure(
                            SystemSpeechRecognizerSession.ERROR_RECOGNIZER_UNAVAILABLE,
                            error.message ?: "speech recognizer unavailable",
                        ),
                    )
                    return
                }
            open.startListening(
                RecognitionRequest(
                    languageTag = SystemSpeechRecognizerSession.toLanguageTag(options.language),
                    partialResults = options.interimResults,
                    preferOffline = preferOffline,
                    biasingStrings = options.keyterms,
                    audioSource = source.read,
                ),
                Run(current, source.unreadBytes()),
            )
        }

        fun release() {
            endWatch?.cancel()
            source.abandon()
            recording.reset()
        }

        private fun words(): String = (phrases + partial).filter(String::isNotBlank).joinToString(" ")

        private fun draft() {
            val text = words()
            if (text.isNotEmpty()) channel.trySend(TranscriptEvent.Draft(id, text, sequence++))
        }

        private fun end(failure: TranscriptEvent.Failure? = null) {
            val text = words()
            release()
            segment = null
            if (failure != null && text.isEmpty()) {
                dropRecognizer()
                channel.trySend(failure)
                return
            }
            channel.trySend(TranscriptEvent.Final(id, text, sequence++))
            channel.trySend(TranscriptEvent.SegmentDone(id))
        }

        /**
         * A run is over. The segment is over with it only once the host finished
         * and the recognizer read everything; else the next run reads on.
         */
        private fun runEnded(progressed: Boolean) {
            partial = ""
            if (finishing && source.drained()) {
                end()
                return
            }
            idleRuns = if (progressed) 0 else idleRuns + 1
            if (idleRuns > MAX_IDLE_RUNS) {
                failed(SpeechRecognizer.ERROR_CLIENT)
                return
            }
            run += 1
            val next = run
            scope.launch {
                delay(RESTART_DELAY_MS)
                if (segment === this@Segment && run == next) listen()
            }
        }

        private fun failed(errorCode: Int) {
            run += 1
            dropRecognizer()
            val failure = TranscriptEvent.Failure(
                SystemSpeechRecognizerSession.failureCode(errorCode),
                "system speech recognizer error $errorCode",
            )
            if (!recordingComplete || replays >= MAX_REPLAYS || errorCode in PERMANENT_ERRORS) {
                end(failure)
                return
            }
            replays += 1
            idleRuns = 0
            VoiceLog.w(VoiceLog.DICTATION, "recognizer error $errorCode: replaying ${recording.size()} bytes")
            endWatch?.cancel()
            source.abandon()
            source = PcmPipe(scope)
            phrases.clear()
            partial = ""
            if (recording.size() > 0) source.offer(recording.toByteArray())
            if (finishing) {
                source.end()
                watchForEnd()
            }
            val next = run
            scope.launch {
                delay(REPLAY_DELAY_MS * replays)
                if (segment === this@Segment && run == next) listen()
            }
        }

        /**
         * The closed pipe ends a recognizer run by itself. One that keeps
         * waiting after it read everything is told to stop, and after
         * [RESULT_TIMEOUT_MS] the words it returned so far are the result.
         */
        private fun watchForEnd() {
            endWatch?.cancel()
            endWatch = scope.launch {
                // Held speech is fed at a limited rate, so only a recognizer that
                // reads nothing more counts as stuck.
                var waited = 0L
                var written = source.written
                while (!source.drained() && waited < DRAIN_TIMEOUT_MS) {
                    delay(POLL_MS)
                    waited = if (source.written == written) waited + POLL_MS else 0L
                    written = source.written
                }
                delay(STOP_GRACE_MS)
                handle?.let { runCatching { it.stopListening() } }
                delay(RESULT_TIMEOUT_MS)
                if (segment !== this@Segment) return@launch
                VoiceLog.w(VoiceLog.DICTATION, "recognizer did not end its session; using its words so far")
                run += 1
                // This job ends the segment itself; release() must not cancel it first.
                endWatch = null
                end()
                dropRecognizer()
            }
        }

        private inner class Run(private val number: Int, private val unreadAtStart: Int) : SpeechRecognizerHandle.Callbacks {
            private val startedAt = SystemClock.elapsedRealtime()
            private var heard = false

            private fun stale() = closed || segment !== this@Segment || number != run

            private fun progressed() = heard || source.unreadBytes() < unreadAtStart ||
                SystemClock.elapsedRealtime() - startedAt >= SHORTEST_RUN_MS

            override fun onReady() {
                if (stale() || ready) return
                ready = true
                channel.trySend(TranscriptEvent.SegmentReady(id))
            }

            override fun onPartial(text: String) {
                if (stale() || text.isEmpty()) return
                heard = true
                partial = text
                draft()
            }

            override fun onPhrase(text: String) {
                if (stale()) return
                partial = ""
                if (text.isNotBlank()) {
                    heard = true
                    phrases += text
                    draft()
                }
            }

            override fun onResult(text: String) {
                if (stale()) return
                onPhrase(text)
                runEnded(progressed())
            }

            override fun onSessionEnd() {
                if (stale()) return
                // Some services end a session without a result for the last phrase.
                if (partial.isNotBlank()) phrases += partial
                runEnded(progressed())
            }

            override fun onError(errorCode: Int) {
                if (stale()) return
                when (errorCode) {
                    SpeechRecognizer.ERROR_NO_MATCH, SpeechRecognizer.ERROR_SPEECH_TIMEOUT -> onSessionEnd()
                    else -> failed(errorCode)
                }
            }
        }
    }

    companion object {
        /** Two minutes at 16 kHz S16 mono, the bound of every buffered dictation tier. */
        private const val MAX_RECORDING_BYTES = SAMPLE_RATE * 2 * 120
        private const val MAX_REPLAYS = 2

        /** Runs in a row that ended at once without reading or returning anything before the recognizer counts as broken. */
        private const val MAX_IDLE_RUNS = 5
        private const val SHORTEST_RUN_MS = 500L
        private const val RESTART_DELAY_MS = 50L
        private const val REPLAY_DELAY_MS = 300L
        private const val POLL_MS = 50L
        private const val DRAIN_TIMEOUT_MS = 20_000L
        private const val STOP_GRACE_MS = 2_000L
        private const val RESULT_TIMEOUT_MS = 6_000L

        /** Repeating the same audio cannot change these. */
        private val PERMANENT_ERRORS = setOf(
            SpeechRecognizer.ERROR_INSUFFICIENT_PERMISSIONS,
            SpeechRecognizer.ERROR_LANGUAGE_NOT_SUPPORTED,
            SpeechRecognizer.ERROR_LANGUAGE_UNAVAILABLE,
        )
    }
}

/** 16 kHz S16 mono, the format every SpeechKit capture delivers. */
internal const val SAMPLE_RATE = 16_000

/**
 * Held speech reaches the recognizer this much faster than it was spoken, and
 * never more than [MAX_AHEAD_BYTES] ahead of what it read. Google's on-device
 * recognizer drops the middle of a recording it gets all at once.
 */
private const val CATCH_UP_RATE = 1.5
private const val CHUNK_BYTES = SAMPLE_RATE * 2 / 10
internal const val MAX_AHEAD_BYTES = CHUNK_BYTES * 2

/** Carries PCM to the recognizer's process without ever blocking the caller. */
internal class PcmPipe(scope: CoroutineScope) {
    private val ends = ParcelFileDescriptor.createPipe()

    /** Handed to the recognizer; it stays open here so the next run can read on. */
    val read: ParcelFileDescriptor = ends[0]
    private val queue = Channel<ByteArray>(Channel.UNLIMITED)

    @Volatile
    private var abandoned = false

    /** Bytes written to the pipe so far; grows as long as the recognizer reads. */
    @Volatile
    var written = 0L
        private set

    private val writer = scope.launch(Dispatchers.IO) {
        try {
            ParcelFileDescriptor.AutoCloseOutputStream(ends[1]).use { out ->
                for (pcm in queue) {
                    for (start in pcm.indices step CHUNK_BYTES) {
                        while (!abandoned && unreadBytes() >= MAX_AHEAD_BYTES) delay(READ_POLL_MS)
                        val size = minOf(CHUNK_BYTES, pcm.size - start)
                        out.write(pcm, start, size)
                        written += size
                        delay((size * 1_000L / (SAMPLE_RATE * 2 * CATCH_UP_RATE)).toLong())
                    }
                }
            }
        } catch (_: IOException) {
            // The read end is gone: the segment ended or is replayed elsewhere.
        }
    }

    fun offer(pcm: ByteArray) {
        queue.trySend(pcm)
    }

    /** No more audio: the reader meets the end of the stream after the last frame. */
    fun end() {
        queue.close()
    }

    /** Bytes waiting in the pipe itself. */
    fun unreadBytes(): Int =
        if (abandoned) 0 else runCatching { FileInputStream(read.fileDescriptor).available() }.getOrDefault(0)

    /** Everything offered was written and read. */
    fun drained(): Boolean = abandoned || (writer.isCompleted && unreadBytes() == 0)

    fun abandon() {
        if (abandoned) return
        abandoned = true
        queue.cancel()
        runCatching { read.close() }
    }

    private companion object {
        const val READ_POLL_MS = 10L
    }
}
