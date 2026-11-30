package io.kombify.speechkit.app.keyboard

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import io.kombify.speechkit.R
import io.kombify.speechkit.app.hybrid.HybridRuntime
import io.kombify.speechkit.app.hybrid.HybridTextSource
import io.kombify.speechkit.app.hybrid.formatLatency
import io.kombify.speechkit.app.hybrid.hybridErrorMessage
import io.kombify.speechkit.app.ui.theme.SpeechKitTheme
import io.kombify.speechkit.domain.ConnectionProfile
import io.kombify.speechkit.net.StoredConnectionSelection
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch

/** Foreground model execution and explicit preview; the editor is never an activity extra. */
class KeyboardTextActivity : ComponentActivity() {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
    private var job: Job? = null
    private var nonce = ""
    private var submitted = false
    private var result by mutableStateOf<String?>(null)
    private var source by mutableStateOf<HybridTextSource?>(null)
    private var modelName by mutableStateOf("")
    private var latencyMs by mutableLongStateOf(0L)
    private var usedFallback by mutableStateOf(false)
    private var errorMessage by mutableStateOf<String?>(null)

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        nonce = intent.getStringExtra(KeyboardTextActions.EXTRA_NONCE).orEmpty()
        val request = KeyboardTextActions.request(nonce) ?: run { finish(); return }
        setContent {
            SpeechKitTheme {
                Surface(shape = RoundedCornerShape(16.dp)) {
                    Column(Modifier.padding(20.dp).widthIn(max = 520.dp), verticalArrangement = Arrangement.spacedBy(12.dp)) {
                        Text(stringResource(R.string.keyboard_text_title), style = MaterialTheme.typography.titleMedium)
                        when {
                            errorMessage != null -> Text(
                                errorMessage.orEmpty(),
                                style = MaterialTheme.typography.bodyMedium,
                                color = MaterialTheme.colorScheme.error,
                            )
                            result == null -> {
                                LinearProgressIndicator(Modifier.fillMaxWidth())
                                Text(stringResource(R.string.keyboard_text_working), style = MaterialTheme.typography.bodyMedium)
                            }
                            else -> {
                                source?.let { src ->
                                    val sourceText = stringResource(when (src) {
                                        HybridTextSource.FIREBASE_DEVICE -> R.string.keyboard_text_source_device
                                        HybridTextSource.FIREBASE_CLOUD -> R.string.keyboard_text_source_firebase
                                        HybridTextSource.SPEECHKIT_ENDPOINT -> R.string.keyboard_text_source_endpoint
                                        HybridTextSource.GEMINI -> R.string.keyboard_text_source_gemini
                                    })
                                    val latency = formatLatency(latencyMs)
                                    val parts = buildList {
                                        add(sourceText)
                                        if (modelName.isNotBlank()) add(modelName)
                                        if (latency.isNotBlank()) add(latency)
                                        if (usedFallback) add(stringResource(R.string.hybrid_fallback))
                                    }
                                    Surface(
                                        color = MaterialTheme.colorScheme.secondaryContainer,
                                        shape = RoundedCornerShape(8.dp),
                                    ) {
                                        Text(
                                            text = parts.joinToString(" · "),
                                            style = MaterialTheme.typography.labelMedium,
                                            color = MaterialTheme.colorScheme.onSecondaryContainer,
                                            modifier = Modifier.padding(horizontal = 10.dp, vertical = 4.dp),
                                        )
                                    }
                                }
                                Text(
                                    result.orEmpty(),
                                    modifier = Modifier.heightIn(max = 320.dp).verticalScroll(rememberScrollState()),
                                    style = MaterialTheme.typography.bodyMedium,
                                )
                            }
                        }
                        Row(
                            modifier = Modifier.fillMaxWidth(),
                            horizontalArrangement = Arrangement.spacedBy(8.dp, androidx.compose.ui.Alignment.End),
                        ) {
                            val compactPadding = PaddingValues(horizontal = 12.dp, vertical = 8.dp)
                            TextButton(contentPadding = compactPadding, onClick = { finish() }) {
                                Text(stringResource(R.string.keyboard_text_cancel), maxLines = 1, softWrap = false)
                            }
                            if (errorMessage != null) {
                                OutlinedButton(contentPadding = compactPadding, onClick = {
                                    startActivity(
                                        android.content.Intent(this@KeyboardTextActivity, io.kombify.speechkit.app.ui.MainActivity::class.java)
                                            .putExtra(io.kombify.speechkit.app.ui.MainActivity.EXTRA_OPEN_CONNECTION, true)
                                            .addFlags(android.content.Intent.FLAG_ACTIVITY_NEW_TASK or android.content.Intent.FLAG_ACTIVITY_SINGLE_TOP),
                                    )
                                    finish()
                                }) {
                                    Text(stringResource(R.string.keyboard_text_open_settings), maxLines = 1, softWrap = false)
                                }
                            }
                            if (result != null && errorMessage == null) {
                                OutlinedButton(contentPadding = compactPadding, onClick = {
                                    val text = result ?: return@OutlinedButton
                                    (getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager)
                                        .setPrimaryClip(ClipData.newPlainText("SpeechKit", text))
                                }) { Text(stringResource(R.string.hybrid_copy), maxLines = 1, softWrap = false) }
                            }
                            Button(contentPadding = compactPadding, enabled = result != null && errorMessage == null, onClick = {
                                val text = result ?: return@Button
                                submitted = KeyboardTextActions.submit(nonce, text)
                                if (!submitted) errorMessage = getString(R.string.keyboard_text_changed) else finish()
                            }) { Text(stringResource(R.string.keyboard_text_insert), maxLines = 1, softWrap = false) }
                        }
                    }
                }
            }
        }
        val profile = request.profile
        val instruction = when (request.action) {
            KeyboardTextAction.SUMMARIZE -> "Summarize the following text. Return only the summary."
            KeyboardTextAction.REWRITE -> "Rewrite the following text clearly, preserving its meaning. Return only the rewritten text."
            KeyboardTextAction.CORRECT -> "Correct spelling and grammar in the following text, preserving its meaning. Return only the corrected text."
        }
        val task = scope.launch(start = CoroutineStart.LAZY) {
            try {
                check(StoredConnectionSelection(this@KeyboardTextActivity).revision() == request.revision) { "Connection changed" }
                val answer = HybridRuntime.generate(this@KeyboardTextActivity, profile,
                    "$instruction Keep the original language.\n\n${request.input}", firebaseCloud = profile is ConnectionProfile.Firebase,
                    policyOverride = request.policy)
                if (answer.value.text.isBlank() || StoredConnectionSelection(this@KeyboardTextActivity).revision() != request.revision) {
                    errorMessage = getString(R.string.keyboard_text_failed)
                } else {
                    result = answer.value.text
                    source = answer.value.source
                    modelName = answer.value.modelName
                    latencyMs = answer.value.latencyMs
                    usedFallback = answer.fallbackReason != null
                }
            } catch (cancelled: CancellationException) {
                throw cancelled
            } catch (failure: Exception) {
                timber.log.Timber.w(failure, "Keyboard text action failed")
                errorMessage = hybridErrorMessage(failure, R.string.keyboard_text_failed)
            }
        }
        task.invokeOnCompletion { cause ->
            if (cause is CancellationException) runOnUiThread {
                if (!isFinishing && !submitted && errorMessage == null) errorMessage = getString(R.string.keyboard_text_failed)
            }
        }
        job = task
        HybridRuntime.track(this, profile, task)
        task.start()
    }

    override fun onStop() {
        job?.cancel()
        if (!submitted) KeyboardTextActions.discard(nonce)
        super.onStop()
        if (!isFinishing) finish()
    }

    override fun onDestroy() {
        scope.cancel()
        super.onDestroy()
    }
}
