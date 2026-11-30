package io.kombify.speechkit.ime

import android.Manifest
import android.content.pm.PackageManager
import android.os.Build
import android.view.View
import android.view.inputmethod.EditorInfo
import android.view.inputmethod.InputMethodManager
import androidx.compose.material3.MaterialTheme
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.platform.ComposeView
import android.inputmethodservice.InputMethodService
import androidx.core.content.ContextCompat
import dagger.hilt.android.AndroidEntryPoint
import io.kombify.speechkit.audio.MicAudioCapture
import io.kombify.speechkit.audio.PcmStreamPlayer
import io.kombify.speechkit.ime.ui.VoiceAgentPanelUi
import io.kombify.speechkit.ime.ui.VoicePanelUi
import io.kombify.speechkit.domain.ConnectionProfileSource
import io.kombify.speechkit.net.DictationController
import io.kombify.speechkit.net.VoiceAgentAudio
import io.kombify.speechkit.net.voiceAgentDriver
import io.kombify.speechkit.net.VoiceAgentSessionDriver
import io.kombify.speechkit.net.VoiceRenewalProfileSource
import io.kombify.speechkit.stt.LANGUAGE_MULTI
import io.kombify.speechkit.stt.streaming.StreamingSttSession
import io.kombify.speechkit.ui.ServiceWindowOwner
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import javax.inject.Inject
import timber.log.Timber

/**
 * Voice-only IME (B-M2 Stage 1): a Compose panel in the IME window driving
 * [VoicePanelController] against the shared `:net` dictation pipeline. Works
 * "behind" any keyboard — the user hops over via the system IME switcher for
 * a dictation segment and hops back with the panel's keyboard key.
 */
@AndroidEntryPoint
class SpeechKitVoiceImeService : InputMethodService() {

    /**
     * Flavor-bound profile resolution (B-M2b): system on-device STT as the
     * zero-config default; the kombify flavor upgrades to a configured
     * speechkit-server automatically.
     */
    @Inject
    lateinit var profileSource: ConnectionProfileSource

    @Inject
    lateinit var voiceRenewalProfiles: VoiceRenewalProfileSource

    private lateinit var serviceScope: CoroutineScope
    private lateinit var controller: VoicePanelController
    private lateinit var agentController: ImeVoiceAgentController
    private val agentPlayer = PcmStreamPlayer(VoiceAgentAudio.SERVER_SAMPLE_RATE)
    private var windowOwner: ServiceWindowOwner? = null

    override fun onCreate() {
        super.onCreate()
        serviceScope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
        controller = VoicePanelController(
            scope = serviceScope,
            sessionFactory = ::openConfiguredSession,
            audioCapture = MicAudioCapture(),
            micPermission = object : MicPermissionGate {
                override fun isGranted(): Boolean = ContextCompat.checkSelfPermission(
                    this@SpeechKitVoiceImeService, Manifest.permission.RECORD_AUDIO,
                ) == PackageManager.PERMISSION_GRANTED

                override fun request() =
                    MicPermissionTrampolineActivity.launch(this@SpeechKitVoiceImeService)
            },
            initialLanguage = io.kombify.speechkit.net.StoredDictationLanguage.read(this),
        )
        agentController = ImeVoiceAgentController(
            scope = serviceScope,
            controllerFactory = {
                val profile = profileSource.currentProfile()
                voiceAgentDriver(
                    profile,
                    renewalProfile = { voiceRenewalProfiles.profileForRenewal(profile) },
                    renewalClaimNamespace = voiceRenewalProfiles.claimNamespace,
                    context = this@SpeechKitVoiceImeService,
                    target = io.kombify.speechkit.net.StoredVoiceAgentTarget(this@SpeechKitVoiceImeService).read(profile),
                    policyOverride = io.kombify.speechkit.net.StoredExecutionPolicy(this@SpeechKitVoiceImeService).read(profile),
                    localHandoff = {
                        val handoff = android.content.Intent().setClassName(this@SpeechKitVoiceImeService.packageName, "io.kombify.speechkit.app.hybrid.HybridActivity")
                            .addFlags(android.content.Intent.FLAG_ACTIVITY_NEW_TASK)
                        if (handoff.resolveActivity(this@SpeechKitVoiceImeService.packageManager) != null) this@SpeechKitVoiceImeService.startActivity(handoff)
                    },
                    recoverUnauthorized = { failed -> voiceRenewalProfiles.recoverUnauthorized(failed) },
                )
            },
            audioCapture = MicAudioCapture(),
            micPermission = object : MicPermissionGate {
                override fun isGranted(): Boolean = ContextCompat.checkSelfPermission(
                    this@SpeechKitVoiceImeService, Manifest.permission.RECORD_AUDIO,
                ) == PackageManager.PERMISSION_GRANTED

                override fun request() =
                    MicPermissionTrampolineActivity.launch(this@SpeechKitVoiceImeService)
            },
        )
        // Both controllers hear every answer; each ignores the ones it did not
        // ask for, so a grant resumes whichever mode the user was in.
        serviceScope.launch {
            MicPermissionEvents.results.collect { granted ->
                controller.onMicPermissionResult(granted)
                agentController.onMicPermissionResult(granted)
            }
        }
    }

    override fun onCreateInputView(): View {
        // Fresh owners per input view: the framework may recreate the view
        // (config changes), and a destroyed lifecycle cannot be restarted.
        if (windowOwner != null) {
            agentController.stop()
            agentPlayer.release()
            windowOwner?.onDestroy()
        }
        val owner = ServiceWindowOwner()
        windowOwner = owner
        // The owners must also sit on the IME window's decor view, not only on
        // the ComposeView. Compose resolves the recomposer from the window's
        // root, so with owners attached to the child alone it looked upward,
        // found nothing, and killed the process the first time the keyboard
        // was asked to appear:
        //   IllegalStateException: ViewTreeLifecycleOwner not found from
        //   android.widget.LinearLayout{... android:id/parentPanel}
        //   at InputMethodService.setInputView
        // Observed on an emulator; the build, lint and unit gates were all
        // green while the keyboard could not be shown at all.
        window?.window?.decorView?.let(owner::attachTo)
        return ComposeView(this).also { view ->
            owner.attachTo(view)
            view.setContent {
                MaterialTheme {
                    // Two surfaces, not one panel with a flag: dictation
                    // commits into the editor, the agent never touches it.
                    var agentMode by remember { mutableStateOf(false) }
                    var holding by remember { mutableStateOf(false) }

                    if (agentMode) {
                        val agentState by agentController.state.collectAsState()
                        // One collector for the whole agent session rather than
                        // an effect keyed on the newest frame: the queue is
                        // ordered and every frame has to be played, while an
                        // effect could only ever see the frames that survived
                        // to the next composition. play() moves itself off this
                        // dispatcher, which is the IME window's main thread.
                        LaunchedEffect(Unit) {
                            try {
                                agentController.consumeAudio(flush = agentPlayer::flush) { agentPlayer.play(it) }
                            } finally {
                                holding = false
                                agentPlayer.release()
                            }
                        }
                        VoiceAgentPanelUi(
                            state = agentState,
                            holding = holding,
                            onHoldChange = { hold ->
                                holding = hold
                                if (hold) {
                                    // Taking the turn is the barge-in: drop the
                                    // answer still queued and cut what the
                                    // speaker is already reading out, instead of
                                    // talking over it.
                                    agentController.discardPendingAudio()
                                    agentPlayer.flush()
                                    agentController.beginTurn()
                                } else {
                                    agentController.endTurn()
                                }
                            },
                            onEnd = {
                                holding = false
                                agentController.stop()
                                agentPlayer.release()
                                agentMode = false
                            },
                            onSwitchToDictation = {
                                holding = false
                                agentController.stop()
                                agentPlayer.release()
                                agentMode = false
                                controller.setLanguage(io.kombify.speechkit.net.StoredDictationLanguage.read(this@SpeechKitVoiceImeService))
                                controller.toggleMic()
                            },
                        )
                    } else {
                        val state by controller.state.collectAsState()
                        VoicePanelUi(
                            state = state,
                            onMicToggle = controller::toggleMic,
                            onRetry = controller::retry,
                            onSwitchKeyboard = ::switchBackToKeyboard,
                            onStartAgent = {
                                controller.cancelAndDiscard()
                                agentMode = true
                                agentController.start(autoGreet = true, autoListen = true)
                            },
                        )
                    }
                }
            }
        }
    }

    override fun onStartInputView(editorInfo: EditorInfo, restarting: Boolean) {
        super.onStartInputView(editorInfo, restarting)
        windowOwner?.onResume()
        val ic = currentInputConnection ?: return
        controller.setLanguage(io.kombify.speechkit.net.StoredDictationLanguage.read(this))
        controller.showPanel(ic, editorInfo)
        if (ContextCompat.checkSelfPermission(this, Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED) {
            controller.toggleMic()
        }
    }

    override fun onFinishInputView(finishingInput: Boolean) {
        controller.hidePanel()
        agentController.stop()
        agentPlayer.release()
        windowOwner?.onPause()
        super.onFinishInputView(finishingInput)
    }

    /** A voice panel has no use for the fullscreen extract editor. */
    override fun onEvaluateFullscreenMode(): Boolean = false

    override fun onDestroy() {
        controller.shutdown()
        agentController.stop()
        agentPlayer.release()
        windowOwner?.onDestroy()
        windowOwner = null
        serviceScope.cancel()
        super.onDestroy()
    }

    /**
     * Opens a dictation session on the flavor-resolved profile. Since B-M2b
     * there is always a usable profile — the system on-device recognizer is
     * the zero-config floor — so the former `not_configured` throw is gone.
     * The context enables the system tier; network tiers ignore it.
     */
    private suspend fun openConfiguredSession(options: io.kombify.speechkit.stt.streaming.DictationSegmentOptions): StreamingSttSession =
        DictationController(
            profile = profileSource.currentProfile(),
            context = applicationContext,
        ).openSession(options)

    private fun switchBackToKeyboard() {
        val switched = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
            switchToPreviousInputMethod()
        } else {
            @Suppress("DEPRECATION")
            (getSystemService(INPUT_METHOD_SERVICE) as InputMethodManager)
                .switchToLastInputMethod(window?.window?.attributes?.token)
        }
        if (!switched) {
            Timber.d("voice ime: no previous IME to switch back to")
            (getSystemService(INPUT_METHOD_SERVICE) as InputMethodManager)
                .showInputMethodPicker()
        }
    }

}
