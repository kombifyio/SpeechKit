package io.kombify.speechkit.app.ui

import android.content.Context
import android.os.Build
import android.os.SystemClock
import android.speech.SpeechRecognizer
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateListOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import io.kombify.speechkit.R
import io.kombify.speechkit.app.hybrid.HybridRuntime
import io.kombify.speechkit.domain.ConnectionProfile
import io.kombify.speechkit.domain.ConnectionProfileSource
import io.kombify.speechkit.domain.ExecutionFailure
import io.kombify.speechkit.domain.ExecutionLocation
import io.kombify.speechkit.hybrid.DeviceReadiness
import io.kombify.speechkit.net.FirebaseAudioTranscriber
import io.kombify.speechkit.net.FirebaseLiveProbe
import io.kombify.speechkit.net.LocalSpeechAdapters
import io.kombify.speechkit.net.SpeechKitApiException
import io.kombify.speechkit.net.SpeechKitServerApi
import io.kombify.speechkit.net.VoiceAgentCatalog
import io.kombify.speechkit.net.WavEncoder
import io.kombify.speechkit.stt.parakeet.ParakeetOnDevice
import io.kombify.speechkit.stt.streaming.DictationSegmentOptions
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Job
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull
import java.util.Locale

/** One feature the person uses; every check belongs to one. */
internal enum class TestFeature(val label: Int) {
    DICTATION(R.string.connection_tests_feature_dictation),
    TEXT(R.string.connection_tests_feature_text),
    VOICE_AGENT(R.string.connection_tests_feature_voice_agent),
}

internal enum class TestStatus { OK, WARN, FAIL, SKIPPED }

/** What the person can do about a result right from the list. */
internal enum class TestFix(val label: Int) {
    OPEN_MODELS(R.string.connection_tests_fix_open_models),
    DOWNLOAD_NANO(R.string.connection_tests_fix_download_nano),
    CONNECT(R.string.connection_tests_fix_connect),
}

internal data class TestResult(
    val feature: TestFeature,
    val target: String,
    val status: TestStatus,
    val detail: String,
    val fix: TestFix? = null,
)

/**
 * Runs every connection check for the current device and connection: on-device engines (system
 * recognizer, offline model, Gemini Nano, local voice) and the cloud side of the selected
 * connection (Firebase AI Logic, a SpeechKit endpoint or the kombify account). Each check is
 * bounded and reports its own verbatim failure, so one broken provider never hides the others.
 */
internal object ConnectionTests {
    private const val CHECK_TIMEOUT_MS = 30_000L

    suspend fun run(context: Context, profile: ConnectionProfile, emit: (TestResult) -> Unit) {
        val checks = buildList<suspend () -> List<TestResult>> {
            add { dictationDevice(context) }
            add { dictationCloud(context, profile) }
            add { textDevice(context) }
            add { textCloud(context, profile) }
            add { voiceAgent(context, profile) }
        }
        for (check in checks) {
            val results = try {
                withTimeoutOrNull(CHECK_TIMEOUT_MS) { check() }
                    ?: listOf(TestResult(TestFeature.VOICE_AGENT, context.getString(R.string.connection_tests_target_unknown), TestStatus.FAIL,
                        context.getString(R.string.connection_tests_timeout)))
            } catch (cancelled: CancellationException) {
                throw cancelled
            } catch (failure: Exception) {
                listOf(TestResult(TestFeature.VOICE_AGENT, context.getString(R.string.connection_tests_target_unknown), TestStatus.FAIL, describe(failure)))
            }
            results.forEach(emit)
        }
    }

    private fun describe(failure: Throwable): String = when (failure) {
        is SpeechKitApiException -> listOfNotNull("HTTP ${failure.httpStatus}", failure.code, failure.message).joinToString(" · ")
        is ExecutionFailure -> "${failure.kind.name.lowercase()}: ${failure.message}" + (failure.cause?.message?.let { " ($it)" } ?: "")
        else -> "${failure.javaClass.simpleName}: ${failure.message ?: ""}".trim()
    }

    private suspend fun <T> timed(block: suspend () -> T): Pair<T, Long> {
        val start = SystemClock.elapsedRealtime()
        val value = block()
        return value to (SystemClock.elapsedRealtime() - start)
    }

    private suspend fun dictationDevice(context: Context): List<TestResult> {
        val language = Locale.getDefault().toLanguageTag()
        val system = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S && SpeechRecognizer.isOnDeviceRecognitionAvailable(context))
            TestResult(TestFeature.DICTATION, context.getString(R.string.connection_tests_target_system_recognizer), TestStatus.OK,
                context.getString(R.string.connection_tests_detail_available))
        else TestResult(TestFeature.DICTATION, context.getString(R.string.connection_tests_target_system_recognizer), TestStatus.WARN,
            context.getString(R.string.connection_tests_detail_system_recognizer_missing))
        val offline = if (ParakeetOnDevice.usableFiles(context) != null)
            TestResult(TestFeature.DICTATION, context.getString(R.string.connection_tests_target_offline_model), TestStatus.OK,
                context.getString(R.string.connection_tests_detail_installed))
        else TestResult(TestFeature.DICTATION, context.getString(R.string.connection_tests_target_offline_model), TestStatus.WARN,
            context.getString(R.string.connection_tests_detail_offline_missing), TestFix.OPEN_MODELS)
        val adapters = LocalSpeechAdapters.router(context)
        val adapterResult = when {
            adapters == null -> null
            adapters.available(DictationSegmentOptions(language = language)) ->
                TestResult(TestFeature.DICTATION, context.getString(R.string.connection_tests_target_local_adapters), TestStatus.OK,
                    context.getString(R.string.connection_tests_detail_available))
            else -> TestResult(TestFeature.DICTATION, context.getString(R.string.connection_tests_target_local_adapters), TestStatus.WARN,
                context.getString(R.string.connection_tests_detail_local_adapters_missing, language), TestFix.OPEN_MODELS)
        }
        return listOfNotNull(system, offline, adapterResult)
    }

    private suspend fun dictationCloud(context: Context, profile: ConnectionProfile): List<TestResult> = when (profile) {
        is ConnectionProfile.Firebase -> {
            val target = context.getString(R.string.connection_tests_target_firebase_transcription, FirebaseAudioTranscriber.TRANSCRIPTION_MODEL)
            // One second of silence: an accepted request proves project, App Check and model access.
            val silence = WavEncoder.pcm16ToWav(ByteArray(32_000), 16_000)
            try {
                val (_, ms) = timed { FirebaseAudioTranscriber(profile, context).transcribe(silence, "audio/wav") }
                listOf(TestResult(TestFeature.DICTATION, target, TestStatus.OK, context.getString(R.string.connection_tests_detail_reachable_ms, ms)))
            } catch (failure: ExecutionFailure) {
                if (failure.message == "No speech was transcribed") listOf(TestResult(TestFeature.DICTATION, target, TestStatus.OK,
                    context.getString(R.string.connection_tests_detail_reachable)))
                else listOf(TestResult(TestFeature.DICTATION, target, TestStatus.FAIL, describe(failure)))
            } catch (failure: IllegalStateException) {
                listOf(TestResult(TestFeature.DICTATION, target, TestStatus.SKIPPED, describe(failure)))
            }
        }
        is ConnectionProfile.Server -> {
            val target = context.getString(R.string.connection_tests_target_endpoint, profile.normalizedBaseUrl)
            val (healthy, ms) = timed { SpeechKitServerApi(profile, context = context).healthy() }
            listOf(TestResult(TestFeature.DICTATION, target, if (healthy) TestStatus.OK else TestStatus.FAIL,
                if (healthy) context.getString(R.string.connection_tests_detail_reachable_ms, ms) else context.getString(R.string.connection_tests_detail_unreachable)))
        }
        else -> listOf(TestResult(TestFeature.DICTATION, context.getString(R.string.connection_tests_target_cloud), TestStatus.SKIPPED,
            context.getString(R.string.connection_tests_detail_no_cloud), TestFix.CONNECT))
    }

    private suspend fun textDevice(context: Context): List<TestResult> {
        if (!HybridRuntime.isFirebaseConfigured()) return emptyList()
        val target = context.getString(R.string.connection_tests_target_nano)
        val readiness = try {
            HybridRuntime.model(context).readiness()
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (failure: Exception) {
            return listOf(TestResult(TestFeature.TEXT, target, TestStatus.FAIL, describe(failure)))
        }
        return listOf(when (readiness) {
            DeviceReadiness.AVAILABLE -> TestResult(TestFeature.TEXT, target, TestStatus.OK, context.getString(R.string.connection_tests_detail_available))
            DeviceReadiness.DOWNLOADABLE -> TestResult(TestFeature.TEXT, target, TestStatus.WARN,
                context.getString(R.string.connection_tests_detail_nano_downloadable), TestFix.DOWNLOAD_NANO)
            DeviceReadiness.DOWNLOADING -> TestResult(TestFeature.TEXT, target, TestStatus.WARN, context.getString(R.string.connection_tests_detail_nano_downloading))
            DeviceReadiness.UNAVAILABLE -> TestResult(TestFeature.TEXT, target, TestStatus.FAIL, context.getString(R.string.connection_tests_detail_nano_unavailable))
            DeviceReadiness.UNKNOWN -> TestResult(TestFeature.TEXT, target, TestStatus.WARN, context.getString(R.string.connection_tests_detail_unknown))
        })
    }

    private suspend fun textCloud(context: Context, profile: ConnectionProfile): List<TestResult> {
        val target = when (profile) {
            is ConnectionProfile.Firebase -> context.getString(R.string.connection_tests_target_firebase_text, profile.cloudModel)
            is ConnectionProfile.Server -> context.getString(R.string.connection_tests_target_endpoint, profile.normalizedBaseUrl)
            is ConnectionProfile.Byok -> context.getString(R.string.connection_tests_target_gemini_key)
            else -> return listOf(TestResult(TestFeature.TEXT, context.getString(R.string.connection_tests_target_cloud), TestStatus.SKIPPED,
                context.getString(R.string.connection_tests_detail_no_cloud), TestFix.CONNECT))
        }
        return try {
            val result = HybridRuntime.generate(context, profile, "Reply with exactly: OK", firebaseCloud = true)
            val where = if (result.location == ExecutionLocation.DEVICE) context.getString(R.string.connection_tests_detail_answered_device)
                else context.getString(R.string.connection_tests_detail_answered_cloud)
            val model = result.value.modelName.ifBlank { "-" }
            listOf(TestResult(TestFeature.TEXT, target, TestStatus.OK,
                context.getString(R.string.connection_tests_detail_answer, where, model, result.value.latencyMs)))
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (failure: Exception) {
            listOf(TestResult(TestFeature.TEXT, target, TestStatus.FAIL, describe(failure)))
        }
    }

    private suspend fun voiceAgent(context: Context, profile: ConnectionProfile): List<TestResult> {
        val local = if (HybridRuntime.localVoiceReady(context))
            TestResult(TestFeature.VOICE_AGENT, context.getString(R.string.connection_tests_target_local_voice), TestStatus.OK,
                context.getString(R.string.connection_tests_detail_available))
        else TestResult(TestFeature.VOICE_AGENT, context.getString(R.string.connection_tests_target_local_voice), TestStatus.WARN,
            context.getString(R.string.connection_tests_detail_local_voice_missing), TestFix.OPEN_MODELS)
        val cloud = when (profile) {
            is ConnectionProfile.Firebase -> {
                val target = context.getString(R.string.connection_tests_target_firebase_live, profile.liveModel)
                try {
                    val ms = FirebaseLiveProbe.connect(context, profile)
                    listOf(TestResult(TestFeature.VOICE_AGENT, target, TestStatus.OK, context.getString(R.string.connection_tests_detail_session_opened_ms, ms)))
                } catch (cancelled: CancellationException) {
                    throw cancelled
                } catch (failure: Exception) {
                    listOf(TestResult(TestFeature.VOICE_AGENT, target, TestStatus.FAIL, describe(failure)))
                }
            }
            is ConnectionProfile.Server -> {
                // The endpoint reports, per voice provider, whether it is configured, has credentials and runs.
                val names = VoiceAgentCatalog.bundled().associate { it.id to it.name }
                val readiness = SpeechKitServerApi(profile, context = context).voiceAgentReadiness()
                if (readiness.isEmpty()) listOf(TestResult(TestFeature.VOICE_AGENT, context.getString(R.string.connection_tests_target_endpoint, profile.normalizedBaseUrl),
                    TestStatus.FAIL, context.getString(R.string.connection_tests_detail_no_providers)))
                else readiness.sortedWith(compareByDescending<io.kombify.speechkit.net.VoiceAgentReadiness> { it.ready }.thenBy { names[it.profileId] ?: it.profileId })
                    .map { entry ->
                        val name = names[entry.profileId] ?: entry.profileId
                        if (entry.ready) TestResult(TestFeature.VOICE_AGENT, name, TestStatus.OK,
                            context.getString(if (entry.default) R.string.connection_tests_detail_ready_default else R.string.connection_tests_detail_ready))
                        else TestResult(TestFeature.VOICE_AGENT, name, TestStatus.FAIL,
                            context.getString(R.string.connection_tests_detail_not_ready, entry.missing.ifEmpty { listOfNotNull(entry.disabledReasonId) }.joinToString(", ").ifBlank { "-" }))
                    }
            }
            else -> listOf(TestResult(TestFeature.VOICE_AGENT, context.getString(R.string.connection_tests_target_cloud), TestStatus.SKIPPED,
                context.getString(R.string.connection_tests_detail_no_cloud), TestFix.CONNECT))
        }
        return listOf(local) + cloud
    }
}

@Composable
internal fun ConnectionTestsSection(profileSource: ConnectionProfileSource, onOpenModels: () -> Unit) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val results = remember { mutableStateListOf<TestResult>() }
    var running by remember { mutableStateOf(false) }
    var job by remember { mutableStateOf<Job?>(null) }
    var fixMessage by remember { mutableStateOf<String?>(null) }

    fun start() {
        job?.cancel()
        results.clear()
        fixMessage = null
        running = true
        job = scope.launch {
            try {
                ConnectionTests.run(context, profileSource.currentProfile()) { results.add(it) }
            } finally {
                running = false
            }
        }
    }

    Column(modifier = Modifier.fillMaxWidth(), verticalArrangement = Arrangement.spacedBy(12.dp)) {
        Text(stringResource(R.string.connection_tests_title), style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.Bold)
        Text(stringResource(R.string.connection_tests_subtitle), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
        Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(12.dp)) {
            Button(onClick = ::start, enabled = !running) { Text(stringResource(R.string.connection_tests_run)) }
            if (running) CircularProgressIndicator(modifier = Modifier.size(20.dp), strokeWidth = 2.dp)
        }
        fixMessage?.let { Text(it, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.primary) }
        TestFeature.entries.forEach { feature ->
            val rows = results.filter { it.feature == feature }
            if (rows.isEmpty()) return@forEach
            Card(modifier = Modifier.fillMaxWidth()) {
                Column(modifier = Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(10.dp)) {
                    Text(stringResource(feature.label), style = MaterialTheme.typography.titleSmall, fontWeight = FontWeight.Medium)
                    rows.forEach { row ->
                        TestResultRow(row) { fix ->
                            when (fix) {
                                TestFix.OPEN_MODELS, TestFix.CONNECT -> onOpenModels()
                                TestFix.DOWNLOAD_NANO -> scope.launch {
                                    fixMessage = context.getString(R.string.connection_tests_fix_downloading)
                                    fixMessage = try {
                                        HybridRuntime.model(context).download { }
                                        context.getString(R.string.connection_tests_fix_downloaded)
                                    } catch (cancelled: CancellationException) {
                                        throw cancelled
                                    } catch (failure: Exception) {
                                        context.getString(R.string.connection_tests_fix_failed, failure.message ?: failure.javaClass.simpleName)
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun TestResultRow(row: TestResult, onFix: (TestFix) -> Unit) {
    val color = when (row.status) {
        TestStatus.OK -> Color(0xFF2E7D32)
        TestStatus.WARN -> Color(0xFFF9A825)
        TestStatus.FAIL -> Color(0xFFC62828)
        TestStatus.SKIPPED -> MaterialTheme.colorScheme.outline
    }
    val statusLabel = stringResource(when (row.status) {
        TestStatus.OK -> R.string.connection_tests_status_ok
        TestStatus.WARN -> R.string.connection_tests_status_warn
        TestStatus.FAIL -> R.string.connection_tests_status_fail
        TestStatus.SKIPPED -> R.string.connection_tests_status_skipped
    })
    Row(verticalAlignment = Alignment.Top, horizontalArrangement = Arrangement.spacedBy(10.dp)) {
        Box(modifier = Modifier.padding(top = 5.dp).size(10.dp).background(color, CircleShape))
        Column(modifier = Modifier.weight(1f)) {
            Text(row.target, style = MaterialTheme.typography.bodyMedium, fontWeight = FontWeight.Medium)
            Text("$statusLabel · ${row.detail}", style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            row.fix?.let { fix -> TextButton(onClick = { onFix(fix) }) { Text(stringResource(fix.label)) } }
        }
    }
}
