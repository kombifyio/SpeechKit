package io.kombify.speechkit.net

import io.kombify.speechkit.stt.streaming.DictationSegmentOptions
import io.kombify.speechkit.stt.streaming.StreamingSttSession
import io.kombify.speechkit.stt.streaming.TranscriptEvent
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Deferred
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.async
import kotlinx.coroutines.cancel
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.receiveAsFlow
import java.io.ByteArrayOutputStream

/**
 * Batch tier of [StreamingSttSession] for transcribers that take whole audio
 * (Firebase AI Logic, the server's batch POST, buffered local adapters).
 *
 * With [phraseDrafts] the session does not wait for the end of the segment:
 * it cuts the audio at natural pauses while the person is still speaking,
 * transcribes each phrase in order through the same transcriber (so the same
 * execution policy applies to every phrase), and emits the growing text as
 * [TranscriptEvent.Draft]s. The hosting editor shows them as composing text.
 * On [finishSegment] only the last phrase is still open, so the
 * [TranscriptEvent.Final] follows quickly. If any phrase fails, the whole
 * segment is transcribed once instead, so a hiccup never loses words.
 * Without [phraseDrafts] there are no drafts: one Final per segment.
 */
class BatchDictationSession private constructor(
    private val transcribe: suspend (ByteArray, DictationSegmentOptions) -> BatchTranscribeResponse,
    private val maxBufferBytes: Int = FirebaseAudioTranscriber.MAX_AUDIO_BYTES - 44,
    private val phraseDrafts: Boolean = false,
) : StreamingSttSession {

    constructor(api: SpeechKitServerApi, sampleRateHz: Int = 16_000) : this({ pcm, options ->
        api.transcribe(WavEncoder.pcm16ToWav(pcm, sampleRateHz), language = options.language, model = options.model, prompt = options.promptHint, keyterms = options.keyterms)
    })

    companion object {
        fun withTranscriber(transcribe: suspend (ByteArray, DictationSegmentOptions) -> BatchTranscribeResponse): BatchDictationSession =
            BatchDictationSession({ pcm, options -> transcribe(WavEncoder.pcm16ToWav(pcm, 16_000), options) })

        /** Reuses one capture and one final-event lifecycle for local adapters without a WAV round trip. */
        fun withPcmTranscriber(
            maxBufferBytes: Int,
            phraseDrafts: Boolean = false,
            transcribe: suspend (ByteArray, DictationSegmentOptions) -> BatchTranscribeResponse,
        ): BatchDictationSession = BatchDictationSession(transcribe, maxBufferBytes, phraseDrafts)

        // 16 kHz mono PCM16.
        private const val BYTES_PER_MS = 32
        // Sentence pauses in natural speech are often only 200–300 ms.
        private const val SILENCE_RMS = 0.018f
        private const val MIN_VOICED_MS = 500
        private const val PAUSE_MS = 200
        private const val LONG_PHRASE_MS = 3_500
        private const val LONG_PHRASE_PAUSE_MS = 100
        private const val MAX_PHRASE_MS = 7_000
    }

    private val channel = Channel<TranscriptEvent>(Channel.UNLIMITED)
    private val buffer = ByteArrayOutputStream()
    private var options = DictationSegmentOptions()
    private var segmentId = 0L

    @Volatile
    private var active = false
    @Volatile private var closed = false
    @Volatile private var processing: Job? = null

    // Phrase state, guarded by [buffer].
    private val phraseScope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private var phraseStart = 0
    private var voicedMs = 0
    private var silenceMs = 0
    private var phraseChain: Deferred<Boolean>? = null
    private val phraseTexts = mutableListOf<String>()
    private var phraseFailed = false

    override val events: Flow<TranscriptEvent> = channel.receiveAsFlow()

    override suspend fun startSegment(options: DictationSegmentOptions) {
        check(!closed && processing == null) { "Audio session is unavailable" }
        this.options = options
        synchronized(buffer) {
            buffer.reset()
            resetPhrases()
        }
        segmentId += 1
        active = true
        channel.trySend(TranscriptEvent.SegmentReady(segmentId))
    }

    override suspend fun sendAudio(pcm: ByteArray) {
        if (active) synchronized(buffer) {
            if (buffer.size() + pcm.size > maxBufferBytes) {
                active = false
                buffer.reset()
                resetPhrases()
                channel.trySend(TranscriptEvent.Failure(code = "audio_too_long", message = "Audio recording is too long"))
                channel.trySend(TranscriptEvent.SegmentDone(segmentId))
                return
            }
            buffer.write(pcm)
            if (phraseDrafts) trackPhrase(pcm)
        }
    }

    /** Called under the buffer lock: cuts a phrase at a pause and transcribes it in order. */
    private fun trackPhrase(pcm: ByteArray) {
        val ms = pcm.size / BYTES_PER_MS
        if (rms(pcm) < SILENCE_RMS) silenceMs += ms else { voicedMs += ms; silenceMs = 0 }
        val phraseMs = (buffer.size() - phraseStart) / BYTES_PER_MS
        val pause = if (phraseMs >= LONG_PHRASE_MS) LONG_PHRASE_PAUSE_MS else PAUSE_MS
        val cut = voicedMs >= MIN_VOICED_MS && (silenceMs >= pause || phraseMs >= MAX_PHRASE_MS)
        if (!cut) {
            // A leading pause belongs to nobody: keep the next phrase short.
            if (voicedMs == 0 && silenceMs >= PAUSE_MS) phraseStart = buffer.size()
            return
        }
        val end = buffer.size()
        val chunk = buffer.toByteArray().copyOfRange(phraseStart, end)
        phraseStart = end
        voicedMs = 0
        silenceMs = 0
        enqueuePhrase(chunk, segmentId)
    }

    private fun enqueuePhrase(chunk: ByteArray, sid: Long) {
        val previous = phraseChain
        val segmentOptions = options
        phraseChain = phraseScope.async {
            val earlierOk = previous?.await() ?: true
            try {
                if (!earlierOk || closed || segmentId != sid) return@async false
                val text = transcribe(chunk, segmentOptions).text.trim()
                val draft = synchronized(buffer) {
                    if (segmentId != sid) return@async false
                    if (text.isNotEmpty()) phraseTexts += text
                    phraseTexts.joinToString(" ")
                }
                if (draft.isNotEmpty() && !closed && segmentId == sid) {
                    channel.trySend(TranscriptEvent.Draft(sid, draft))
                }
                true
            } catch (error: CancellationException) {
                throw error
            } catch (error: Exception) {
                synchronized(buffer) { phraseFailed = true }
                false
            } finally {
                chunk.fill(0)
            }
        }
    }

    private fun resetPhrases() {
        phraseChain?.cancel()
        phraseChain = null
        phraseTexts.clear()
        phraseStart = 0
        voicedMs = 0
        silenceMs = 0
        phraseFailed = false
    }

    override suspend fun finishSegment(): Unit = coroutineScope {
        if (!active || closed) return@coroutineScope
        active = false
        val sid = segmentId
        var pending: Deferred<Boolean>? = null
        val pcm = synchronized(buffer) {
            val snapshot = buffer.toByteArray()
            if (phraseDrafts && phraseChain != null) {
                // Transcribe only the open tail; earlier phrases are done or in flight.
                val tail = snapshot.copyOfRange(phraseStart, snapshot.size)
                if (voicedMs > 0 && tail.isNotEmpty()) enqueuePhrase(tail, sid) else tail.fill(0)
                pending = phraseChain
            }
            buffer.reset()
            snapshot
        }
        if (pcm.isEmpty()) {
            channel.trySend(TranscriptEvent.SegmentDone(sid))
            return@coroutineScope
        }
        processing = currentCoroutineContext()[Job]
        try {
        runCatching {
            currentCoroutineContext().ensureActive()
            check(!closed)
            // Phrases are cut from a running stream and may lose context at their edges, so the
            // final is one transcription of the whole segment; the joined phrases are the fallback.
            val phrased = pending?.let { chain ->
                val ok = runCatching { chain.await() }.getOrDefault(false)
                synchronized(buffer) {
                    if (ok && !phraseFailed && phraseTexts.isNotEmpty()) BatchTranscribeResponse(text = phraseTexts.joinToString(" ")) else null
                }
            }
            try {
                transcribe(pcm, options)
            } catch (error: CancellationException) {
                throw error
            } catch (error: Exception) {
                phrased ?: throw error
            }
        }
            .onSuccess { result ->
                currentCoroutineContext().ensureActive()
                if (closed || segmentId != sid) return@onSuccess
                channel.trySend(
                    TranscriptEvent.Final(
                        segmentId = sid,
                        text = result.text,
                        confidence = result.confidence,
                    ),
                )
            }
            .onFailure { error ->
                if (error is CancellationException) throw error
                if (closed || segmentId != sid) return@onFailure
                channel.trySend(
                    TranscriptEvent.Failure(
                        code = (error as? SpeechKitApiException)?.code ?: "batch_failed",
                        message = "Audio transcription failed",
                    ),
                )
            }
        // Contract: every started segment terminates with SegmentDone, on
        // the failure path too — consumers gate segment completion on it.
        if (!closed && segmentId == sid) channel.trySend(TranscriptEvent.SegmentDone(sid))
        } finally {
            pcm.fill(0)
            synchronized(buffer) { resetPhrases() }
            processing = null
        }
    }

    override suspend fun close() {
        closed = true
        active = false
        processing?.cancel()
        synchronized(buffer) {
            buffer.reset()
            resetPhrases()
        }
        phraseScope.cancel()
        channel.trySend(TranscriptEvent.Closed(StreamEndReasons.CLIENT))
        channel.close()
    }
}

/** PCM16 little-endian RMS in 0..1. */
private fun rms(pcm: ByteArray): Float {
    if (pcm.size < 2) return 0f
    var sum = 0.0
    for (i in 0 until pcm.size - 1 step 2) {
        val sample = ((pcm[i].toInt() and 255) or (pcm[i + 1].toInt() shl 8)).toShort().toDouble() / 32768.0
        sum += sample * sample
    }
    return kotlin.math.sqrt(sum / (pcm.size / 2)).toFloat()
}
