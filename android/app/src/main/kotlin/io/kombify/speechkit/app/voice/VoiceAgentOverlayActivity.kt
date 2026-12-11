package io.kombify.speechkit.app.voice

import android.Manifest
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Bitmap
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.widget.Toast
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.animation.AnimatedContent
import androidx.compose.animation.core.tween
import androidx.compose.animation.fadeIn
import androidx.compose.animation.fadeOut
import androidx.compose.animation.togetherWith
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.Image
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.layout.windowInsetsPadding
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.safeDrawing
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.outlined.ScreenshotMonitor
import androidx.compose.material.icons.rounded.ArrowDownward
import androidx.compose.material.icons.rounded.AutoAwesome
import androidx.compose.material.icons.rounded.Close
import androidx.compose.material.icons.rounded.ContentCopy
import androidx.compose.material.icons.rounded.Mic
import androidx.compose.material.icons.rounded.Refresh
import androidx.compose.material.icons.rounded.Settings
import androidx.compose.material.icons.rounded.Share
import androidx.compose.material.icons.rounded.Stop
import androidx.compose.material3.Button
import androidx.compose.material3.FilledTonalButton
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.core.content.ContextCompat
import io.kombify.speechkit.BuildConfig
import io.kombify.speechkit.R
import io.kombify.speechkit.app.context.capture.ScreenCaptureActivity
import io.kombify.speechkit.app.hybrid.HybridRuntime
import io.kombify.speechkit.app.hybrid.HybridTextSource
import io.kombify.speechkit.app.hybrid.hybridErrorMessage
import io.kombify.speechkit.app.keyboard.DemoAudioBridge
import io.kombify.speechkit.app.ui.MainActivity
import io.kombify.speechkit.app.ui.theme.SpeechKitTheme
import io.kombify.speechkit.audio.PcmStreamPlayer
import io.kombify.speechkit.domain.ConnectionProfile
import io.kombify.speechkit.ime.ImeVoiceAgentController
import io.kombify.speechkit.ime.MicPermissionGate
import io.kombify.speechkit.ime.ui.toAuraState
import io.kombify.speechkit.net.StoredConnectionSelection
import io.kombify.speechkit.net.StoredVoiceAgentTarget
import io.kombify.speechkit.net.VoiceAgentAudio
import io.kombify.speechkit.net.VoiceAgentUiState
import io.kombify.speechkit.net.voiceAgentDriver
import io.kombify.speechkit.voiceui.OpalProfile
import io.kombify.speechkit.voiceui.VoiceAuraState
import io.kombify.speechkit.voiceui.VoiceOpal
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import timber.log.Timber
import java.util.Locale

/**
 * Floating Voice Agent overlay positioned over the upper area of the current app.
 *
 * Replaces embedding the Voice Agent dialog inside the bottom keyboard panel:
 * 1. During live conversation, shows a large centered Hero Orbit with a subtle,
 *    followable dialog stream and a one-tap "Screen" button to discuss whatever
 *    app is open underneath.
 * 2. When the user finishes the dialog, transitions in place to Post-Dialog
 *    Actions (Summarize, Insert into originating editor, Share, Copy, Screen,
 *    Continue talking).
 */
class VoiceAgentOverlayActivity : ComponentActivity() {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
    private val mainHandler = Handler(Looper.getMainLooper())

    private var nonce: String = ""
    private var session: VoiceAgentOverlayStore.Session? = null
    private var agentController: ImeVoiceAgentController? = null
    private val player = PcmStreamPlayer(VoiceAgentAudio.SERVER_SAMPLE_RATE)
    private var summarizeJob: Job? = null
    private var screenContextJob: Job? = null

    private var turns by mutableStateOf<List<VoiceDialogTurn>>(emptyList())
    private var screenBitmap by mutableStateOf<Bitmap?>(null)
    private var finished by mutableStateOf(false)
    private var summarizing by mutableStateOf(false)
    private var summaryText by mutableStateOf<String?>(null)
    private var summarySource by mutableStateOf<HybridTextSource?>(null)
    private var actionError by mutableStateOf<String?>(null)
    private var screenContextSent = false

    private val micPermissionLauncher = registerForActivityResult(
        ActivityResultContracts.RequestPermission(),
    ) { granted ->
        agentController?.onMicPermissionResult(granted)
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        nonce = intent.getStringExtra(VoiceAgentOverlayStore.EXTRA_NONCE).orEmpty()
        val current = VoiceAgentOverlayStore.session(nonce)
        if (current == null) {
            finish()
            return
        }
        session = current
        turns = current.turns.toList()
        screenBitmap = current.screenBitmap?.takeUnless { it.isRecycled }
        finished = current.finished
        summaryText = current.summaryText
        summarySource = current.summarySource

        val gate = object : MicPermissionGate {
            override fun isGranted(): Boolean = ContextCompat.checkSelfPermission(
                applicationContext,
                Manifest.permission.RECORD_AUDIO,
            ) == PackageManager.PERMISSION_GRANTED

            override fun request() {
                micPermissionLauncher.launch(Manifest.permission.RECORD_AUDIO)
            }
        }

        val controller = ImeVoiceAgentController(
            scope = scope,
            controllerFactory = {
                if (current.localVoiceAgentMode) {
                    LocalVoiceAgentSessionDriver(
                        context = applicationContext,
                        defaultLocale = Locale.getDefault(),
                        screenContextProvider = {
                            VoiceAgentOverlayStore.session(nonce)?.screenBitmap?.takeUnless { it.isRecycled }
                        },
                        initialHistory = VoiceAgentOverlayStore.historyPairs(nonce),
                    )
                } else {
                    voiceAgentDriver(
                        current.profile,
                        renewalProfile = { current.voiceRenewalProfiles.profileForRenewal(current.profile) },
                        renewalClaimNamespace = current.voiceRenewalProfiles.claimNamespace,
                        context = applicationContext,
                        policyOverride = current.policyOverride,
                        localReady = { false },
                        target = StoredVoiceAgentTarget(applicationContext).read(current.profile),
                        localHandoff = null,
                    )
                }
            },
            audioCapture = DemoAudioBridge.capture(applicationContext),
            micPermission = gate,
            onReadyGreeting = { text, locale ->
                ReadyGreetingSpeaker.speak(applicationContext, text, locale)
            },
            onCancelGreeting = {
                ReadyGreetingSpeaker.stop(applicationContext)
            },
            onTurnCommitted = { speaker, text ->
                turns = VoiceAgentOverlayStore.appendTurn(nonce, speaker, text)
            },
        )
        agentController = controller

        scope.launch {
            try {
                controller.consumeAudio(flush = player::flush) { frame ->
                    DemoAudioBridge.tee(applicationContext, frame)
                    player.play(frame)
                }
            } finally {
                player.release()
            }
        }

        val autoStart = intent.getBooleanExtra(VoiceAgentOverlayStore.EXTRA_AUTO_START, true)
        if (!finished && !current.needsAgentSetup && autoStart) {
            startVoiceSession(autoGreet = turns.isEmpty() && screenBitmap == null)
        }

        setContent {
            SpeechKitTheme {
                val agentState by controller.state.collectAsState()
                val inputLevel by controller.inputLevel.collectAsState()
                val outputLevel by controller.outputLevel.collectAsState()
                val effectiveState = if (current.needsAgentSetup) {
                    VoiceAgentUiState(errorCode = ImeVoiceAgentController.ERROR_NO_SERVER)
                } else {
                    agentState
                }

                // When a screen capture was attached in Cloud mode, once the live
                // session is ready, describe the screen once and pass it as context.
                LaunchedEffect(effectiveState.phase, screenBitmap, finished) {
                    val bmp = screenBitmap?.takeUnless { it.isRecycled } ?: return@LaunchedEffect
                    if (!finished && !current.localVoiceAgentMode && !screenContextSent &&
                        effectiveState.phase == VoiceAgentUiState.Phase.Listening
                    ) {
                        screenContextSent = true
                        injectCloudScreenContext(current, bmp)
                    }
                }

                VoiceAgentOverlayContent(
                    state = effectiveState,
                    inputLevel = inputLevel,
                    outputLevel = outputLevel,
                    localMode = current.localVoiceAgentMode,
                    canInsert = current.canInsertIntoEditor,
                    screenCaptureAvailable = BuildConfig.CONTEXT_ACTIONS_ENABLED && BuildConfig.HYBRID_ENABLED,
                    turns = turns,
                    screenBitmap = screenBitmap?.takeUnless { it.isRecycled },
                    finished = finished,
                    summarizing = summarizing,
                    summaryText = summaryText,
                    summarySource = summarySource,
                    actionError = actionError,
                    onOrbitTap = {
                        if (effectiveState.phase == VoiceAgentUiState.Phase.Speaking) {
                            controller.discardPendingAudio()
                            player.flush()
                            controller.beginTurn()
                        } else if (!controller.isLive && !current.needsAgentSetup) {
                            startVoiceSession(autoGreet = false)
                        } else {
                            controller.beginTurn()
                        }
                    },
                    onCaptureScreen = { launchScreenCapture() },
                    onClearScreen = {
                        VoiceAgentOverlayStore.clearScreen(nonce)
                        screenBitmap = null
                        screenContextSent = false
                    },
                    onFinishDialog = { enterPostDialogReview() },
                    onContinueDialog = { resumeLiveDialog() },
                    onSummarize = { summarizeDialog() },
                    onInsert = { insertIntoOriginEditor() },
                    onCopy = { copyDialogResult() },
                    onShare = { shareDialogResult() },
                    onOpenSettings = {
                        dismissOverlay()
                        startActivity(
                            Intent(this, MainActivity::class.java)
                                .putExtra(MainActivity.EXTRA_OPEN_CONNECTION, true)
                                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP),
                        )
                    },
                    onRetry = {
                        actionError = null
                        controller.stop()
                        if (!current.needsAgentSetup) {
                            startVoiceSession(autoGreet = turns.isEmpty())
                        }
                    },
                    onDismiss = { dismissOverlay() },
                )
            }
        }
    }

    private fun startVoiceSession(autoGreet: Boolean) {
        val current = session ?: return
        val controller = agentController ?: return
        finished = false
        current.finished = false
        actionError = null
        controller.start(
            provider = current.agentProvider,
            model = current.agentModel,
            autoGreet = autoGreet,
            autoListen = true,
        )
    }

    private fun enterPostDialogReview() {
        val current = session ?: return
        agentController?.stop()
        player.flush()
        finished = true
        current.finished = true
        actionError = null
    }

    private fun resumeLiveDialog() {
        val current = session ?: return
        if (current.needsAgentSetup) return
        finished = false
        current.finished = false
        actionError = null
        startVoiceSession(autoGreet = false)
    }

    private fun launchScreenCapture() {
        val current = session ?: return
        if (!BuildConfig.CONTEXT_ACTIONS_ENABLED || !BuildConfig.HYBRID_ENABLED) return
        val captureNonce = nonce
        val appCtx = applicationContext
        agentController?.stop()
        player.flush()
        VoiceAgentOverlayStore.setCaptureInFlight(captureNonce, true)
        finish()
        // Wait briefly for the translucent overlay window to detach so MediaProjection
        // captures the unobstructed underlying app cleanly.
        mainHandler.postDelayed({
            val accepted = ScreenCaptureActivity.request(appCtx) { result ->
                val bmp = result.getOrNull()
                if (bmp != null) {
                    VoiceAgentOverlayStore.attachScreen(captureNonce, bmp)
                } else {
                    VoiceAgentOverlayStore.setCaptureInFlight(captureNonce, false)
                    if (result.exceptionOrNull() !is CancellationException) {
                        Toast.makeText(appCtx, R.string.context_capture_unavailable, Toast.LENGTH_SHORT).show()
                    }
                }
                if (VoiceAgentOverlayStore.session(captureNonce) != null) {
                    runCatching {
                        appCtx.startActivity(
                            Intent(appCtx, VoiceAgentOverlayActivity::class.java)
                                .putExtra(VoiceAgentOverlayStore.EXTRA_NONCE, captureNonce)
                                .putExtra(VoiceAgentOverlayStore.EXTRA_AUTO_START, bmp != null || !current.finished)
                                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
                        )
                    }.onFailure { Timber.w(it, "Could not reopen Voice Agent overlay after screen capture") }
                }
            }
            if (!accepted) {
                VoiceAgentOverlayStore.setCaptureInFlight(captureNonce, false)
                Toast.makeText(appCtx, R.string.context_capture_unavailable, Toast.LENGTH_SHORT).show()
            }
        }, 220L)
    }

    private fun injectCloudScreenContext(current: VoiceAgentOverlayStore.Session, bitmap: Bitmap) {
        screenContextJob?.cancel()
        screenContextJob = scope.launch {
            val existingSummary = current.screenSummary
            val description = existingSummary ?: runCatching {
                val prompt = if (Locale.getDefault().language.equals("de", ignoreCase = true)) {
                    "Beschreibe knapp und sachlich, was auf diesem Bildschirm zu sehen ist, damit ein Sprachassistent Fragen dazu beantworten kann."
                } else {
                    "Briefly and factually describe what is visible on this screen so a voice assistant can answer questions about it."
                }
                HybridRuntime.generate(
                    context = applicationContext,
                    profile = current.profile,
                    prompt = prompt,
                    firebaseCloud = current.profile is ConnectionProfile.Firebase,
                    policyOverride = current.policyOverride,
                    image = bitmap,
                ).value.text.trim()
            }.getOrNull()?.takeIf { it.isNotBlank() }
            if (description != null) {
                current.screenSummary = description
                agentController?.sendText("[Screen context]\n$description")
            }
        }
    }

    private fun summarizeDialog() {
        val current = session ?: return
        if (summarizing) return
        val transcript = formattedTranscript()
        val bmp = screenBitmap?.takeUnless { it.isRecycled }
        if (transcript.isBlank() && bmp == null) {
            actionError = getString(R.string.voice_overlay_nothing_to_summarize)
            return
        }
        summarizing = true
        actionError = null
        summarizeJob?.cancel()
        summarizeJob = scope.launch {
            try {
                if (StoredConnectionSelection(applicationContext).revision() != current.revision) {
                    actionError = getString(R.string.keyboard_text_changed)
                    return@launch
                }
                val language = Locale.getDefault().displayLanguage
                val prompt = buildString {
                    appendLine("Summarize the following voice conversation clearly and concisely in $language.")
                    appendLine("Return only the summary without preamble.")
                    if (bmp != null) {
                        appendLine("Include key details from the attached screen capture if relevant.")
                    }
                    if (transcript.isNotBlank()) {
                        appendLine()
                        appendLine("<conversation>")
                        appendLine(transcript)
                        appendLine("</conversation>")
                    }
                }
                val answer = HybridRuntime.generate(
                    context = applicationContext,
                    profile = current.profile,
                    prompt = prompt,
                    firebaseCloud = current.profile is ConnectionProfile.Firebase,
                    policyOverride = current.policyOverride,
                    image = bmp,
                )
                val clean = answer.value.text.trim()
                if (clean.isBlank()) {
                    actionError = getString(R.string.keyboard_text_failed)
                } else {
                    summaryText = clean
                    summarySource = answer.value.source
                    current.summaryText = clean
                    current.summarySource = answer.value.source
                }
            } catch (cancelled: CancellationException) {
                throw cancelled
            } catch (failure: Exception) {
                Timber.w(failure, "Voice overlay summary failed")
                actionError = hybridErrorMessage(failure, R.string.keyboard_text_failed)
            } finally {
                summarizing = false
            }
        }
    }

    private fun primaryExportText(): String {
        summaryText?.takeIf { it.isNotBlank() }?.let { return it }
        turns.lastOrNull { it.speaker == VoiceAgentUiState.Speaker.AGENT }?.text
            ?.takeIf { it.isNotBlank() }
            ?.let { return it }
        return formattedTranscript()
    }

    private fun formattedTranscript(): String = VoiceAgentOverlayStore.formatDialogTranscript(
        turns = turns,
        userLabel = getString(R.string.voice_overlay_speaker_you),
        agentLabel = getString(R.string.voice_overlay_speaker_agent),
    )

    private fun insertIntoOriginEditor() {
        val payload = primaryExportText().trim()
        if (payload.isEmpty()) {
            Toast.makeText(this, R.string.voice_overlay_nothing_to_share, Toast.LENGTH_SHORT).show()
            return
        }
        val queued = VoiceAgentOverlayStore.submitInsert(nonce, payload)
        if (!queued) {
            copyDialogResult()
            return
        }
        dismissOverlay()
    }

    private fun copyDialogResult() {
        val payload = primaryExportText().trim()
        if (payload.isEmpty()) {
            Toast.makeText(this, R.string.voice_overlay_nothing_to_share, Toast.LENGTH_SHORT).show()
            return
        }
        val clipboard = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
        clipboard.setPrimaryClip(ClipData.newPlainText("SpeechKit", payload))
        Toast.makeText(this, R.string.voice_overlay_copied, Toast.LENGTH_SHORT).show()
    }

    private fun shareDialogResult() {
        val payload = (summaryText?.takeIf { it.isNotBlank() } ?: formattedTranscript()).trim()
        if (payload.isEmpty()) {
            Toast.makeText(this, R.string.voice_overlay_nothing_to_share, Toast.LENGTH_SHORT).show()
            return
        }
        val shareIntent = Intent(Intent.ACTION_SEND).apply {
            type = "text/plain"
            putExtra(Intent.EXTRA_TEXT, payload)
        }
        runCatching {
            startActivity(Intent.createChooser(shareIntent, getString(R.string.voice_overlay_action_share)))
        }.onFailure {
            Timber.w(it, "Could not launch share sheet")
            copyDialogResult()
        }
    }

    private fun dismissOverlay() {
        summarizeJob?.cancel()
        screenContextJob?.cancel()
        agentController?.stop()
        player.release()
        VoiceAgentOverlayStore.discard(nonce)
        finish()
    }

    override fun onDestroy() {
        summarizeJob?.cancel()
        screenContextJob?.cancel()
        agentController?.stop()
        player.release()
        scope.cancel()
        if (isFinishing) {
            VoiceAgentOverlayStore.discard(nonce)
        }
        super.onDestroy()
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun VoiceAgentOverlayContent(
    state: VoiceAgentUiState,
    inputLevel: Float,
    outputLevel: Float,
    localMode: Boolean,
    canInsert: Boolean,
    screenCaptureAvailable: Boolean,
    turns: List<VoiceDialogTurn>,
    screenBitmap: Bitmap?,
    finished: Boolean,
    summarizing: Boolean,
    summaryText: String?,
    summarySource: HybridTextSource?,
    actionError: String?,
    onOrbitTap: () -> Unit,
    onCaptureScreen: () -> Unit,
    onClearScreen: () -> Unit,
    onFinishDialog: () -> Unit,
    onContinueDialog: () -> Unit,
    onSummarize: () -> Unit,
    onInsert: () -> Unit,
    onCopy: () -> Unit,
    onShare: () -> Unit,
    onOpenSettings: () -> Unit,
    onRetry: () -> Unit,
    onDismiss: () -> Unit,
) {
    val needsSetup = state.errorCode == ImeVoiceAgentController.ERROR_NO_SERVER
    val hasFatalError = !needsSetup && state.error != null && turns.isEmpty() && !state.isLive

    Box(
        modifier = Modifier
            .fillMaxSize()
            .windowInsetsPadding(WindowInsets.safeDrawing)
            .clickable(
                interactionSource = remember { MutableInteractionSource() },
                indication = null,
                onClick = {
                    // Tapping outside dismisses once finished or on setup/error; during
                    // an active voice turn, leave the conversation undisturbed.
                    if (finished || needsSetup || hasFatalError) onDismiss()
                },
            ),
        contentAlignment = Alignment.TopCenter,
    ) {
        Surface(
            modifier = Modifier
                .padding(horizontal = 14.dp, vertical = 10.dp)
                .fillMaxWidth()
                .widthIn(max = 520.dp)
                .clickable(
                    interactionSource = remember { MutableInteractionSource() },
                    indication = null,
                    onClick = {},
                ),
            shape = RoundedCornerShape(28.dp),
            color = MaterialTheme.colorScheme.surface,
            tonalElevation = 2.dp,
            shadowElevation = 14.dp,
            border = BorderStroke(1.dp, MaterialTheme.colorScheme.outlineVariant.copy(alpha = 0.6f)),
        ) {
            AnimatedContent(
                targetState = when {
                    needsSetup -> OverlayStage.RECOVERY
                    finished -> OverlayStage.POST_DIALOG
                    hasFatalError -> OverlayStage.RECOVERY
                    else -> OverlayStage.LIVE
                },
                transitionSpec = { fadeIn(tween(220)) togetherWith fadeOut(tween(160)) },
                label = "voice_overlay_stage",
            ) { stage ->
                when (stage) {
                    OverlayStage.RECOVERY -> OverlayRecoveryBody(
                        needsSetup = needsSetup,
                        // A passing outage (also an authorization renewed in the background) shows the
                        // generic text, never the server's sentence about signing in again.
                        errorText = state.error.takeUnless {
                            state.errorClass == io.kombify.speechkit.net.VoiceErrorClass.OUTAGE
                        },
                        onOpenSettings = onOpenSettings,
                        onRetry = onRetry,
                        onDismiss = onDismiss,
                    )
                    OverlayStage.LIVE -> OverlayLiveBody(
                        state = state,
                        inputLevel = inputLevel,
                        outputLevel = outputLevel,
                        localMode = localMode,
                        screenCaptureAvailable = screenCaptureAvailable,
                        turns = turns,
                        screenBitmap = screenBitmap,
                        onOrbitTap = onOrbitTap,
                        onCaptureScreen = onCaptureScreen,
                        onClearScreen = onClearScreen,
                        onFinishDialog = onFinishDialog,
                        onDismiss = onDismiss,
                    )
                    OverlayStage.POST_DIALOG -> OverlayPostDialogBody(
                        localMode = localMode,
                        canInsert = canInsert,
                        screenCaptureAvailable = screenCaptureAvailable,
                        turns = turns,
                        screenBitmap = screenBitmap,
                        summarizing = summarizing,
                        summaryText = summaryText,
                        summarySource = summarySource,
                        actionError = actionError,
                        onCaptureScreen = onCaptureScreen,
                        onClearScreen = onClearScreen,
                        onContinueDialog = onContinueDialog,
                        onSummarize = onSummarize,
                        onInsert = onInsert,
                        onCopy = onCopy,
                        onShare = onShare,
                        onDismiss = onDismiss,
                    )
                }
            }
        }
    }
}

private enum class OverlayStage { LIVE, POST_DIALOG, RECOVERY }

@Composable
private fun OverlayLiveBody(
    state: VoiceAgentUiState,
    inputLevel: Float,
    outputLevel: Float,
    localMode: Boolean,
    screenCaptureAvailable: Boolean,
    turns: List<VoiceDialogTurn>,
    screenBitmap: Bitmap?,
    onOrbitTap: () -> Unit,
    onCaptureScreen: () -> Unit,
    onClearScreen: () -> Unit,
    onFinishDialog: () -> Unit,
    onDismiss: () -> Unit,
) {
    val listState = rememberLazyListState()
    val liveCaption = remember(state.userText, state.agentText, state.latestSpeaker) {
        when (state.latestSpeaker) {
            VoiceAgentUiState.Speaker.USER -> state.userText.trim()
            VoiceAgentUiState.Speaker.AGENT -> state.agentText.trim()
            null -> state.agentText.ifBlank { state.userText }.trim()
        }
    }
    val showInterim = liveCaption.isNotEmpty() && turns.lastOrNull()?.text != liveCaption

    LaunchedEffect(turns.size, liveCaption) {
        val count = turns.size + if (showInterim) 1 else 0
        if (count > 0) {
            listState.animateScrollToItem(count - 1)
        }
    }

    Column(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 16.dp, vertical = 14.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        // Minimal top chrome: mode badge on left, Screen / Finish / Close on right.
        Row(
            modifier = Modifier.fillMaxWidth(),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.SpaceBetween,
        ) {
            ModePill(localMode = localMode)
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(4.dp),
            ) {
                if (screenCaptureAvailable) {
                    ScreenTriggerChip(
                        attached = screenBitmap != null,
                        onClick = onCaptureScreen,
                    )
                }
                Surface(
                    onClick = onFinishDialog,
                    shape = RoundedCornerShape(999.dp),
                    color = MaterialTheme.colorScheme.secondaryContainer.copy(alpha = 0.72f),
                ) {
                    Row(
                        modifier = Modifier.padding(horizontal = 10.dp, vertical = 6.dp),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(4.dp),
                    ) {
                        Icon(
                            imageVector = Icons.Rounded.Stop,
                            contentDescription = stringResource(R.string.voice_overlay_action_finish),
                            modifier = Modifier.size(15.dp),
                            tint = MaterialTheme.colorScheme.onSecondaryContainer,
                        )
                        Text(
                            text = stringResource(R.string.voice_overlay_action_finish),
                            style = MaterialTheme.typography.labelMedium,
                            color = MaterialTheme.colorScheme.onSecondaryContainer,
                            maxLines = 1,
                        )
                    }
                }
                IconButton(onClick = onDismiss, modifier = Modifier.size(34.dp)) {
                    Icon(
                        imageVector = Icons.Rounded.Close,
                        contentDescription = stringResource(R.string.voice_overlay_action_close),
                        modifier = Modifier.size(18.dp),
                        tint = MaterialTheme.colorScheme.onSurface.copy(alpha = 0.55f),
                    )
                }
            }
        }

        if (screenBitmap != null) {
            Spacer(Modifier.height(8.dp))
            AttachedScreenPill(bitmap = screenBitmap, onClear = onClearScreen)
        }

        Spacer(Modifier.height(6.dp))

        // Large centered Hero Orbit — hands-free primary visual feedback, no equalizer bars.
        Box(
            modifier = Modifier
                .clip(CircleShape)
                .clickable(role = Role.Button, onClick = onOrbitTap)
                .padding(4.dp),
            contentAlignment = Alignment.Center,
        ) {
            VoiceOpal(
                state = state.phase.toAuraState(),
                inputLevel = inputLevel,
                outputLevel = outputLevel,
                sizeDp = 168,
                profile = OpalProfile.ORIGINAL,
            )
        }

        Spacer(Modifier.height(6.dp))

        // Followable conversation stream right inside the upper popup.
        if (turns.isEmpty() && !showInterim) {
            Text(
                text = overlayPhaseHint(state.phase),
                style = MaterialTheme.typography.bodyMedium,
                color = MaterialTheme.colorScheme.onSurface.copy(alpha = 0.52f),
                textAlign = TextAlign.Center,
                maxLines = 2,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.padding(horizontal = 12.dp, vertical = 4.dp),
            )
        } else {
            LazyColumn(
                state = listState,
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(max = 152.dp),
                verticalArrangement = Arrangement.spacedBy(6.dp),
                contentPadding = PaddingValues(vertical = 4.dp),
            ) {
                items(turns, key = { it.id }) { turn ->
                    DialogTurnRow(turn = turn)
                }
                if (showInterim) {
                    item(key = "live_interim") {
                        val speaker = state.latestSpeaker ?: VoiceAgentUiState.Speaker.AGENT
                        InterimTurnRow(speaker = speaker, text = liveCaption)
                    }
                }
            }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun OverlayPostDialogBody(
    localMode: Boolean,
    canInsert: Boolean,
    screenCaptureAvailable: Boolean,
    turns: List<VoiceDialogTurn>,
    screenBitmap: Bitmap?,
    summarizing: Boolean,
    summaryText: String?,
    summarySource: HybridTextSource?,
    actionError: String?,
    onCaptureScreen: () -> Unit,
    onClearScreen: () -> Unit,
    onContinueDialog: () -> Unit,
    onSummarize: () -> Unit,
    onInsert: () -> Unit,
    onCopy: () -> Unit,
    onShare: () -> Unit,
    onDismiss: () -> Unit,
) {
    val hasExportable = !summaryText.isNullOrBlank() || turns.isNotEmpty()
    val listState = rememberLazyListState()

    Column(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 16.dp, vertical = 14.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp),
    ) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.SpaceBetween,
        ) {
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                VoiceOpal(
                    state = VoiceAuraState.SETTLING,
                    sizeDp = 34,
                    profile = OpalProfile.SMALL,
                )
                Column {
                    Text(
                        text = stringResource(R.string.voice_overlay_finished_title),
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.SemiBold,
                        color = MaterialTheme.colorScheme.onSurface,
                    )
                    ModePill(localMode = localMode, compact = true)
                }
            }
            IconButton(onClick = onDismiss, modifier = Modifier.size(36.dp)) {
                Icon(
                    imageVector = Icons.Rounded.Close,
                    contentDescription = stringResource(R.string.voice_overlay_action_close),
                    tint = MaterialTheme.colorScheme.onSurface.copy(alpha = 0.6f),
                )
            }
        }

        if (screenBitmap != null) {
            AttachedScreenPill(bitmap = screenBitmap, onClear = onClearScreen)
        }

        if (summarizing) {
            LinearProgressIndicator(modifier = Modifier.fillMaxWidth())
        }

        if (!summaryText.isNullOrBlank()) {
            Surface(
                modifier = Modifier.fillMaxWidth(),
                shape = RoundedCornerShape(16.dp),
                color = MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.55f),
            ) {
                Column(
                    modifier = Modifier.padding(12.dp),
                    verticalArrangement = Arrangement.spacedBy(4.dp),
                ) {
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        horizontalArrangement = Arrangement.SpaceBetween,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            text = stringResource(R.string.voice_overlay_summary_label),
                            style = MaterialTheme.typography.labelMedium,
                            fontWeight = FontWeight.SemiBold,
                            color = MaterialTheme.colorScheme.onPrimaryContainer,
                        )
                        summarySource?.let { src ->
                            Text(
                                text = stringResource(
                                    when (src) {
                                        HybridTextSource.FIREBASE_DEVICE -> R.string.keyboard_text_source_device
                                        HybridTextSource.FIREBASE_CLOUD -> R.string.keyboard_text_source_firebase
                                        HybridTextSource.SPEECHKIT_ENDPOINT -> R.string.keyboard_text_source_endpoint
                                        HybridTextSource.GEMINI -> R.string.keyboard_text_source_gemini
                                    },
                                ),
                                style = MaterialTheme.typography.labelSmall,
                                color = MaterialTheme.colorScheme.onPrimaryContainer.copy(alpha = 0.72f),
                            )
                        }
                    }
                    Text(
                        text = summaryText,
                        style = MaterialTheme.typography.bodyMedium,
                        color = MaterialTheme.colorScheme.onPrimaryContainer,
                    )
                }
            }
        }

        if (turns.isNotEmpty()) {
            LazyColumn(
                state = listState,
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(max = 196.dp),
                verticalArrangement = Arrangement.spacedBy(6.dp),
            ) {
                items(turns, key = { it.id }) { turn ->
                    DialogTurnRow(turn = turn)
                }
            }
        } else if (summaryText.isNullOrBlank()) {
            Text(
                text = stringResource(R.string.voice_overlay_empty_dialog_hint),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }

        actionError?.let { msg ->
            Text(
                text = msg,
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.error,
            )
        }

        HorizontalDivider(color = MaterialTheme.colorScheme.outlineVariant.copy(alpha = 0.5f))

        // Post-dialog action buttons: Insert, Summarize, Share, Copy, Talk about Screen, Continue.
        val compactPadding = PaddingValues(horizontal = 12.dp, vertical = 8.dp)
        FlowRow(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.spacedBy(8.dp),
            verticalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            if (canInsert && hasExportable) {
                Button(
                    onClick = onInsert,
                    contentPadding = compactPadding,
                ) {
                    Icon(Icons.Rounded.ArrowDownward, contentDescription = null, modifier = Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.keyboard_text_insert), maxLines = 1)
                }
            }
            if (hasExportable || screenBitmap != null) {
                FilledTonalButton(
                    onClick = onSummarize,
                    enabled = !summarizing,
                    contentPadding = compactPadding,
                ) {
                    Icon(Icons.Rounded.AutoAwesome, contentDescription = null, modifier = Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.voice_overlay_action_summarize), maxLines = 1)
                }
            }
            if (hasExportable) {
                FilledTonalButton(
                    onClick = onShare,
                    contentPadding = compactPadding,
                ) {
                    Icon(Icons.Rounded.Share, contentDescription = null, modifier = Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.voice_overlay_action_share), maxLines = 1)
                }
                OutlinedButton(
                    onClick = onCopy,
                    contentPadding = compactPadding,
                ) {
                    Icon(Icons.Rounded.ContentCopy, contentDescription = null, modifier = Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.hybrid_copy), maxLines = 1)
                }
            }
            if (screenCaptureAvailable) {
                OutlinedButton(
                    onClick = onCaptureScreen,
                    contentPadding = compactPadding,
                ) {
                    Icon(Icons.Outlined.ScreenshotMonitor, contentDescription = null, modifier = Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.voice_overlay_action_screen), maxLines = 1)
                }
            }
            OutlinedButton(
                onClick = onContinueDialog,
                contentPadding = compactPadding,
            ) {
                Icon(Icons.Rounded.Mic, contentDescription = null, modifier = Modifier.size(16.dp))
                Spacer(Modifier.width(6.dp))
                Text(stringResource(R.string.voice_overlay_action_continue), maxLines = 1)
            }
        }
    }
}

@Composable
private fun OverlayRecoveryBody(
    needsSetup: Boolean,
    errorText: String?,
    onOpenSettings: () -> Unit,
    onRetry: () -> Unit,
    onDismiss: () -> Unit,
) {
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .padding(20.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.End,
        ) {
            IconButton(onClick = onDismiss, modifier = Modifier.size(32.dp)) {
                Icon(
                    imageVector = Icons.Rounded.Close,
                    contentDescription = stringResource(R.string.voice_overlay_action_close),
                )
            }
        }
        VoiceOpal(
            state = if (needsSetup) VoiceAuraState.INACTIVE else VoiceAuraState.ERROR,
            sizeDp = 72,
            profile = OpalProfile.SMALL,
        )
        Text(
            text = if (needsSetup) {
                stringResource(R.string.voice_overlay_setup_needed)
            } else {
                errorText?.takeIf { it.isNotBlank() } ?: stringResource(R.string.voice_overlay_failed)
            },
            style = MaterialTheme.typography.bodyMedium,
            color = MaterialTheme.colorScheme.onSurface,
            textAlign = TextAlign.Center,
        )
        Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            if (needsSetup) {
                Button(onClick = onOpenSettings) {
                    Icon(Icons.Rounded.Settings, contentDescription = null, modifier = Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.keyboard_text_open_settings))
                }
            } else {
                FilledTonalButton(onClick = onRetry) {
                    Icon(Icons.Rounded.Refresh, contentDescription = null, modifier = Modifier.size(16.dp))
                    Spacer(Modifier.width(6.dp))
                    Text(stringResource(R.string.voice_overlay_action_retry))
                }
            }
        }
    }
}

@Composable
private fun ModePill(localMode: Boolean, compact: Boolean = false) {
    val dotColor = if (localMode) Color(0xFF2E9E6B) else MaterialTheme.colorScheme.primary
    val label = stringResource(
        if (localMode) R.string.strip_hold_local_mode else R.string.strip_hold_cloud_mode,
    )
    Row(
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(6.dp),
    ) {
        Box(
            modifier = Modifier
                .size(if (compact) 6.dp else 8.dp)
                .clip(CircleShape)
                .background(dotColor),
        )
        Text(
            text = label,
            style = if (compact) MaterialTheme.typography.labelSmall else MaterialTheme.typography.labelMedium,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
            maxLines = 1,
        )
    }
}

@Composable
private fun ScreenTriggerChip(attached: Boolean, onClick: () -> Unit) {
    Surface(
        onClick = onClick,
        shape = RoundedCornerShape(999.dp),
        color = if (attached) {
            MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.85f)
        } else {
            MaterialTheme.colorScheme.surfaceVariant.copy(alpha = 0.72f)
        },
    ) {
        Row(
            modifier = Modifier.padding(horizontal = 10.dp, vertical = 6.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(4.dp),
        ) {
            Icon(
                imageVector = Icons.Outlined.ScreenshotMonitor,
                contentDescription = stringResource(R.string.voice_overlay_action_screen),
                modifier = Modifier.size(15.dp),
                tint = if (attached) MaterialTheme.colorScheme.onPrimaryContainer else MaterialTheme.colorScheme.onSurfaceVariant,
            )
            Text(
                text = stringResource(R.string.voice_overlay_action_screen),
                style = MaterialTheme.typography.labelMedium,
                color = if (attached) MaterialTheme.colorScheme.onPrimaryContainer else MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 1,
            )
        }
    }
}

@Composable
private fun AttachedScreenPill(bitmap: Bitmap, onClear: () -> Unit) {
    Surface(
        modifier = Modifier.fillMaxWidth(),
        shape = RoundedCornerShape(14.dp),
        color = MaterialTheme.colorScheme.secondaryContainer.copy(alpha = 0.55f),
    ) {
        Row(
            modifier = Modifier.padding(horizontal = 10.dp, vertical = 6.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(10.dp),
        ) {
            Image(
                bitmap = bitmap.asImageBitmap(),
                contentDescription = stringResource(R.string.voice_overlay_screen_attached),
                contentScale = ContentScale.Crop,
                modifier = Modifier
                    .size(width = 34.dp, height = 44.dp)
                    .clip(RoundedCornerShape(8.dp)),
            )
            Text(
                text = stringResource(R.string.voice_overlay_screen_attached),
                style = MaterialTheme.typography.labelMedium,
                color = MaterialTheme.colorScheme.onSecondaryContainer,
                modifier = Modifier.weight(1f),
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            IconButton(onClick = onClear, modifier = Modifier.size(28.dp)) {
                Icon(
                    imageVector = Icons.Rounded.Close,
                    contentDescription = stringResource(R.string.voice_overlay_action_close),
                    modifier = Modifier.size(16.dp),
                    tint = MaterialTheme.colorScheme.onSecondaryContainer.copy(alpha = 0.7f),
                )
            }
        }
    }
}

@Composable
private fun DialogTurnRow(turn: VoiceDialogTurn) {
    val isUser = turn.speaker == VoiceAgentUiState.Speaker.USER
    Row(
        modifier = Modifier.fillMaxWidth(),
        horizontalArrangement = if (isUser) Arrangement.End else Arrangement.Start,
    ) {
        Surface(
            modifier = Modifier.widthIn(max = 360.dp),
            shape = RoundedCornerShape(16.dp),
            color = if (isUser) {
                MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.65f)
            } else {
                MaterialTheme.colorScheme.surfaceVariant.copy(alpha = 0.55f)
            },
        ) {
            Text(
                text = turn.text,
                style = MaterialTheme.typography.bodySmall,
                color = if (isUser) {
                    MaterialTheme.colorScheme.onPrimaryContainer
                } else {
                    MaterialTheme.colorScheme.onSurface
                },
                modifier = Modifier.padding(horizontal = 12.dp, vertical = 8.dp),
            )
        }
    }
}

@Composable
private fun InterimTurnRow(speaker: VoiceAgentUiState.Speaker, text: String) {
    val isUser = speaker == VoiceAgentUiState.Speaker.USER
    Row(
        modifier = Modifier.fillMaxWidth(),
        horizontalArrangement = if (isUser) Arrangement.End else Arrangement.Start,
    ) {
        Text(
            text = text,
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurface.copy(alpha = 0.58f),
            textAlign = if (isUser) TextAlign.End else TextAlign.Start,
            modifier = Modifier.padding(horizontal = 8.dp, vertical = 4.dp),
        )
    }
}

@Composable
private fun overlayPhaseHint(phase: VoiceAgentUiState.Phase): String = when (phase) {
    VoiceAgentUiState.Phase.Connecting -> stringResource(R.string.voice_overlay_state_connecting)
    VoiceAgentUiState.Phase.Listening -> stringResource(R.string.voice_overlay_state_listening)
    VoiceAgentUiState.Phase.Processing -> stringResource(R.string.voice_overlay_state_thinking)
    VoiceAgentUiState.Phase.Speaking -> stringResource(R.string.voice_overlay_state_speaking)
    VoiceAgentUiState.Phase.Inactive, VoiceAgentUiState.Phase.Ended -> stringResource(R.string.voice_overlay_state_ready)
}
