package io.kombify.speechkit.net

import android.content.Context
import com.google.firebase.ai.type.*
import io.kombify.speechkit.domain.*
import kotlinx.coroutines.*

/** Cloud audio transcription through the same admitted Firebase project and official SDK. */
class FirebaseAudioTranscriber(private val profile: ConnectionProfile.Firebase, private val context: Context) {
    suspend fun transcribe(bytes: ByteArray, mimeType: String, language: String? = null): String = coroutineScope {
        require(bytes.isNotEmpty() && bytes.size <= MAX_AUDIO_BYTES) { "Audio exceeds the supported request size" }
        require(mimeType.startsWith("audio/")) { "An audio media type is required" }
        val selection = StoredConnectionSelection(context)
        val job = currentCoroutineContext().job
        val guard = selection.withCurrent(profile) {
            val policy = StoredExecutionPolicy(context).read(profile)
            check(policy.allowNetwork && policy.mode != ExecutionMode.DEVICE_ONLY) { "Cloud transcription is disabled" }
            NetworkUseGuard.listenIfAllowed { job.cancel(); listOf(job) }
                ?: throw ExecutionFailure(ExecutionFailureKind.POLICY_DENIED, "Cloud transcription is disabled")
        }
        try {
            val ai = FirebaseAiServices.get(context, FirebaseAiProject(profile.applicationId, profile.projectId, profile.apiKey, true, profile.debugAppCheck))
            suspend fun generate(model: String) = ai.generativeModel(model, requestOptions = RequestOptions(timeoutInMillis = 30_000L)).generateContent(content {
                inlineData(bytes, mimeType)
                text("Transcribe the speech verbatim in its original language. Return only the transcript as plain text, " +
                    "without timestamps, speaker labels or commentary." +
                    (language?.takeIf { it.matches(Regex("[A-Za-z-]{2,20}")) }?.let { " Language hint: $it." } ?: ""))
            })
            // Gemini's dedicated speech-to-text model first; the project's text model answers when the
            // transcription model is unavailable to this project (not served, quota, outage). A refused
            // credential or blocked content is final and never retried on another model.
            val response = try {
                generate(TRANSCRIPTION_MODEL)
            } catch (failure: CancellationException) {
                throw failure
            } catch (failure: Exception) {
                if (failure is InvalidAPIKeyException || failure is PermissionMissingException ||
                    failure is PromptBlockedException || failure is ContentBlockedException) throw failure
                generate(profile.cloudModel)
            }
            selection.requireCurrent(profile)
            response.text?.let(::stripTimestamps)?.takeIf { it.isNotBlank() } ?: throw ExecutionFailure(ExecutionFailureKind.OTHER, "No speech was transcribed")
        } catch (failure: CancellationException) {
            throw failure
        } catch (failure: ExecutionFailure) {
            throw failure
        } catch (failure: Exception) {
            val kind = when (failure) {
                is InvalidAPIKeyException, is PermissionMissingException -> ExecutionFailureKind.AUTHORIZATION
                is PromptBlockedException, is ContentBlockedException -> ExecutionFailureKind.SAFETY
                is QuotaExceededException -> ExecutionFailureKind.POLICY_DENIED
                is RequestTimeoutException, is java.io.IOException -> ExecutionFailureKind.TRANSIENT
                else -> ExecutionFailureKind.OTHER
            }
            throw ExecutionFailure(kind, "Audio transcription failed", failure)
        } finally { guard.close() }
    }

    companion object {
        const val MAX_AUDIO_BYTES = 14 * 1024 * 1024
        /** Gemini's speech-to-text model; dictation and audio files use it before the text model. */
        const val TRANSCRIPTION_MODEL = "gemini-3.5-transcribe"
    }
}

// Short clips sometimes come back in subtitle form ("00:00:169 -> 00:01:219" lines or
// "[00:01]" prefixes); dictation inserts plain text only.
private val TIMESTAMP_LINE = Regex("""^\s*\[?\d{1,2}:\d{2}(?:[:.,]\d{1,3})*\]?\s*-+>\s*\[?\d{1,2}:\d{2}(?:[:.,]\d{1,3})*\]?\s*$""")
private val TIMESTAMP_PREFIX = Regex("""^\s*\[\d{1,2}:\d{2}(?:[:.,]\d{1,3})*\]\s*""")

internal fun stripTimestamps(text: String): String =
    text.lines()
        .filterNot { TIMESTAMP_LINE.matches(it) }
        .map { it.replace(TIMESTAMP_PREFIX, "") }
        .filter { it.isNotBlank() }
        .joinToString(" ") { it.trim() }
