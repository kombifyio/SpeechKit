package io.kombify.speechkit.app.keyboard

import android.Manifest
import android.app.Application
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.drawable.Drawable
import android.inputmethodservice.InputMethodService
import android.os.SystemClock
import android.view.inputmethod.EditorInfo
import android.view.inputmethod.ExtractedTextRequest
import android.view.View
import android.view.inputmethod.InputConnection
import android.widget.FrameLayout
import android.widget.Toast
import androidx.compose.material3.MaterialTheme
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.runtime.SideEffect
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.platform.ComposeView
import androidx.compose.ui.Modifier
import io.kombify.speechkit.BuildConfig
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.luminance
import helium314.keyboard.latin.common.ColorType
import helium314.keyboard.latin.settings.Settings
import androidx.core.content.ContextCompat
import helium314.keyboard.latin.R
import helium314.keyboard.latin.SpeechKitVoiceBridge
import helium314.keyboard.settings.SettingsActivity
import io.kombify.speechkit.app.companion.CoinstallTurnClient
import io.kombify.speechkit.app.companion.CoinstallTurnResult
import io.kombify.speechkit.app.companion.CompanionProvisioner
import io.kombify.speechkit.app.hybrid.HybridActivity
import io.kombify.speechkit.app.hybrid.HybridRuntime
import io.kombify.speechkit.app.ui.MainActivity
import io.kombify.speechkit.audio.PcmStreamPlayer
import io.kombify.speechkit.ime.ImeVoiceAgentController
import io.kombify.speechkit.ime.MicPermissionEvents
import io.kombify.speechkit.ime.MicPermissionGate
import io.kombify.speechkit.ime.MicPermissionTrampolineActivity
import io.kombify.speechkit.ime.VoicePanelController
import io.kombify.speechkit.ime.host.isDictationBlocked
import io.kombify.speechkit.ime.ui.VoiceAgentPanelUi
import io.kombify.speechkit.ime.ui.VoiceAgentOpalPanel
import io.kombify.speechkit.ime.ui.VoiceDictationOpalPanel
import io.kombify.speechkit.ime.ui.VoicePanelUi
import io.kombify.speechkit.domain.ConnectionProfile
import io.kombify.speechkit.domain.ExecutionMode
import io.kombify.speechkit.domain.forInvocation
import io.kombify.speechkit.domain.ConnectionProfileSource
import io.kombify.speechkit.net.DictationController
import io.kombify.speechkit.net.OnDeviceEngine
import io.kombify.speechkit.net.VoiceAgentAudio
import io.kombify.speechkit.net.voiceAgentDriver
import io.kombify.speechkit.net.VoiceAgentSessionDriver
import io.kombify.speechkit.net.VoiceAgentUiState
import io.kombify.speechkit.net.VoiceRenewalProfileSource
import io.kombify.speechkit.stt.streaming.StreamingSttSession
import io.kombify.speechkit.ui.ServiceWindowOwner
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import java.lang.ref.WeakReference
import timber.log.Timber

@Composable
private fun KeyboardPanelTheme(compact: Boolean = false, content: @Composable () -> Unit) {
    val colors = Settings.getValues().mColors
    val mainBg = Color(colors.get(ColorType.MAIN_BACKGROUND))
    val stripBg = Color(colors.get(ColorType.STRIP_BACKGROUND))
    val surfaceColor = if (compact) stripBg else mainBg
    val isDark = surfaceColor.luminance() < 0.5f
    val foreground = Color(colors.get(if (compact) ColorType.TOOL_BAR_KEY else ColorType.KEY_TEXT))
    val keyBg = Color(colors.get(ColorType.KEY_BACKGROUND))
    val functionalBg = Color(colors.get(ColorType.FUNCTIONAL_KEY_BACKGROUND))
    val accent = Color(colors.get(ColorType.ACTION_KEY_BACKGROUND))
    val onAccent = if (accent.luminance() < 0.5f) Color.White else Color(0xFF111318)
    val tileSurface = if (keyBg.alpha < 0.1f) {
        if (isDark) Color.White.copy(alpha = 0.08f) else Color.Black.copy(alpha = 0.06f)
    } else keyBg
    val secondaryTile = if (functionalBg.alpha < 0.1f) tileSurface else functionalBg
    val scheme = if (isDark) darkColorScheme() else lightColorScheme()
    MaterialTheme(colorScheme = scheme.copy(
        surface = surfaceColor,
        background = surfaceColor,
        onSurface = foreground,
        onBackground = foreground,
        onSurfaceVariant = foreground.copy(alpha = 0.78f),
        surfaceVariant = tileSurface,
        surfaceContainerHigh = tileSurface,
        surfaceContainerHighest = secondaryTile,
        primary = accent,
        onPrimary = onAccent,
        primaryContainer = accent.copy(alpha = if (isDark) 0.28f else 0.18f),
        onPrimaryContainer = foreground,
        secondaryContainer = secondaryTile,
        onSecondaryContainer = foreground,
        outline = foreground.copy(alpha = 0.22f),
        outlineVariant = foreground.copy(alpha = 0.12f),
    ), content = content)
}

/**
 * Answers the keyboard's voice key in place, and hosts SpeechKit's own action
 * row above the keys.
 *
 * Upstream HeliBoard hands the voice key to another input method, which takes
 * the user out of the keyboard entirely. This swaps the keyboard's input view
 * for SpeechKit's dictation panel instead, so the text lands in the same
 * editor and the keyboard comes back when dictation ends.
 *
 * ## Why this lives in `:app` and not in `:ime`
 *
 * It is the only class that imports both sides. `:ime` is Apache-2.0 and is
 * consumed by Companion; the moment it referenced [SpeechKitVoiceBridge] it
 * would become a GPL-derived work and stop being usable there. `:app` is
 * already GPL-3.0 as a whole because it links the keyboard, so the adapter
 * costs nothing extra here.
 *
 * ## Where the panel is mounted
 *
 * Inside the keyboard's own input view, in the container the fork's
 * `input_view.xml` provides. Dictation retains the invisible keyboard frame;
 * Opal occupies the existing shortcut slot, or hides the expanded
 * frame's pixels and accessibility descendants while preserving its insets.
 * Not via [InputMethodService.setInputView]: LatinIME derives both the
 * window height and the touchable region from its own keyboard frame, so
 * replacing that frame produced a full-screen window whose upper half was
 * rendered but did not receive touches. Keeping the frame measured and the
 * Opal touch area within LatinIME's strip and wrapper geometry preserves both.
 *
 * The panel's controllers, scope and views are built per activation and torn
 * down in [hidePanel]; the action row is built per input view and torn down in
 * [detachActionRow]. The window owner both of them compose against is neither
 * — see below.
 *
 * ## One window owner, and why nothing mounted in the window may destroy it
 *
 * Compose resolves its recomposer from the *window root*, not from the view it
 * is asked to compose. `AbstractComposeView` falls through to
 * `windowRecomposer`, which builds one from the lifecycle owner found on the
 * decor view; owners attached to a ComposeView alone are invisible to that
 * lookup, and the first attempt at this killed the process the first time the
 * keyboard was asked to appear (the exception is quoted verbatim in
 * `SpeechKitVoiceImeService.onCreateInputView`). So whatever composes here has
 * to have an owner on the decor view.
 *
 * That pulls directly against the row surviving the panel. The panel used to
 * install an owner of its own on that same decor view and destroy it in
 * [hidePanel], which cancels the recomposer the row's composition also runs
 * on: the row would have gone blank after the first panel open/close cycle.
 *
 * Both hold once the owner belongs to the *window* rather than to either
 * surface: one owner per decor view, attached by whichever of the two mounts
 * first, and destroyed by neither. Recreating it per input-view cycle is not
 * an option either — the framework calls `onFinishInputView` and
 * `onStartInputView` back to back within one main-loop message when the user
 * moves between fields, while a cancelled recomposer is uninstalled from the
 * window root asynchronously, so the row would come back bound to a dead one.
 * It is dropped only when a different decor view turns up, and the view it is
 * keyed on is held weakly so this process-lifetime host cannot pin a destroyed
 * keyboard window.
 *
 * ## What the fork calls
 *
 * [showPanel]/[hidePanel] answer the voice key.
 * [attachActionRow]/[detachActionRow] are the input view's own lifecycle and
 * are driven from LatinIME's `onStartInputView`/`onFinishInputView`: the row
 * has to be there before anything is pressed, which no voice-key callback can
 * provide.
 */
class InlineVoicePanel(
    private val application: Application,
    private val profileSource: ConnectionProfileSource,
    private val companion: CompanionProvisioner,
    private val companionTurns: CoinstallTurnClient,
    private val voiceRenewalProfiles: VoiceRenewalProfileSource,
) : SpeechKitVoiceBridge.Host {

    // Outlives every panel activation on purpose: the microphone answer comes
    // back through a trampoline activity, and the panel it belongs to may
    // already have been torn down by then. Never cancelled — the host is
    // registered once for the process lifetime.
    private val hostScope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)

    private var scope: CoroutineScope? = null
    private var controller: VoicePanelController? = null
    private var agentController: ImeVoiceAgentController? = null
    private var agentPlayer: PcmStreamPlayer? = null
    private var keyboard: InputMethodService? = null
    private var panelLayout: InlineVoicePanelLayout? = null

    private var windowOwner: ServiceWindowOwner? = null
    private var windowRoot: WeakReference<View>? = null

    // The service the keyboard last handed over. The toolbar hook needs it
    // and runs when no panel is open, so it cannot use [keyboard], which
    // only exists for the lifetime of a panel.
    private var currentService: InputMethodService? = null

    private var micRequest: PendingActivation? = null
    private var resumeAfterGrant: PendingActivation? = null

    private var showingShortcuts = false
    private var heldShortcutView: View? = null

    init {
        hostScope.launch {
            MicPermissionEvents.results.collect { granted -> onMicPermissionResult(granted) }
        }
        hostScope.launch {
            TranscribeAudioEvents.transcripts.collect { text ->
                val connection = currentService?.currentInputConnection ?: return@collect
                connection.commitText(if (text.endsWith(' ')) text else "$text ", 1)
            }
        }
    }

    /**
     * The voice key: dictation on whatever tier the flavor resolves, which is
     * the zero-config on-device recognizer unless a server is paired.
     */
    override fun showPanel(
        service: InputMethodService,
        inputConnection: InputConnection,
        editorInfo: EditorInfo,
    ): Boolean = open(
        service = service,
        inputConnection = inputConnection,
        editorInfo = editorInfo,
        tier = null,
        agent = false,
        agentProvider = null,
    )

    /**
     * The input view is up. Only the interrupted-permission resume needs this;
     * the voice actions live on the keyboard's own suggestion strip.
     */
    override fun onInputViewStarted(service: InputMethodService) {
        currentService = service
        // Renew a Cloud bearer close to expiry now, so the voice key opens at once.
        io.kombify.speechkit.net.CloudBearer.prepare(application)
        KeyboardTextActions.applyPending(service)
        io.kombify.speechkit.app.voice.VoiceAgentOverlayStore.applyPendingInsert(service)
        // HeliBoard's SuggestionStripView holds a ContextThemeWrapper rather than
        // LatinIME directly, so its `context as? InputMethodService` check yields
        // null, and `updateKeys()` repeatedly overwrites `setOnClickListener(this)`.
        // Use a touch listener (which `updateKeys()` never clears) plus a click
        // listener fallback for accessibility so tapping More reliably opens
        // SpeechKit's ShortcutsPage.
        fun handleMoreTap() {
            val stripView = service.window?.window?.decorView
                ?.findViewById<helium314.keyboard.latin.suggestions.SuggestionStripView>(R.id.suggestion_strip_view)
            val classicToolbar = service.window?.window?.decorView?.findViewById<View>(R.id.toolbar_container)
            if (stripView != null && classicToolbar?.visibility == View.VISIBLE) {
                stripView.setToolbarVisibility(false)
            } else {
                showShortcuts(service)
            }
        }
        service.window?.window?.decorView
            ?.findViewById<View>(R.id.suggestions_strip_toolbar_key)
            ?.let { moreKey ->
                moreKey.setOnClickListener { handleMoreTap() }
                var downInside = false
                moreKey.setOnTouchListener { view, event ->
                    when (event.actionMasked) {
                        android.view.MotionEvent.ACTION_DOWN -> {
                            downInside = true
                            false
                        }
                        android.view.MotionEvent.ACTION_MOVE -> {
                            if (event.x < 0f || event.x > view.width || event.y < 0f || event.y > view.height) {
                                downInside = false
                            }
                            false
                        }
                        android.view.MotionEvent.ACTION_UP -> {
                            val hit = downInside && event.x >= 0f && event.x <= view.width && event.y >= 0f && event.y <= view.height
                            downInside = false
                            view.isPressed = false
                            if (hit) {
                                handleMoreTap()
                                true
                            } else false
                        }
                        android.view.MotionEvent.ACTION_CANCEL -> {
                            downInside = false
                            false
                        }
                        else -> false
                    }
                }
            }
        syncPinnedStripActions(service)
        runCatching { resumeMicGrant(service) }
            .onFailure { Timber.w(it, "Could not resume the interrupted voice panel") }
    }

    /**
     * Applies the user's [KeyboardStripPreferences] toggles to HeliBoard's
     * `R.id.pinned_keys` bar so enabled SpeechKit actions sit cleanly beside
     * word predictions (`suggestions_strip` takes all remaining width), and
     * wires short-tap (default) + long-press (inverse default) on every key.
     */
    private fun syncPinnedStripActions(service: InputMethodService) {
        val pinned = service.window?.window?.decorView
            ?.findViewById<android.view.ViewGroup>(R.id.pinned_keys) ?: return
        val colors = Settings.getValues().mColors
        val keyWidth = pinned.resources.getDimensionPixelSize(R.dimen.config_suggestions_strip_edge_key_width)

        fun stylePinnedButton(button: android.widget.ImageButton) {
            button.layoutParams = android.widget.LinearLayout.LayoutParams(
                keyWidth,
                android.widget.LinearLayout.LayoutParams.MATCH_PARENT,
            )
            colors.setColor(button, ColorType.TOOL_BAR_KEY)
            colors.setBackground(button, ColorType.STRIP_BACKGROUND)
        }

        // Remove any previously injected extra SpeechKit strip buttons so
        // order and visibility always match the latest Settings toggles.
        for (i in pinned.childCount - 1 downTo 0) {
            if (pinned.getChildAt(i).tag is KeyboardStripAction) {
                pinned.removeViewAt(i)
            }
        }

        val decor = service.window?.window?.decorView ?: return
        val stripHost = decor.findViewById<View>(R.id.suggestions_strip_wrapper) ?: pinned
        val moreKey = decor.findViewById<View>(R.id.suggestions_strip_toolbar_key)
        val accentColor = colors.get(ColorType.ACTION_KEY_BACKGROUND)
        val stripBgColor = colors.get(ColorType.STRIP_BACKGROUND)
        val stripFgColor = colors.get(ColorType.TOOL_BAR_KEY)
        val targetProvider: () -> StripHoldButtonController.HoldTarget = {
            val mode = io.kombify.speechkit.net.StoredConnectionSelection(service)
                .snapshot(io.kombify.speechkit.app.build.ShippedDefaults.shippedProfile())
                .policy
                .forInvocation(alternative = true)
                .mode
            val isCloud = mode == ExecutionMode.ENDPOINT_ONLY || mode == ExecutionMode.PREFER_ENDPOINT
            StripHoldButtonController.HoldTarget(
                label = service.getString(
                    if (isCloud) io.kombify.speechkit.R.string.strip_hold_cloud_mode
                    else io.kombify.speechkit.R.string.strip_hold_local_mode,
                ),
                isCloud = isCloud,
            )
        }

        val showTranscribe = KeyboardStripPreferences.isPinned(service, KeyboardStripAction.TRANSCRIBE)
        val existingVoice = pinned.findViewWithTag<View>(helium314.keyboard.latin.utils.ToolbarKey.VOICE)
        if (!showTranscribe) {
            if (existingVoice != null) pinned.removeView(existingVoice)
        } else {
            val voiceView = existingVoice ?: helium314.keyboard.latin.utils.createToolbarKey(
                pinned.context,
                helium314.keyboard.latin.utils.ToolbarKey.VOICE,
            ).also { button ->
                stylePinnedButton(button)
                pinned.addView(button, 0)
            }
            if (voiceView is android.widget.ImageButton) {
                voiceView.setImageDrawable(ContextCompat.getDrawable(service, io.kombify.speechkit.R.drawable.ic_strip_transcribe))
                colors.setColor(voiceView, ColorType.TOOL_BAR_KEY)
            }
            StripHoldButtonController.attach(
                view = voiceView,
                stripHost = stripHost,
                pinnedContainer = pinned,
                moreKey = moreKey,
                accentColor = accentColor,
                stripBgColor = stripBgColor,
                stripFgColor = stripFgColor,
                targetProvider = targetProvider,
                onShortTap = {
                    val connection = service.currentInputConnection ?: return@attach
                    val editor = service.currentInputEditorInfo ?: return@attach
                    open(service, connection, editor, tier = null, agent = false, agentProvider = null, autoStart = true)
                },
                onLongPress = {
                    val connection = service.currentInputConnection ?: return@attach
                    val editor = service.currentInputEditorInfo ?: return@attach
                    val route = io.kombify.speechkit.net.StoredConnectionSelection(service)
                        .snapshot(io.kombify.speechkit.app.build.ShippedDefaults.shippedProfile())
                    val invocation = route.policy.forInvocation(alternative = true)
                    showInvocationFlipToastIfChanged(service, route.policy.mode, invocation.mode)
                    open(
                        service = service,
                        inputConnection = connection,
                        editorInfo = editor,
                        tier = route.profile,
                        agent = false,
                        agentProvider = null,
                        policyOverride = invocation,
                        autoStart = true,
                    )
                },
            )
        }

        val showAgent = KeyboardStripPreferences.isPinned(service, KeyboardStripAction.VOICE_AGENT)
        val existingAgent = pinned.findViewWithTag<View>(helium314.keyboard.latin.utils.ToolbarKey.SPEECHKIT_AGENT_DEEPGRAM)
        if (!showAgent) {
            if (existingAgent != null) pinned.removeView(existingAgent)
        } else {
            val agentView = existingAgent ?: helium314.keyboard.latin.utils.createToolbarKey(
                pinned.context,
                helium314.keyboard.latin.utils.ToolbarKey.SPEECHKIT_AGENT_DEEPGRAM,
            ).also { button ->
                stylePinnedButton(button)
                val insertIndex = if (pinned.findViewWithTag<View>(helium314.keyboard.latin.utils.ToolbarKey.VOICE) != null) 1 else 0
                pinned.addView(button, insertIndex.coerceAtMost(pinned.childCount))
            }
            if (agentView is android.widget.ImageButton && KeyboardIconPreferences.choice(service, STRIP_AGENT_TOOLBAR_KEY).drawable == null) {
                agentView.setImageDrawable(ContextCompat.getDrawable(service, io.kombify.speechkit.R.drawable.ic_strip_voice_agent))
                colors.setColor(agentView, ColorType.TOOL_BAR_KEY)
            }
            StripHoldButtonController.attach(
                view = agentView,
                stripHost = stripHost,
                pinnedContainer = pinned,
                moreKey = moreKey,
                accentColor = accentColor,
                stripBgColor = stripBgColor,
                stripFgColor = stripFgColor,
                targetProvider = targetProvider,
                onShortTap = {
                    val refusal = handleToolbarAction(service, STRIP_AGENT_TOOLBAR_KEY, alternative = false)
                    if (refusal != null) Toast.makeText(service, refusal, Toast.LENGTH_SHORT).show()
                },
                onLongPress = {
                    val refusal = handleToolbarAction(service, STRIP_AGENT_TOOLBAR_KEY, alternative = true)
                    if (refusal != null) Toast.makeText(service, refusal, Toast.LENGTH_SHORT).show()
                },
            )
        }

        // Also keep long-press inverse gesture wired on any other SPEECHKIT_* toolbar key.
        for (i in 0 until pinned.childCount) {
            val child = pinned.getChildAt(i)
            val key = child.tag as? helium314.keyboard.latin.utils.ToolbarKey ?: continue
            if (key != helium314.keyboard.latin.utils.ToolbarKey.SPEECHKIT_AGENT_DEEPGRAM && key.name.startsWith("SPEECHKIT_")) {
                StripHoldButtonController.attach(
                    view = child,
                    stripHost = stripHost,
                    pinnedContainer = pinned,
                    moreKey = moreKey,
                    accentColor = accentColor,
                    stripBgColor = stripBgColor,
                    stripFgColor = stripFgColor,
                    targetProvider = targetProvider,
                    onShortTap = {
                        val refusal = handleToolbarAction(service, key.name, alternative = false)
                        if (refusal != null) Toast.makeText(service, refusal, Toast.LENGTH_SHORT).show()
                    },
                    onLongPress = {
                        val refusal = handleToolbarAction(service, key.name, alternative = true)
                        if (refusal != null) Toast.makeText(service, refusal, Toast.LENGTH_SHORT).show()
                    },
                )
            }
        }

        val extras = KeyboardStripPreferences.availableActions().filter { action ->
            action != KeyboardStripAction.TRANSCRIBE &&
                action != KeyboardStripAction.VOICE_AGENT &&
                KeyboardStripPreferences.isPinned(service, action)
        }
        for (action in extras) {
            val button = android.widget.ImageButton(pinned.context, null, R.attr.suggestionWordStyle).apply {
                tag = action
                scaleType = android.widget.ImageView.ScaleType.CENTER
                contentDescription = service.getString(action.labelRes)
                setImageDrawable(ContextCompat.getDrawable(service, action.iconRes))
            }
            stylePinnedButton(button)
            if (action == KeyboardStripAction.SETTINGS) {
                button.setOnClickListener { invokePinnedStripAction(service, action, alternative = false) }
            } else {
                StripHoldButtonController.attach(
                    view = button,
                    stripHost = stripHost,
                    pinnedContainer = pinned,
                    moreKey = moreKey,
                    accentColor = accentColor,
                    stripBgColor = stripBgColor,
                    stripFgColor = stripFgColor,
                    targetProvider = targetProvider,
                    onShortTap = { invokePinnedStripAction(service, action, alternative = false) },
                    onLongPress = { invokePinnedStripAction(service, action, alternative = true) },
                )
            }
            pinned.addView(button)
        }
        pinned.requestLayout()
    }

    private fun invokePinnedStripAction(
        service: InputMethodService,
        action: KeyboardStripAction,
        alternative: Boolean,
    ) {
        if (action == KeyboardStripAction.SETTINGS) {
            hidePanel()
            service.startActivity(
                Intent(service, MainActivity::class.java)
                    .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
            )
            return
        }
        val selection = io.kombify.speechkit.net.StoredConnectionSelection(service)
        val route = selection.snapshot(io.kombify.speechkit.app.build.ShippedDefaults.shippedProfile())
        val invocation = route.policy.forInvocation(alternative)
        if (alternative) showInvocationFlipToastIfChanged(service, route.policy.mode, invocation.mode)
        when (action) {
            KeyboardStripAction.SUMMARIZE -> {
                hidePanel()
                KeyboardTextActions.launch(service, KeyboardTextAction.SUMMARIZE, invocation, route.revision)
            }
            KeyboardStripAction.REWRITE -> {
                hidePanel()
                KeyboardTextActions.launch(service, KeyboardTextAction.REWRITE, invocation, route.revision)
            }
            KeyboardStripAction.CORRECT -> {
                hidePanel()
                KeyboardTextActions.launch(service, KeyboardTextAction.CORRECT, invocation, route.revision)
            }
            KeyboardStripAction.AUDIO_NOTE -> {
                hidePanel()
                if (!BuildConfig.CONNECTION_SETUP_ENABLED || !BuildConfig.HYBRID_ENABLED) {
                    TranscribeAudioActivity.launchPicker(service)
                } else {
                    TranscribeAudioActivity.launchPicker(service, policy = invocation, expectedRevision = route.revision)
                }
            }
            KeyboardStripAction.ANALYZE_SCREEN -> {
                hidePanel()
                service.requestHideSelf(0)
                io.kombify.speechkit.app.context.ContextActions.capture(service, invocation, route.revision)
            }
            KeyboardStripAction.TRANSCRIBE,
            KeyboardStripAction.VOICE_AGENT,
            KeyboardStripAction.SETTINGS -> Unit
        }
    }

    private fun showInvocationFlipToastIfChanged(
        service: InputMethodService,
        defaultMode: ExecutionMode,
        invocationMode: ExecutionMode,
    ) {
        if (invocationMode == defaultMode) {
            if (defaultMode == ExecutionMode.DEVICE_ONLY) {
                Toast.makeText(service, service.getString(io.kombify.speechkit.R.string.strip_hold_local_only_hint), Toast.LENGTH_SHORT).show()
            }
            return
        }
        val labelRes = when (invocationMode) {
            ExecutionMode.DEVICE_ONLY -> io.kombify.speechkit.R.string.hybrid_device_only
            ExecutionMode.ENDPOINT_ONLY -> io.kombify.speechkit.R.string.connection_setup_cloud_only
            else -> return
        }
        Toast.makeText(service, service.getString(labelRes), Toast.LENGTH_SHORT).show()
    }

    /** Opens the conversation surface for the active editor, including actionable setup errors. */
    fun showVoiceAgent(provider: String? = null): Boolean {
        val service = currentService ?: return false
        return open(service, service.currentInputConnection ?: return false,
            service.currentInputEditorInfo ?: return false, null, true, provider)
    }

    /**
     * Answers one of SpeechKit's toolbar keys.
     *
     * Returns null when the action ran, and the reason when it did not: the
     * keyboard has no room to grey a key out with an explanation, so a refused
     * key says why through the keyboard's own toast rather than doing nothing
     * and looking broken.
     */
    /**
     * The glyph the user picked for this key, or null to keep the fork's own.
     *
     * Read straight from preferences on every key build rather than cached:
     * the toolbar is rebuilt when the keyboard is recreated, which is exactly
     * when a changed setting has to take effect, and a SharedPreferences read
     * is cheaper than the invalidation that caching would need.
     */
    override fun iconFor(action: String): Drawable? {
        val context = keyboard ?: currentService ?: application
        val drawable = KeyboardIconPreferences.choice(context, action).drawable
            ?: if (action == STRIP_AGENT_TOOLBAR_KEY) io.kombify.speechkit.R.drawable.ic_strip_voice_agent else return null
        return runCatching { ContextCompat.getDrawable(context, drawable) }.getOrNull()
    }

    override fun onToolbarAction(action: String): String? {
        val service = keyboard ?: currentService ?: return null
        return handleToolbarAction(service, action, alternative = false)
    }

    private fun handleToolbarAction(service: InputMethodService, action: String, alternative: Boolean): String? {
        val profile = profileSource.currentProfile()
        val chosen = keyboardActionForToolbarKey(
            action,
            KeyboardAction.SelectedAgent,
        ) ?: return null
        val items = keyboardActionRowItems(
            profile,
            companionSession = io.kombify.speechkit.net.StoredServerProfile.cloudSelected(service) && companion.currentSession() != null,
        )
        val selection = io.kombify.speechkit.net.StoredConnectionSelection(service)
            .snapshot(io.kombify.speechkit.app.build.ShippedDefaults.shippedProfile())
        val invocation = selection.policy.forInvocation(alternative)
        if (alternative) showInvocationFlipToastIfChanged(service, selection.policy.mode, invocation.mode)
        val isLocalProfile = profile !is ConnectionProfile.Server &&
            profile !is ConnectionProfile.Byok &&
            profile !is ConnectionProfile.Firebase
        val localInlineAgent = chosen.opensVoiceAgentInIme() &&
            (invocation.mode == ExecutionMode.DEVICE_ONLY || isLocalProfile)
        val blocker = items.firstOrNull { it.action == chosen }?.blocker
        // Local mode runs the Voice Agent inline inside the keyboard (never redirecting
        // to Settings or HybridActivity); missing cloud setup opens the actionable Opal surface.
        val opensSetup = BuildConfig.VOICE_AGENT_OPAL_ENABLED && chosen.opensVoiceAgentInIme() &&
            blocker == KeyboardActionBlocker.NoServer
        if (blocker != null && !opensSetup && !localInlineAgent) return service.getString(blocker.reasonResource())
        runCatching { service.perform(chosen, policyOverride = invocation.takeIf { alternative || localInlineAgent }) }
            .onFailure { Timber.w(it, "Toolbar action %s failed", action) }
        return null
    }

    override fun showShortcuts(service: InputMethodService): Boolean {
        if (showingShortcuts) {
            hidePanel()
            return true
        }
        if (controller != null || agentController != null) hidePanel()
        currentService = service
        keyboard = service
        showingShortcuts = true
        val owner = windowOwner(service) ?: return false
        val selection = io.kombify.speechkit.net.StoredConnectionSelection(service)
        val route = selection.snapshot(io.kombify.speechkit.app.build.ShippedDefaults.shippedProfile())
        val profile = route.profile
        val policy = route.policy
        val executionShortcuts = BuildConfig.CONNECTION_SETUP_ENABLED && BuildConfig.HYBRID_ENABLED
        fun routeStillCurrent(): Boolean = selection.snapshot(io.kombify.speechkit.app.build.ShippedDefaults.shippedProfile()).revision == route.revision
        val exclusive = policy.mode == ExecutionMode.DEVICE_ONLY || policy.mode == ExecutionMode.ENDPOINT_ONLY
        fun openShortcut(agent: Boolean, alternate: Boolean, hold: Boolean = false) {
            if (!routeStillCurrent()) { Toast.makeText(service, service.getString(io.kombify.speechkit.R.string.hybrid_failed), Toast.LENGTH_SHORT).show(); return }
            val invocation = policy.forInvocation(alternate)
            if (alternate) showInvocationFlipToastIfChanged(service, policy.mode, invocation.mode)
            val connection = service.currentInputConnection ?: return
            val editor = service.currentInputEditorInfo ?: return
            if (isDictationBlocked(editor.inputType)) return
            val agentChoice = KeyboardAgentPreferences.choice(service, profile)
            if (open(service, connection, editor, profile, agent,
                    if (agent) agentChoice.provider else null,
                    if (agent) agentChoice.model.ifBlank { null } else null,
                    invocation, preserveShortcut = hold, autoStart = !hold)) {
                if (hold) {
                    if (!agent) controller?.toggleMic()
                    else agentController?.beginTurn()
                }
            }
        }
        fun finishHeldShortcut(agent: Boolean, completed: Boolean) {
            if (!completed) {
                agentController?.cancelPendingHoldPermission()
                controller?.cancelAndDiscard()
                micRequest = null; resumeAfterGrant = null; hidePanel()
            } else if (agent) {
                micRequest = null; resumeAfterGrant = null
                agentController?.cancelPendingHoldPermission()
                agentController?.endTurn()
            } else {
                val c = controller
                // The press recorded from its start: released while the session still
                // opens, it finishes like a live segment; one already finishing keeps the
                // panel until it commits. Only a panel with nothing in flight closes.
                when (c?.state?.value) {
                    is io.kombify.speechkit.ime.VoicePanelState.Listening,
                    is io.kombify.speechkit.ime.VoicePanelState.Connecting,
                    -> c.confirmDone()
                    is io.kombify.speechkit.ime.VoicePanelState.Finishing,
                    is io.kombify.speechkit.ime.VoicePanelState.Committed,
                    -> Unit
                    else -> { micRequest = null; resumeAfterGrant = null; hidePanel() }
                }
            }
            val retained = heldShortcutView
            heldShortcutView = null
            retained?.post { (retained.parent as? android.view.ViewGroup)?.removeView(retained) }
        }
        val view = ComposeView(service).also { composeView ->
            owner.attachTo(composeView)
            composeView.setContent {
                KeyboardPanelTheme(compact = true) {
                    ShortcutsPage(
                        executionMode = policy.mode,
                        onAnalyzeScreen = { alternate ->
                            if (routeStillCurrent()) {
                                hidePanel()
                                service.requestHideSelf(0)
                                io.kombify.speechkit.app.context.ContextActions.capture(service, policy.forInvocation(alternate), route.revision)
                            } else Toast.makeText(service, io.kombify.speechkit.R.string.keyboard_text_changed, Toast.LENGTH_SHORT).show()
                        },
                        onHybrid = {
                            hidePanel()
                            io.kombify.speechkit.app.hybrid.HybridActivity.open(service)
                        },
                        onClassicToolbar = {
                            hidePanel()
                            service.window?.window?.decorView
                                ?.findViewById<helium314.keyboard.latin.suggestions.SuggestionStripView>(R.id.suggestion_strip_view)
                                ?.setToolbarVisibility(true)
                        },
                        alternativeSymbol = if (policy.mode == ExecutionMode.PREFER_DEVICE || policy.mode == ExecutionMode.ENDPOINT_ONLY) "☁" else "🔒",
                        onTranscribe = { alternate -> openShortcut(false, alternate) },
                        onVoiceAgent = { alternate -> openShortcut(true, alternate) },
                        onTextAction = { action, alternate ->
                            if (routeStillCurrent()) {
                                val invocation = policy.forInvocation(alternate)
                                if (alternate) showInvocationFlipToastIfChanged(service, policy.mode, invocation.mode)
                                hidePanel(); KeyboardTextActions.launch(service, action, invocation, route.revision)
                            } else Toast.makeText(service, service.getString(io.kombify.speechkit.R.string.hybrid_failed), Toast.LENGTH_SHORT).show()
                        },
                        onVoiceHoldStart = if (exclusive) ({ openShortcut(true, false, true) }) else null,
                        onVoiceHoldEnd = if (exclusive) ({ completed -> finishHeldShortcut(true, completed) }) else null,
                        onDictationHoldStart = if (exclusive) ({ openShortcut(false, false, true) }) else null,
                        onDictationHoldEnd = if (exclusive) ({ completed -> finishHeldShortcut(false, completed) }) else null,
                        onTranscribeAudio = { alternate ->
                            if (!BuildConfig.CONNECTION_SETUP_ENABLED || !BuildConfig.HYBRID_ENABLED) {
                                hidePanel(); TranscribeAudioActivity.launchPicker(service)
                            } else if (routeStillCurrent()) {
                                hidePanel(); TranscribeAudioActivity.launchPicker(service, policy = policy.forInvocation(alternate), expectedRevision = route.revision)
                            } else Toast.makeText(service, service.getString(io.kombify.speechkit.R.string.hybrid_failed), Toast.LENGTH_SHORT).show()
                        },
                        onSummarizeAudio = { alternate ->
                            if (!BuildConfig.CONNECTION_SETUP_ENABLED || !BuildConfig.HYBRID_ENABLED) {
                                hidePanel(); TranscribeAudioActivity.launchPicker(service, summarize = true)
                            } else if (routeStillCurrent()) {
                                hidePanel(); TranscribeAudioActivity.launchPicker(service, summarize = true, policy = policy.forInvocation(alternate), expectedRevision = route.revision)
                            } else Toast.makeText(service, service.getString(io.kombify.speechkit.R.string.hybrid_failed), Toast.LENGTH_SHORT).show()
                        },
                        onKeyboardSettings = {
                            hidePanel()
                            service.startActivity(
                                Intent(service, SettingsActivity::class.java)
                                    .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
                            )
                        },
                        onSpeechKitSettings = {
                            hidePanel()
                            service.startActivity(
                                Intent(service, MainActivity::class.java)
                                    .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
                            )
                        },
                        onClose = ::hidePanel,
                        modifier = Modifier.fillMaxSize(),
                    )
                }
            }
        }
        val decor = service.window?.window?.decorView
        val container = decor?.findViewById<FrameLayout>(R.id.speechkit_voice_panel) ?: return false
        val keys = decor.findViewById<View>(R.id.main_keyboard_frame)
        val strip = decor.findViewById<View>(R.id.strip_container)
        val suggestions = decor.findViewById<View>(R.id.suggestions_strip)
        container.removeAllViews()
        if (keys != null && strip != null && suggestions != null) {
            val mountedLayout = InlineVoicePanelLayout(keys, strip, suggestions, container, view) {}
            panelLayout = mountedLayout
            container.addView(view)
            container.visibility = View.VISIBLE
            mountedLayout.show(compact = true, bounded = true, fullStrip = true)
        } else {
            container.addView(view)
            container.visibility = View.VISIBLE
            keys?.visibility = View.INVISIBLE
        }
        owner.onResume()
        return true
    }

    override fun hidePanel() {
        val service = keyboard ?: currentService ?: return
        panelLayout?.close()
        panelLayout = null
        controller?.hidePanel()
        agentController?.stop()
        agentPlayer?.release()
        // Guarded because the service may already be tearing down, and failing
        // to bring the keys back is worse than a logged error.
        runCatching {
            val decor = service.window?.window?.decorView
            decor?.findViewById<FrameLayout>(R.id.speechkit_voice_panel)?.let { container ->
                container.removeAllViews()
                container.visibility = View.GONE
            }
            decor?.findViewById<View>(R.id.main_keyboard_frame)?.visibility = View.VISIBLE
        }.onFailure { Timber.w(it, "Could not restore the keyboard view") }
        // The window owner is not destroyed here: the action row composes
        // against it too, and this runs on every `onFinishInputView`.
        scope?.cancel()
        scope = null
        controller = null
        agentController = null
        agentPlayer = null
        keyboard = null
        showingShortcuts = false
        heldShortcutView = null
    }

    /**
     * The owner every composition in this window resolves its recomposer
     * through. See the class comment for why it is per window and not per
     * panel or per row, and why it is not recreated per input-view cycle.
     */
    private fun windowOwner(service: InputMethodService): ServiceWindowOwner? {
        val decor = service.window?.window?.decorView ?: return null
        val existing = windowOwner
        if (existing != null && windowRoot?.get() === decor) return existing
        // A different window: the old one is gone, so its recomposer should go
        // with it rather than linger with a lifecycle nobody advances.
        existing?.onDestroy()
        val owner = ServiceWindowOwner()
        owner.attachTo(decor)
        windowOwner = owner
        windowRoot = WeakReference(decor)
        return owner
    }

    /**
     * Routes a microphone answer to whichever surface asked for it.
     *
     * Both controllers hear every result and each ignores the ones it did not
     * ask for, so a grant resumes whichever mode the user was in. This lives
     * on [hostScope] rather than on the panel's own scope because the
     * trampoline activity takes window focus, which can make the fork call
     * [hidePanel] before the user has even answered the dialog — on the panel
     * scope the collector would be dead by the time the grant arrived, and
     * `MicPermissionEvents` has no replay to deliver it again.
     */
    private fun onMicPermissionResult(granted: Boolean) {
        val request = micRequest
        micRequest = null
        if (request == null) return // A held gesture never resumes after the permission prompt.
        val live = controller
        live?.onMicPermissionResult(granted)
        agentController?.onMicPermissionResult(granted)
        if (live != null || !granted) return
        // The panel that asked is gone. Nothing can be reopened from here —
        // there is no editor to bind to until the input view comes back — so
        // the request is parked for the next one.
        resumeAfterGrant = request
    }

    /**
     * Reopens the panel the user lost to the permission dialog.
     *
     * Without this the microphone press is simply swallowed: the grant lands
     * while the keyboard is not showing, and the user has to press again.
     *
     * Bound to the editor that asked. This runs from every `onStartInputView`,
     * which is every field in every application, so without the identity check
     * a grant given in one app opened a live microphone in the next field the
     * user happened to tap somewhere else — dictation committing text into an
     * editor nobody pointed it at. A non-matching editor leaves the request
     * parked rather than eating it, so coming back to the original field still
     * works; [MIC_RESUME_WINDOW_MS] is what finally drops it.
     */
    private fun resumeMicGrant(service: InputMethodService) {
        val pending = resumeAfterGrant ?: return
        if (SystemClock.elapsedRealtime() - pending.requestedAtMs > MIC_RESUME_WINDOW_MS) {
            resumeAfterGrant = null
            return
        }
        val connection = service.currentInputConnection ?: return
        val editor = service.currentInputEditorInfo ?: return
        if (!pending.matches(editor)) return
        resumeAfterGrant = null
        Timber.i("Reopening the voice panel the microphone prompt interrupted")
        val reopened = open(
            service = service,
            inputConnection = connection,
            editorInfo = editor,
            tier = pending.tier,
            agent = pending.agent,
            agentProvider = pending.agentProvider,
            agentModel = pending.agentModel,
            policyOverride = pending.policyOverride,
            autoStart = true,
        )
        if (!reopened) Timber.w("Could not reopen interrupted voice panel")
    }

    /**
     * Opens the panel for one activation.
     *
     * @param tier the dictation tier the user picked, or null to take whatever
     *   the flavor resolves. Resolved once here rather than per session open:
     *   [ConnectionProfileSource] re-resolves by design, which would quietly
     *   undo an explicit choice on the second mic press.
     * @param agent opens straight into Voice Agent mode instead of dictation.
     * @param agentProvider the realtime backend to open conversations on, or
     *   null for whatever the server defaults to.
     */
    private fun open(
        service: InputMethodService,
        inputConnection: InputConnection,
        editorInfo: EditorInfo,
        tier: ConnectionProfile?,
        agent: Boolean,
        agentProvider: String?,
        agentModel: String? = null,
        policyOverride: io.kombify.speechkit.domain.ExecutionPolicy? = null,
        preserveShortcut: Boolean = false,
        initialLanguage: String = io.kombify.speechkit.net.StoredDictationLanguage.read(service),
        autoStart: Boolean = true,
    ): Boolean {
        // Refusing here rather than showing a dead panel lets the bridge fall
        // back to upstream's behaviour, which is still better than nothing.
        if (!agent && isDictationBlocked(editorInfo.inputType)) {
            Timber.i("Inline dictation refused for this editor")
            return false
        }
        val retainShortcut = preserveShortcut && showingShortcuts && controller == null && agentController == null
        if (!retainShortcut && (controller != null || showingShortcuts)) hidePanel()
        if (retainShortcut) showingShortcuts = false
        // An explicit activation supersedes anything a previous one was still
        // waiting on.
        micRequest = null
        resumeAfterGrant = null

        val profile = tier ?: profileSource.currentProfile()
        val effectivePolicy = policyOverride ?: io.kombify.speechkit.net.StoredExecutionPolicy(service).read(profile)
        val isLocalProfile = profile !is ConnectionProfile.Server &&
            profile !is ConnectionProfile.Byok &&
            profile !is ConnectionProfile.Firebase
        val localVoiceAgentMode = effectivePolicy.mode == ExecutionMode.DEVICE_ONLY || isLocalProfile
        // Setup is a presentation state for unconfigured cloud endpoints.
        // Local mode runs the Voice Agent directly without redirecting to Settings.
        val needsAgentSetup = !localVoiceAgentMode && BuildConfig.VOICE_AGENT_OPAL_ENABLED && when (profile) {
            is ConnectionProfile.Server -> !profile.credentialAvailable
            is ConnectionProfile.Byok -> !profile.hasUsableKey
            is ConnectionProfile.Firebase -> false
            else -> true
        }
        // Open Voice Agent as a floating upper-screen overlay over the current app
        // instead of constraining the conversation inside the bottom keyboard panel.
        if (agent && !preserveShortcut) {
            return launchVoiceAgentOverlay(
                service = service,
                editorInfo = editorInfo,
                profile = profile,
                policyOverride = policyOverride,
                effectivePolicy = effectivePolicy,
                localVoiceAgentMode = localVoiceAgentMode,
                needsAgentSetup = needsAgentSetup,
                agentProvider = agentProvider,
                agentModel = agentModel,
                autoStart = autoStart,
            )
        }
        val panelScope = CoroutineScope(SupervisorJob() + Dispatchers.Main.immediate)
        // Which mode is on screen when the trampoline takes focus: the panel
        // can switch between dictation and the agent while it is open, so this
        // is read at request time rather than frozen at activation time.
        var requestedAgent = agent
        // One gate for both modes: they take turns, and two gates would each
        // fire their own trampoline for the same permission.
        val gate = object : MicPermissionGate {
            override fun isGranted(): Boolean = ContextCompat.checkSelfPermission(
                application, Manifest.permission.RECORD_AUDIO,
            ) == PackageManager.PERMISSION_GRANTED

            override fun request() {
                // The editor is captured with the request, not with the grant:
                // by the time the answer arrives the trampoline has taken
                // focus and this panel may be gone, and the resume has to know
                // which field it is allowed to come back to.
                val target = service.currentInputEditorInfo
                // A hold ends when focus leaves for the dialog; a late grant requires a fresh hold.
                micRequest = if (!retainShortcut) PendingActivation(
                    tier = profile,
                    agent = requestedAgent,
                    agentProvider = agentProvider,
                    agentModel = agentModel,
                    policyOverride = policyOverride,
                    editorPackage = target?.packageName,
                    editorFieldId = target?.fieldId ?: View.NO_ID,
                    requestedAtMs = SystemClock.elapsedRealtime(),
                ) else null
                MicPermissionTrampolineActivity.launch(service)
            }
        }
        val panelController = VoicePanelController(
            scope = panelScope,
            sessionFactory = { options -> openSession(profile, options, policyOverride) },
            audioCapture = DemoAudioBridge.capture(service),
            micPermission = gate,
            initialLanguage = initialLanguage,
        )
        val panelAgent = ImeVoiceAgentController(
            scope = panelScope,
            controllerFactory = {
                if (localVoiceAgentMode) {
                    io.kombify.speechkit.app.voice.LocalVoiceAgentSessionDriver(
                        context = application,
                        defaultLocale = java.util.Locale.getDefault(),
                    )
                } else {
                    voiceAgentDriver(
                        profile,
                        renewalProfile = { voiceRenewalProfiles.profileForRenewal(profile) },
                        renewalClaimNamespace = voiceRenewalProfiles.claimNamespace,
                        context = service,
                        policyOverride = policyOverride,
                        localReady = { false },
                        target = io.kombify.speechkit.net.StoredVoiceAgentTarget(service).read(profile),
                        localHandoff = null,
                    )
                }
            },
            audioCapture = DemoAudioBridge.capture(service),
            micPermission = gate,
            onReadyGreeting = { text, locale ->
                io.kombify.speechkit.app.voice.ReadyGreetingSpeaker.speak(application, text, locale)
            },
            onCancelGreeting = {
                io.kombify.speechkit.app.voice.ReadyGreetingSpeaker.stop(application)
            },
        )
        val player = PcmStreamPlayer(VoiceAgentAudio.SERVER_SAMPLE_RATE)

        val owner = windowOwner(service) ?: run {
            Timber.w("Keyboard window has no decor view; falling back")
            panelScope.cancel()
            return false
        }

        val decor = service.window?.window?.decorView
        val container = decor?.findViewById<FrameLayout>(R.id.speechkit_voice_panel)
        val keys = decor?.findViewById<View>(R.id.main_keyboard_frame)
        val strip = decor?.findViewById<View>(R.id.strip_container)
        val suggestions = decor?.findViewById<View>(R.id.suggestions_strip)
        if (container == null || keys == null || strip == null || suggestions == null) {
            panelScope.cancel()
            return false
        }
        var layout: InlineVoicePanelLayout? = null
        var compactAvailable by mutableStateOf(strip.visibility == View.VISIBLE && strip.width > 0)
        var expanded by mutableStateOf(agent || !compactAvailable || retainShortcut)

        val view = ComposeView(service).also { composeView ->
            owner.attachTo(composeView)
            composeView.setContent {
                // Two surfaces, not one panel with a flag: dictation
                // commits into the editor, the agent never touches it.
                var agentMode by remember { mutableStateOf(agent) }
                val holding by panelAgent.holding.collectAsState()
                val opalEnabled = BuildConfig.VOICE_AGENT_OPAL_ENABLED
                // Read state during composition: a read only inside SideEffect
                // does not subscribe this host to the child's layout changes.
                val compactSurface = opalEnabled && !expanded
                val boundedSurface = opalEnabled
                SideEffect {
                    layout?.show(compact = compactSurface, bounded = boundedSurface, fullStrip = compactSurface)
                }

                KeyboardPanelTheme(compact = compactSurface) {
                    if (agentMode) {
                        val sessionState by panelAgent.state.collectAsState()
                        val agentState = if (needsAgentSetup) {
                            VoiceAgentUiState(errorCode = ImeVoiceAgentController.ERROR_NO_SERVER)
                        } else sessionState
                        // One collector for the whole agent session rather than
                        // an effect keyed on the newest frame: the queue is
                        // ordered and every frame has to be played, while an
                        // effect could only ever see the frames that survived
                        // to the next composition. play() moves itself off this
                        // dispatcher, which is the keyboard's main thread.
                        LaunchedEffect(Unit) {
                            try {
                                panelAgent.consumeAudio(flush = player::flush) { DemoAudioBridge.tee(service, it); player.play(it) }
                            } finally {
                                player.release()
                            }
                        }
                        val onHoldChange: (Boolean) -> Unit = { hold ->
                            if (hold) {
                                // Taking the turn is the barge-in: drop the
                                // answer still queued and cut what the
                                // speaker is already reading out, instead
                                // of talking over it.
                                panelAgent.discardPendingAudio()
                                player.flush()
                                panelAgent.beginTurn()
                            } else {
                                panelAgent.endTurn()
                            }
                        }
                        // End returns to the keys, the way Gboard leaves
                        // voice typing. Dictation is a separate strip key.
                        val onEnd: () -> Unit = { hidePanel() }
                        val onDictation: () -> Unit = {
                            panelAgent.stop()
                            player.release()
                            agentMode = false
                            requestedAgent = false
                            panelController.setLanguage(io.kombify.speechkit.net.StoredDictationLanguage.read(service))
                            panelController.toggleMic()
                        }
                        if (opalEnabled) {
                            VoiceAgentOpalPanel(
                                state = agentState,
                                holding = holding,
                                expanded = expanded,
                                compactAvailable = compactAvailable,
                                onExpandedChange = { expanded = it },
                                onHoldChange = onHoldChange,
                                onEnd = onEnd,
                                onSwitchToDictation = onDictation,
                                onSetup = {
                                    hidePanel()
                                    service.startActivity(Intent(service, MainActivity::class.java)
                                        .putExtra(MainActivity.EXTRA_OPEN_CONNECTION, true)
                                        .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP))
                                },
                                onRetry = {
                                    panelAgent.stop()
                                    if (!needsAgentSetup) {
                                        panelAgent.start(
                                            agentProvider,
                                            agentModel,
                                            autoGreet = true,
                                            autoListen = true,
                                        )
                                    }
                                },
                                provider = agentProvider,
                                modifier = Modifier.fillMaxSize(),
                                inputLevelFlow = panelAgent.inputLevel,
                                outputLevelFlow = panelAgent.outputLevel,
                            )
                        } else {
                            VoiceAgentPanelUi(state = agentState, holding = holding, provider = agentProvider,
                                onHoldChange = onHoldChange, onEnd = onEnd, onSwitchToDictation = onDictation)
                        }
                    } else {
                        val state by panelController.state.collectAsState()
                        var dictationActivated by remember { mutableStateOf(false) }
                        var closeAfterCommit by remember { mutableStateOf(false) }
                        LaunchedEffect(state, expanded, closeAfterCommit) {
                            when (state) {
                                is io.kombify.speechkit.ime.VoicePanelState.Connecting,
                                is io.kombify.speechkit.ime.VoicePanelState.Listening,
                                is io.kombify.speechkit.ime.VoicePanelState.Finishing,
                                is io.kombify.speechkit.ime.VoicePanelState.Committed,
                                -> dictationActivated = true
                                is io.kombify.speechkit.ime.VoicePanelState.Idle -> {
                                    // Once a compact inline dictation segment completes (or the user
                                    // tapped the checkmark to finish), return cleanly to the keyboard strip.
                                    if (dictationActivated && (!expanded || closeAfterCommit)) {
                                        hidePanel()
                                    }
                                }
                                else -> Unit
                            }
                        }
                        // Stop active dictation immediately if the user presses Send in the host app
                        // or on the keyboard (clearing the compose field) or switches focus away.
                        val dictationLive = state is io.kombify.speechkit.ime.VoicePanelState.Connecting ||
                            state is io.kombify.speechkit.ime.VoicePanelState.Listening
                        LaunchedEffect(dictationLive) {
                            if (!dictationLive) return@LaunchedEffect
                            var hadText = runCatching {
                                !service.currentInputConnection
                                    ?.getExtractedText(ExtractedTextRequest(), 0)
                                    ?.text.isNullOrEmpty()
                            }.getOrDefault(false)
                            while (true) {
                                kotlinx.coroutines.delay(250L)
                                val currentIc = service.currentInputConnection
                                if (currentIc == null || currentIc !== inputConnection) {
                                    panelController.cancelAndDiscard()
                                    hidePanel()
                                    return@LaunchedEffect
                                }
                                val currentLen = runCatching {
                                    currentIc.getExtractedText(ExtractedTextRequest(), 0)?.text?.length
                                }.getOrNull() ?: continue
                                if (currentLen > 0) {
                                    hadText = true
                                } else if (hadText) {
                                    // Non-empty field was cleared (message sent): stop immediately.
                                    panelController.cancelAndDiscard()
                                    hidePanel()
                                    return@LaunchedEffect
                                }
                            }
                        }
                        val onConfirmDone: () -> Unit = {
                            when (state) {
                                is io.kombify.speechkit.ime.VoicePanelState.Listening,
                                is io.kombify.speechkit.ime.VoicePanelState.Connecting,
                                is io.kombify.speechkit.ime.VoicePanelState.Finishing,
                                -> {
                                    closeAfterCommit = true
                                    panelController.confirmDone()
                                }
                                else -> hidePanel()
                            }
                        }
                        val canOpenAgent = profile is ConnectionProfile.Server ||
                            profile is ConnectionProfile.Firebase ||
                            (profile is ConnectionProfile.Byok && profile.hasUsableKey) ||
                            opalEnabled
                        val startAgent: (() -> Unit)? = if (canOpenAgent) {
                            {
                                panelController.cancelAndDiscard()
                                hidePanel()
                                launchVoiceAgentOverlay(
                                    service = service,
                                    editorInfo = editorInfo,
                                    profile = profile,
                                    policyOverride = policyOverride,
                                    effectivePolicy = effectivePolicy,
                                    localVoiceAgentMode = localVoiceAgentMode,
                                    needsAgentSetup = needsAgentSetup,
                                    agentProvider = agentProvider,
                                    agentModel = agentModel,
                                    autoStart = true,
                                )
                            }
                        } else null
                        if (opalEnabled) {
                            VoiceDictationOpalPanel(
                                state = state,
                                expanded = expanded,
                                compactAvailable = compactAvailable,
                                inputLevelFlow = panelController.inputLevel,
                                onExpandedChange = { expanded = it },
                                onMicToggle = panelController::toggleMic,
                                onConfirmDone = onConfirmDone,
                                onRetry = panelController::retry,
                                onSwitchKeyboard = ::hidePanel,
                                onStartAgent = startAgent,
                                modifier = Modifier.fillMaxSize(),
                            )
                        } else {
                            VoicePanelUi(
                                state = state,
                                onMicToggle = panelController::toggleMic,
                                onRetry = panelController::retry,
                                onSwitchKeyboard = ::hidePanel,
                                onStartAgent = startAgent,
                            )
                        }
                    }
                }
            }
        }

        scope = panelScope
        controller = panelController
        agentController = panelAgent
        agentPlayer = player
        keyboard = service

        if (retainShortcut) heldShortcutView = container.getChildAt(0) else container.removeAllViews()
        val mountedLayout = InlineVoicePanelLayout(keys, strip, suggestions, container, view) { available ->
            compactAvailable = available
            if (!available) expanded = true
        }
        layout = mountedLayout
        panelLayout = mountedLayout
        container.addView(view)
        container.visibility = View.VISIBLE
        val compactInitial = BuildConfig.VOICE_AGENT_OPAL_ENABLED && !expanded
        mountedLayout.show(
            compact = compactInitial,
            bounded = BuildConfig.VOICE_AGENT_OPAL_ENABLED,
            fullStrip = compactInitial,
        )

        owner.onResume()
        panelController.showPanel(inputConnection, editorInfo)
        if (!agent && autoStart && !preserveShortcut) {
            panelController.toggleMic()
        }
        if (agent && !needsAgentSetup) {
            panelAgent.start(
                provider = agentProvider,
                model = agentModel,
                autoGreet = autoStart && !preserveShortcut,
                autoListen = autoStart && !preserveShortcut,
            )
        }
        return true
    }

    private fun launchVoiceAgentOverlay(
        service: InputMethodService,
        editorInfo: EditorInfo?,
        profile: ConnectionProfile,
        policyOverride: io.kombify.speechkit.domain.ExecutionPolicy?,
        effectivePolicy: io.kombify.speechkit.domain.ExecutionPolicy,
        localVoiceAgentMode: Boolean,
        needsAgentSetup: Boolean,
        agentProvider: String?,
        agentModel: String?,
        autoStart: Boolean,
    ): Boolean {
        val revision = io.kombify.speechkit.net.StoredConnectionSelection(service).revision()
        val session = io.kombify.speechkit.app.voice.VoiceAgentOverlayStore.create(
            profile = profile,
            policyOverride = policyOverride,
            effectivePolicy = effectivePolicy,
            localVoiceAgentMode = localVoiceAgentMode,
            needsAgentSetup = needsAgentSetup,
            agentProvider = agentProvider,
            agentModel = agentModel,
            voiceRenewalProfiles = voiceRenewalProfiles,
            revision = revision,
            originEditorPackage = editorInfo?.packageName,
            originEditorFieldId = editorInfo?.fieldId ?: View.NO_ID,
            canInsertIntoEditor = editorInfo != null && !isDictationBlocked(editorInfo.inputType),
        )
        return try {
            service.startActivity(
                Intent(service, io.kombify.speechkit.app.voice.VoiceAgentOverlayActivity::class.java)
                    .putExtra(io.kombify.speechkit.app.voice.VoiceAgentOverlayStore.EXTRA_NONCE, session.nonce)
                    .putExtra(io.kombify.speechkit.app.voice.VoiceAgentOverlayStore.EXTRA_AUTO_START, autoStart)
                    .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
            )
            true
        } catch (failure: RuntimeException) {
            Timber.w(failure, "Could not launch floating Voice Agent overlay")
            io.kombify.speechkit.app.voice.VoiceAgentOverlayStore.discard(session.nonce)
            false
        }
    }

    /**
     * Runs one action-row button. The editor is read from the service exactly
     * as the voice key does, so a row press and a key press reach the same
     * panel through the same guards.
     */
    private fun InputMethodService.perform(
        action: KeyboardAction,
        policyOverride: io.kombify.speechkit.domain.ExecutionPolicy? = null,
    ) {
        val connection = currentInputConnection ?: return
        val editor = currentInputEditorInfo ?: return
        val tier = when (action) {
            KeyboardAction.OnDeviceDictation -> OnDeviceEngine.profile(this)
            // The row disables these without a paired server, so the cast is
            // the one the user's choice implies rather than a guess.
            KeyboardAction.ServerDictation,
            KeyboardAction.SelectedAgent,
            KeyboardAction.AgentDeepgram,
            KeyboardAction.AgentAssemblyAi,
            KeyboardAction.AgentOpenAi,
            KeyboardAction.AgentGemini,
            KeyboardAction.AgentXai,
            -> profileSource.currentProfile()

            // Nothing to bind to yet; the row renders it disabled.
            KeyboardAction.CompanionApp -> {
                askCompanion(connection)
                return
            }
        }
        val agentChoice = KeyboardAgentPreferences.choice(this, tier)
        open(
            service = this,
            inputConnection = connection,
            editorInfo = editor,
            tier = tier,
            agent = action.opensVoiceAgentInIme(),
            agentProvider = if (action == KeyboardAction.SelectedAgent) agentChoice.provider else action.agentProvider,
            agentModel = if (action == KeyboardAction.SelectedAgent) agentChoice.model.ifBlank { null } else null,
            policyOverride = policyOverride,
        )
    }


    private fun InputMethodService.askCompanion(connection: InputConnection) {
        if (!io.kombify.speechkit.net.StoredServerProfile.cloudSelected(this)) return
        val policy = io.kombify.speechkit.net.StoredExecutionPolicy(this).read(profileSource.currentProfile())
        if (!policy.allowNetwork || policy.mode == io.kombify.speechkit.domain.ExecutionMode.DEVICE_ONLY) return
        val selected = connection.getSelectedText(0)?.toString()
        val extracted = connection.getExtractedText(ExtractedTextRequest(), 0)?.text?.toString()
        val text = selected?.trim()?.ifEmpty { null }
            ?: extracted?.trim()?.ifEmpty { null }
            ?: return
        val service = this
        val turn = hostScope.launch(start = kotlinx.coroutines.CoroutineStart.LAZY) {
            // The turn binds and waits off the main thread (startTurnResult); only the result lands here.
            val outcome = companionTurns.startTurnResult(text)
            if (outcome is CoinstallTurnResult.Complete && outcome.text.isNotBlank()) {
                connection.commitText(outcome.text, 1)
                return@launch
            }
            // Never a silent no-op (no session, failed, unavailable, ceiling, empty answer): the action says why
            // it did not answer, with the same reason a refused Companion key shows.
            Toast.makeText(
                service,
                service.getString(KeyboardActionBlocker.NoCompanion.reasonResource()),
                Toast.LENGTH_SHORT,
            ).show()
        }
        val listener = io.kombify.speechkit.net.NetworkUseGuard.listenIfAllowed { turn.cancel(); listOf(turn) }
            ?: run { turn.cancel(); return }
        turn.invokeOnCompletion { listener.close() }
        turn.start()
    }

    private suspend fun openSession(
        profile: ConnectionProfile,
        options: io.kombify.speechkit.stt.streaming.DictationSegmentOptions,
        policyOverride: io.kombify.speechkit.domain.ExecutionPolicy? = null,
    ): StreamingSttSession {
        // A rejected bearer is renewed once inside the API (own refresh token or
        // Companion); any hosted failure after that dictates on the device.
        return DictationController(
            profile = profile,
            context = application,
            policyOverride = policyOverride,
        ).openSession(options)
    }

    /** What the user asked for when the permission trampoline took over. */
    private data class PendingActivation(
        val tier: ConnectionProfile,
        val agent: Boolean,
        val agentProvider: String?,
        val agentModel: String?,
        val policyOverride: io.kombify.speechkit.domain.ExecutionPolicy?,
        /** Application the microphone was pressed in, per [EditorInfo.packageName]. */
        val editorPackage: String?,
        /** Field it was pressed in, per [EditorInfo.fieldId]. */
        val editorFieldId: Int,
        val requestedAtMs: Long,
    ) {
        /**
         * Whether [editor] is the field this activation belongs to.
         *
         * Package and field together, because either alone is too coarse: the
         * package would resume in any field of the same application, and the
         * field id is a view id that different applications reuse freely. A
         * null package never matches, so an activation whose editor could not
         * be read expires instead of resuming somewhere unrelated. Custom
         * editors that report [View.NO_ID] collapse to their package, which
         * keeps the answer inside the application the user was in.
         */
        fun matches(editor: EditorInfo): Boolean =
            editorPackage != null &&
                editorPackage == editor.packageName &&
                editorFieldId == editor.fieldId
    }

    private companion object {
        /**
         * How long a granted microphone may still reopen the panel it was
         * asked for.
         *
         * Thirty seconds, not two minutes: the resume exists for one specific
         * interruption — the permission dialog took the window away mid-press
         * — and answering it takes a few seconds, not minutes. Past that the
         * user has moved on, and a keyboard that opens a live microphone by
         * itself is no longer explainable by anything they remember doing.
         */
        const val MIC_RESUME_WINDOW_MS = 30_000L
    }
}
