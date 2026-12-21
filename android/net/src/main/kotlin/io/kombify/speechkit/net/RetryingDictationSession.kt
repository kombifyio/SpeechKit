package io.kombify.speechkit.net

import io.kombify.speechkit.log.VoiceLog
import io.kombify.speechkit.stt.streaming.DictationSegmentOptions
import io.kombify.speechkit.stt.streaming.StreamingSttSession
import io.kombify.speechkit.stt.streaming.TranscriptEvent
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.flow.takeWhile
import java.io.ByteArrayOutputStream

/**
 * Decorates a streaming [StreamingSttSession] with a one-shot rescue: when the
 * stream dies mid-segment, the segment's uncommitted PCM is transcribed once
 * through the on-device model ([localSessionFactory]) or a hosted batch
 * session (`POST /v1/dictation/transcribe`), and a [TranscriptEvent.Final] is
 * emitted in place of the failure. A dropped stream costs latency, never the
 * person's sentence (golden rule 1).
 *
 * What counts as a dead stream:
 * - `ws_failure`, the transport-level loss the `DictationWsClient` emits
 *   before `Closed` ([retryableCodes]).
 * - A server-side provider failure (`provider_stream_failed`,
 *   `provider_stream_closed`, [rescueBeforeFinalCodes]) only while no Final of
 *   the segment was committed: the server ends that segment terminally, so the
 *   whole segment is still in the buffer and nothing is transcribed twice.
 *
 * Takeover of the ongoing capture: a stream that dies while the person is
 * still speaking does not end the segment. The failure is held back, the
 * caller keeps capturing, every further frame goes into the rescue buffer
 * only (the dead stream gets nothing more), and the segment is transcribed
 * when the caller finishes it ([finishSegment]). A failure that arrives after
 * the finish is rescued at once. [close] abandons a takeover without a result.
 *
 * Buffering semantics:
 * - PCM is buffered per segment from `startSegment` on, capped at
 *   [maxBufferBytes] (~2 min at 16 kHz S16 mono by default). On overflow
 *   before a failure the rescue is disarmed for that segment (a partial retry
 *   would silently truncate the dictation); an overflow during a takeover
 *   transcribes what the buffer holds at once.
 * - Every streamed [TranscriptEvent.Final] clears the buffer: that audio is
 *   already committed downstream, so a later rescue only re-transcribes the
 *   uncommitted tail instead of duplicating text.
 * - The rescue Final is re-mapped onto the failing stream's segment id so
 *   consumer correlation (composing region per segment) keeps working; the
 *   server's own `SegmentDone` of a rescued segment is dropped.
 *
 * On a successful rescue the original Failure is swallowed and replaced by
 * `Final` + `SegmentDone`; the delegate's trailing `Closed` still flows so
 * consumers release the dead session. A takeover that captured no audio ends
 * with a plain `SegmentDone`. If every rescue fails, the original Failure is
 * forwarded unchanged.
 */
class RetryingDictationSession(
    private val delegate: StreamingSttSession,
    private val batchSessionFactory: suspend () -> StreamingSttSession,
    private val localSessionFactory: (suspend () -> StreamingSttSession)? = null,
    private val retryableCodes: Set<String> = DEFAULT_RETRYABLE_CODES,
    private val rescueBeforeFinalCodes: Set<String> = DEFAULT_RESCUE_BEFORE_FINAL_CODES,
    private val maxBufferBytes: Int = DEFAULT_MAX_BUFFER_BYTES,
) : StreamingSttSession {

    override val capturesOwnAudio: Boolean get() = delegate.capturesOwnAudio
    override val inputLevel get() = delegate.inputLevel

    private val buffer = ByteArrayOutputStream()

    @Volatile
    private var options = DictationSegmentOptions()

    /** A segment is open and its PCM is buffered. Written under [lock]. */
    @Volatile
    private var segmentActive = false

    /** [close] was called; no takeover may start after it. Guarded by [lock]. */
    private var closed = false

    /**
     * The stream of this segment died and the rescue took it over: no further
     * frame of the segment reaches [delegate]. Cleared by [startSegment].
     */
    @Volatile
    private var streamTakenOver = false

    @Volatile
    private var bufferOverflow = false

    @Volatile
    private var retriedThisSegment = false

    /**
     * The open segment's id: the last one the server acknowledged, or a fresh
     * synthetic (negative) id from [startSegment] until the server names it, so
     * a rescue before `SegmentReady` never reuses the previous segment's id.
     */
    @Volatile
    private var currentSegmentId = 0L

    /** Last synthetic segment id handed out; server ids are never negative. */
    private var syntheticSegmentId = -1L

    /** A streamed Final of this segment was committed downstream. */
    @Volatile
    private var finalThisSegment = false

    /** The caller finished this segment; a failure now is rescued at once. */
    private var finishRequested = false

    /**
     * Set while the rescue owns the ongoing capture of a segment whose stream
     * died: completed with true by [finishSegment] (or a full buffer), with
     * false by [close]. Guarded by [lock] together with [finishRequested],
     * [segmentActive] and [closed].
     */
    @Volatile
    private var takeover: CompletableDeferred<Boolean>? = null

    /**
     * Segment id whose server `SegmentDone` the rescue already answered. It
     * survives [startSegment]: a late `SegmentDone` of the rescued segment
     * must not end the next one.
     */
    @Volatile
    private var rescuedSegmentId: Long? = null

    private val lock = Any()

    override val events: Flow<TranscriptEvent> = flow {
        delegate.events.collect { event ->
            when (event) {
                is TranscriptEvent.SegmentReady -> {
                    currentSegmentId = event.segmentId
                    emit(event)
                }

                is TranscriptEvent.Draft -> {
                    currentSegmentId = event.segmentId
                    emit(event)
                }

                is TranscriptEvent.Final -> {
                    currentSegmentId = event.segmentId
                    finalThisSegment = true
                    // This audio is committed downstream now — a later rescue
                    // must not transcribe it again.
                    synchronized(buffer) { buffer.reset() }
                    emit(event)
                }

                is TranscriptEvent.SegmentDone -> {
                    // The rescue already ended this segment downstream.
                    if (rescuedSegmentId == event.segmentId) {
                        rescuedSegmentId = null
                        return@collect
                    }
                    synchronized(lock) { segmentActive = false }
                    synchronized(buffer) { buffer.reset() }
                    emit(event)
                }

                is TranscriptEvent.Failure -> {
                    // After a provider failure the server ended the segment, so
                    // the frames sent before the takeover answer no_active_segment.
                    // The rescue buffer already holds them.
                    if (event.code == StreamErrorCodes.NO_ACTIVE_SEGMENT && retriedThisSegment) return@collect
                    if (!shouldRetry(event.code)) {
                        emit(event)
                        return@collect
                    }
                    // The stream died while the person may still be speaking:
                    // hold the failure back and let the caller's capture run on
                    // into the buffer until it finishes the segment. Decided
                    // under the lock so a concurrent close() either sees the
                    // takeover (and abandons it) or prevents it.
                    val decision = synchronized(lock) {
                        when {
                            closed -> Takeover.Closed
                            !segmentActive -> Takeover.Inactive
                            else -> {
                                streamTakenOver = true
                                if (finishRequested) {
                                    Takeover.Finished
                                } else {
                                    Takeover.Held(CompletableDeferred<Boolean>().also { takeover = it })
                                }
                            }
                        }
                    }
                    when (decision) {
                        Takeover.Closed -> return@collect
                        Takeover.Inactive -> {
                            emit(event)
                            return@collect
                        }
                        else -> Unit
                    }
                    val signal = (decision as? Takeover.Held)?.signal
                    if (signal != null) {
                        VoiceLog.w(
                            VoiceLog.DICTATION,
                            "stream ${event.code}: rescue takes over the ongoing capture " +
                                "(${synchronized(buffer) { buffer.size() }} bytes so far)",
                        )
                        val proceed = try {
                            signal.await()
                        } finally {
                            // The segment stops buffering before the takeover is
                            // released: frames still arriving neither refill the
                            // buffer the rescue snapshots nor reach the dead stream.
                            synchronized(lock) {
                                segmentActive = false
                                if (takeover === signal) takeover = null
                            }
                        }
                        // Closed by the caller: nothing to deliver.
                        if (!proceed || synchronized(lock) { closed }) return@collect
                    } else {
                        synchronized(lock) { segmentActive = false }
                    }
                    val segmentId = currentSegmentId
                    val rescue = runBatchRescue(segmentId)
                    when {
                        rescue.final != null -> {
                            rescuedSegmentId = segmentId
                            emit(rescue.final)
                            emit(TranscriptEvent.SegmentDone(rescue.final.segmentId))
                        }
                        // A takeover in which nothing more was captured loses no
                        // words: the segment simply ends.
                        rescue.empty && signal != null -> {
                            rescuedSegmentId = segmentId
                            emit(TranscriptEvent.SegmentDone(segmentId))
                        }
                        else -> emit(event)
                    }
                }

                is TranscriptEvent.Closed -> emit(event)
            }
        }
    }

    override suspend fun startSegment(options: DictationSegmentOptions) {
        this.options = options
        synchronized(buffer) { buffer.reset() }
        bufferOverflow = false
        retriedThisSegment = false
        finalThisSegment = false
        synchronized(lock) {
            syntheticSegmentId -= 1
            currentSegmentId = syntheticSegmentId
            finishRequested = false
            streamTakenOver = false
            segmentActive = true
        }
        delegate.startSegment(options)
    }

    override suspend fun sendAudio(pcm: ByteArray) {
        val owner: CompletableDeferred<Boolean>?
        val takenOver: Boolean
        synchronized(lock) {
            owner = takeover
            takenOver = streamTakenOver
            if (segmentActive) {
                synchronized(buffer) {
                    if (buffer.size() + pcm.size <= maxBufferBytes) {
                        buffer.write(pcm)
                    } else {
                        bufferOverflow = true
                    }
                }
            }
        }
        if (owner != null) {
            // The rescue owns this capture. A full buffer transcribes what it
            // holds instead of growing on.
            if (bufferOverflow) owner.complete(true)
            return
        }
        // The dead stream of a taken-over segment gets nothing until the next
        // startSegment.
        if (takenOver) return
        delegate.sendAudio(pcm)
    }

    override suspend fun finishSegment() {
        val owner = synchronized(lock) {
            finishRequested = true
            takeover
        }
        if (owner != null) {
            // The stream is gone: the rescue transcribes the whole capture now.
            owner.complete(true)
            return
        }
        // The buffer intentionally survives until SegmentDone: a failure
        // during finalize is exactly the window the rescue exists for.
        delegate.finishSegment()
    }

    override suspend fun keepAlive(): Boolean = delegate.keepAlive()

    override suspend fun close() {
        val owner = synchronized(lock) {
            closed = true
            segmentActive = false
            takeover.also { takeover = null }
        }
        owner?.complete(false)
        synchronized(buffer) { buffer.reset() }
        delegate.close()
    }

    override fun toString(): String = "RetryingDictationSession($delegate)"

    /**
     * Whether [code] ends a segment the rescue may transcribe. An empty buffer
     * still arms a takeover: the person may go on speaking after the drop.
     */
    private fun shouldRetry(code: String): Boolean {
        val rescuable = code in retryableCodes || (code in rescueBeforeFinalCodes && !finalThisSegment)
        if (!rescuable || !segmentActive || retriedThisSegment || bufferOverflow) return false
        val finished = synchronized(lock) { finishRequested }
        return !finished || synchronized(buffer) { buffer.size() } > 0
    }

    private class Rescue(val final: TranscriptEvent.Final?, val empty: Boolean)

    /** How a rescuable failure meets the segment's state. */
    private sealed interface Takeover {
        /** [close] came first: nothing to deliver. */
        data object Closed : Takeover

        /** The segment already ended: the failure is forwarded. */
        data object Inactive : Takeover

        /** The caller already finished the segment: rescued at once. */
        data object Finished : Takeover

        /** The rescue owns the ongoing capture until [signal] completes. */
        class Held(val signal: CompletableDeferred<Boolean>) : Takeover
    }

    /** Runs the buffered audio through the local, then the batch session. */
    private suspend fun runBatchRescue(segmentId: Long): Rescue {
        retriedThisSegment = true
        val pcm = synchronized(buffer) {
            val snapshot = buffer.toByteArray()
            buffer.reset()
            snapshot
        }
        if (pcm.isEmpty()) return Rescue(null, empty = true)

        return try {
            val rescued = listOfNotNull(localSessionFactory, batchSessionFactory)
                .firstNotNullOfOrNull { factory -> rescueWith(factory, pcm, segmentId) }
            VoiceLog.i(VoiceLog.DICTATION, "stream rescue ${if (rescued != null) "transcribed" else "failed for"} ${pcm.size} bytes")
            Rescue(rescued, empty = false)
        } finally { pcm.fill(0) }
    }

    private suspend fun rescueWith(
        factory: suspend () -> StreamingSttSession,
        pcm: ByteArray,
        segmentId: Long,
    ): TranscriptEvent.Final? =
        runCatching {
            val batch = factory()
            try {
                batch.startSegment(options)
                batch.sendAudio(pcm)
                batch.finishSegment()
                // BatchDictationSession buffers its events in an unbounded
                // channel, so after finishSegment the terminal events are
                // already queued; SegmentDone bounds the read.
                var rescued: TranscriptEvent.Final? = null
                batch.events
                    .takeWhile { it !is TranscriptEvent.SegmentDone }
                    .collect { event ->
                        if (event is TranscriptEvent.Final) rescued = event
                    }
                rescued?.copy(segmentId = segmentId)
            } finally {
                runCatching { batch.close() }
            }
        }.onFailure { if (it is CancellationException) throw it }.getOrNull()

    companion object {
        /** Transport-level stream loss: always rescued. */
        val DEFAULT_RETRYABLE_CODES: Set<String> = setOf("ws_failure")

        /**
         * Server-side provider failures. The server ends that segment
         * terminally (error + `segment_done`, no later transcript), so the
         * segment is rescued only while none of its Finals was committed:
         * then the buffer holds the whole segment and nothing is committed twice.
         */
        val DEFAULT_RESCUE_BEFORE_FINAL_CODES: Set<String> = setOf(
            StreamErrorCodes.PROVIDER_STREAM_FAILED,
            StreamErrorCodes.PROVIDER_STREAM_CLOSED,
        )

        /** ~2 minutes at 16 kHz S16 mono — far beyond a typical IME segment. */
        const val DEFAULT_MAX_BUFFER_BYTES: Int = 16_000 * 2 * 120
    }
}
