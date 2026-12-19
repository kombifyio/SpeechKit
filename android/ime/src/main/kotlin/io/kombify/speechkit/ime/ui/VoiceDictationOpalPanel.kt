package io.kombify.speechkit.ime.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.ExpandLess
import androidx.compose.material.icons.filled.ExpandMore
import androidx.compose.material.icons.filled.Mic
import androidx.compose.material.icons.filled.Stop
import androidx.compose.material.icons.rounded.Check
import androidx.compose.material3.*
import androidx.compose.runtime.Composable
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontStyle
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import io.kombify.speechkit.ime.R
import io.kombify.speechkit.ime.VoicePanelController
import io.kombify.speechkit.ime.VoicePanelState
import io.kombify.speechkit.net.KombifyLinks
import io.kombify.speechkit.net.R as NetR
import io.kombify.speechkit.voiceui.OpalProfile
import io.kombify.speechkit.voiceui.VoiceAuraState
import io.kombify.speechkit.voiceui.VoiceLiveWave
import io.kombify.speechkit.voiceui.VoiceOpal
import kotlinx.coroutines.flow.StateFlow

/**
 * Opal dictation surface inside the keyboard window, matching [VoiceAgentOpalPanel]
 * so Transcription/Dictation and Voice Agent share one cohesive visual system.
 */
@Composable
fun VoiceDictationOpalPanel(
    state: VoicePanelState,
    expanded: Boolean,
    compactAvailable: Boolean,
    inputLevelFlow: StateFlow<Float>,
    onExpandedChange: (Boolean) -> Unit,
    onMicToggle: () -> Unit,
    onRetry: () -> Unit,
    onSwitchKeyboard: () -> Unit,
    onStartAgent: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
    onConfirmDone: () -> Unit = onMicToggle,
) {
    Surface(
        modifier = modifier.fillMaxWidth(),
        color = MaterialTheme.colorScheme.surface,
        tonalElevation = 0.dp,
    ) {
        if (expanded) {
            ExpandedDictation(
                state = state,
                compactAvailable = compactAvailable,
                inputLevelFlow = inputLevelFlow,
                onExpandedChange = onExpandedChange,
                onMicToggle = onMicToggle,
                onConfirmDone = onConfirmDone,
                onRetry = onRetry,
                onSwitchKeyboard = onSwitchKeyboard,
                onStartAgent = onStartAgent,
            )
        } else {
            CompactDictation(
                state = state,
                inputLevelFlow = inputLevelFlow,
                onExpandedChange = onExpandedChange,
                onMicToggle = onMicToggle,
                onConfirmDone = onConfirmDone,
                onSwitchKeyboard = onSwitchKeyboard,
            )
        }
    }
}

@Composable
private fun DictationOpalMeter(
    auraState: VoiceAuraState,
    inputLevelFlow: StateFlow<Float>,
    sizeDp: Int,
    profile: OpalProfile,
    modifier: Modifier = Modifier,
) {
    val input by inputLevelFlow.collectAsState()
    VoiceOpal(
        state = auraState,
        modifier = modifier,
        inputLevel = input,
        outputLevel = 0f,
        sizeDp = sizeDp,
        profile = profile,
    )
}

@Composable
private fun CompactDictation(
    state: VoicePanelState,
    inputLevelFlow: StateFlow<Float>,
    onExpandedChange: (Boolean) -> Unit,
    onMicToggle: () -> Unit,
    onConfirmDone: () -> Unit,
    onSwitchKeyboard: () -> Unit,
) {
    // The microphone records from the press, also while the session opens:
    // Connecting looks and acts like Listening, so the person speaks at once.
    val listening = state is VoicePanelState.Listening || state is VoicePanelState.Connecting
    val active = listening || state is VoicePanelState.Finishing
    val micLabel = stringResource(if (listening) R.string.speechkit_ime_mic_stop else R.string.speechkit_ime_mic_start)
    val doneLabel = stringResource(R.string.speechkit_ime_dictation_done)
    val liveLevel by inputLevelFlow.collectAsState()
    val auraState = state.toOpalState()
    Row(
        modifier = Modifier.fillMaxSize().padding(horizontal = 4.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(4.dp),
    ) {
        Box(
            modifier = Modifier
                .width(40.dp)
                .fillMaxHeight()
                .semantics { contentDescription = micLabel }
                .clickable(role = Role.Button, onClick = onMicToggle),
            contentAlignment = Alignment.Center,
        ) {
            DictationOpalMeter(
                auraState = auraState,
                inputLevelFlow = inputLevelFlow,
                sizeDp = 38,
                profile = OpalProfile.SMALL,
            )
        }
        if (active) {
            VoiceLiveWave(
                state = auraState,
                level = liveLevel,
                barCount = 5,
                modifier = Modifier
                    .width(26.dp)
                    .height(20.dp),
            )
        }
        Box(
            modifier = Modifier
                .weight(1f)
                .fillMaxHeight()
                .clickable(role = Role.Button) { onExpandedChange(true) }
                .padding(horizontal = 4.dp),
            contentAlignment = Alignment.CenterStart,
        ) {
            when (state) {
                is VoicePanelState.Listening -> {
                    if (state.draft.isNotBlank()) {
                        TrailingTranscript(state.draft)
                    } else {
                        Text(
                            text = stringResource(R.string.speechkit_ime_status_listening),
                            style = MaterialTheme.typography.labelMedium,
                            color = MaterialTheme.colorScheme.onSurface,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                    }
                }
                is VoicePanelState.Error -> Text(
                    text = dictationErrorLabel(state.code),
                    style = MaterialTheme.typography.labelMedium,
                    color = MaterialTheme.colorScheme.error,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
                else -> Text(
                    text = dictationStatusText(state),
                    style = MaterialTheme.typography.labelMedium,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
        }
        if (active) {
            Box(
                modifier = Modifier
                    .width(34.dp)
                    .fillMaxHeight()
                    .semantics { contentDescription = doneLabel }
                    .clickable(role = Role.Button, onClick = onConfirmDone),
                contentAlignment = Alignment.Center,
            ) {
                Box(
                    modifier = Modifier
                        .size(28.dp)
                        .clip(CircleShape)
                        .background(MaterialTheme.colorScheme.primary),
                    contentAlignment = Alignment.Center,
                ) {
                    Icon(
                        imageVector = Icons.Rounded.Check,
                        contentDescription = null,
                        tint = MaterialTheme.colorScheme.onPrimary,
                        modifier = Modifier.size(18.dp),
                    )
                }
            }
        }
        val expandDesc = stringResource(R.string.speechkit_ime_agent_expand)
        val switchDesc = stringResource(R.string.speechkit_ime_switch_keyboard)
        Box(
            modifier = Modifier
                .width(32.dp)
                .fillMaxHeight()
                .semantics { contentDescription = expandDesc }
                .clickable(role = Role.Button) { onExpandedChange(true) },
            contentAlignment = Alignment.Center,
        ) {
            Icon(Icons.Filled.ExpandMore, contentDescription = null, modifier = Modifier.size(20.dp))
        }
        Box(
            modifier = Modifier
                .width(32.dp)
                .fillMaxHeight()
                .semantics { contentDescription = switchDesc }
                .clickable(role = Role.Button, onClick = onSwitchKeyboard),
            contentAlignment = Alignment.Center,
        ) {
            Icon(Icons.Filled.Close, contentDescription = null, modifier = Modifier.size(20.dp))
        }
    }
}

@Composable
private fun ExpandedDictation(
    state: VoicePanelState,
    compactAvailable: Boolean,
    inputLevelFlow: StateFlow<Float>,
    onExpandedChange: (Boolean) -> Unit,
    onMicToggle: () -> Unit,
    onConfirmDone: () -> Unit,
    onRetry: () -> Unit,
    onSwitchKeyboard: () -> Unit,
    onStartAgent: (() -> Unit)?,
) {
    val listening = state is VoicePanelState.Listening || state is VoicePanelState.Connecting
    val blocked = state is VoicePanelState.Blocked
    val busy = state is VoicePanelState.Finishing
    val active = listening || busy
    val auraState = state.toOpalState()
    val tapLabel = stringResource(if (listening) R.string.speechkit_ime_mic_stop else R.string.speechkit_ime_mic_start)
    val doneLabel = stringResource(R.string.speechkit_ime_dictation_done)

    BoxWithConstraints(Modifier.fillMaxSize()) {
        val shortWindow = maxHeight < 210.dp
        val diameter = (minOf(maxWidth.value, maxHeight.value) * 0.46f).toInt().coerceIn(96, 152)
        Column(
            modifier = Modifier.fillMaxSize().padding(horizontal = 12.dp, vertical = 2.dp),
            horizontalAlignment = Alignment.CenterHorizontally,
        ) {
            Row(
                modifier = Modifier.fillMaxWidth().heightIn(min = 40.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                if (listening) {
                    Row(
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                    ) {
                        Box(Modifier.size(8.dp).background(Color(0xFFD32F2F), CircleShape))
                        Text(
                            text = stringResource(R.string.speechkit_ime_recording_indicator),
                            style = MaterialTheme.typography.labelMedium,
                            color = Color(0xFFD32F2F),
                        )
                    }
                }
                Spacer(Modifier.weight(1f))
                if (compactAvailable) {
                    IconButton(
                        onClick = { onExpandedChange(false) },
                        modifier = Modifier.sizeIn(minWidth = 44.dp, minHeight = 40.dp),
                    ) {
                        Icon(Icons.Filled.ExpandLess, contentDescription = stringResource(R.string.speechkit_ime_agent_collapse))
                    }
                }
            }

            if (shortWindow) {
                Row(
                    modifier = Modifier.weight(1f).fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(12.dp),
                ) {
                    DictationOpalMeter(
                        auraState = auraState,
                        inputLevelFlow = inputLevelFlow,
                        sizeDp = 72,
                        profile = OpalProfile.ORIGINAL,
                        modifier = if (!blocked && !busy) Modifier.clickable(role = Role.Button, onClickLabel = tapLabel, onClick = onMicToggle) else Modifier,
                    )
                    DictationStatusBody(state, onRetry, Modifier.weight(1f).fillMaxHeight())
                }
            } else {
                DictationOpalMeter(
                    auraState = auraState,
                    inputLevelFlow = inputLevelFlow,
                    sizeDp = diameter,
                    profile = OpalProfile.ORIGINAL,
                    modifier = if (!blocked && !busy) Modifier.clickable(role = Role.Button, onClickLabel = tapLabel, onClick = onMicToggle) else Modifier,
                )
                DictationStatusBody(state, onRetry, Modifier.weight(1f).fillMaxWidth())
            }

            Row(
                modifier = Modifier.fillMaxWidth().padding(bottom = 4.dp),
                horizontalArrangement = Arrangement.SpaceEvenly,
                verticalAlignment = Alignment.CenterVertically,
            ) {
                IconButton(
                    onClick = onMicToggle,
                    enabled = !blocked && !busy,
                    modifier = Modifier.sizeIn(minWidth = 48.dp, minHeight = 48.dp),
                ) {
                    Icon(
                        imageVector = if (listening) Icons.Filled.Stop else Icons.Filled.Mic,
                        contentDescription = tapLabel,
                    )
                }
                if (active) {
                    FilledIconButton(
                        onClick = onConfirmDone,
                        modifier = Modifier.sizeIn(minWidth = 48.dp, minHeight = 48.dp),
                    ) {
                        Icon(
                            imageVector = Icons.Rounded.Check,
                            contentDescription = doneLabel,
                        )
                    }
                }
                if (onStartAgent != null && !blocked) {
                    TextButton(
                        onClick = onStartAgent,
                        modifier = Modifier.heightIn(min = 48.dp),
                        colors = ButtonDefaults.textButtonColors(contentColor = MaterialTheme.colorScheme.onSurface),
                    ) {
                        Text(stringResource(R.string.speechkit_ime_action_voice_agent))
                    }
                }
                IconButton(
                    onClick = onSwitchKeyboard,
                    modifier = Modifier.sizeIn(minWidth = 48.dp, minHeight = 48.dp),
                ) {
                    Icon(
                        imageVector = Icons.Filled.Close,
                        contentDescription = stringResource(R.string.speechkit_ime_switch_keyboard),
                    )
                }
            }
        }
    }
}

@Composable
private fun DictationStatusBody(
    state: VoicePanelState,
    onRetry: () -> Unit,
    modifier: Modifier,
) {
    Column(
        modifier = modifier.verticalScroll(rememberScrollState()).padding(vertical = 4.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
        verticalArrangement = Arrangement.Center,
    ) {
        when (state) {
            is VoicePanelState.Listening -> {
                if (state.draft.isNotBlank()) {
                    Text(
                        text = state.draft,
                        style = MaterialTheme.typography.bodyLarge,
                        fontStyle = FontStyle.Italic,
                        color = MaterialTheme.colorScheme.onSurface,
                        textAlign = TextAlign.Center,
                    )
                } else {
                    Text(
                        text = stringResource(R.string.speechkit_ime_status_listening),
                        style = MaterialTheme.typography.labelLarge,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        textAlign = TextAlign.Center,
                    )
                }
            }
            is VoicePanelState.Error -> {
                val context = LocalContext.current
                val planDenied = VoicePanelController.isPlanDenialCode(state.code)
                Text(
                    text = dictationErrorLabel(state.code),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.error,
                    textAlign = TextAlign.Center,
                )
                if (planDenied || state.retryable) {
                    TextButton(
                        onClick = {
                            if (planDenied) KombifyLinks.open(context, KombifyLinks.PLANS_URL) else onRetry()
                        },
                        modifier = Modifier.heightIn(min = 44.dp),
                    ) {
                        Text(
                            stringResource(
                                if (planDenied) NetR.string.plan_denial_see_plans else R.string.speechkit_ime_action_retry,
                            ),
                        )
                    }
                }
            }
            else -> Text(
                text = dictationStatusText(state),
                style = MaterialTheme.typography.labelLarge,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                textAlign = TextAlign.Center,
            )
        }
    }
}

private fun VoicePanelState.toOpalState(): VoiceAuraState = when (this) {
    is VoicePanelState.Idle, is VoicePanelState.Blocked, is VoicePanelState.NeedsMicPermission -> VoiceAuraState.INACTIVE
    is VoicePanelState.Connecting -> VoiceAuraState.LISTENING
    is VoicePanelState.Listening -> VoiceAuraState.LISTENING
    is VoicePanelState.Finishing -> VoiceAuraState.PROCESSING
    is VoicePanelState.Committed -> VoiceAuraState.SETTLING
    is VoicePanelState.Error -> VoiceAuraState.ERROR
}

@Composable
private fun dictationStatusText(state: VoicePanelState): String = when (state) {
    is VoicePanelState.Idle -> stringResource(R.string.speechkit_ime_status_idle)
    is VoicePanelState.Blocked -> stringResource(R.string.speechkit_ime_status_blocked)
    is VoicePanelState.NeedsMicPermission -> stringResource(R.string.speechkit_ime_status_needs_permission)
    is VoicePanelState.Connecting -> stringResource(R.string.speechkit_ime_status_listening)
    is VoicePanelState.Listening -> stringResource(R.string.speechkit_ime_status_listening)
    is VoicePanelState.Finishing -> stringResource(R.string.speechkit_ime_status_finishing)
    is VoicePanelState.Committed -> stringResource(R.string.speechkit_ime_status_committed)
    is VoicePanelState.Error -> dictationErrorLabel(state.code)
}

@Composable
private fun dictationErrorLabel(code: String): String = when (code) {
    VoicePanelController.ERROR_NOT_CONFIGURED -> stringResource(R.string.speechkit_ime_error_not_configured)
    VoicePanelController.ERROR_MIC_DENIED -> stringResource(R.string.speechkit_ime_error_mic_denied)
    VoicePanelController.ERROR_PLAN_DENIED -> stringResource(NetR.string.plan_denial_title)
    VoicePanelController.ERROR_PLAN_BUDGET -> stringResource(NetR.string.plan_denial_budget_title)
    VoicePanelController.ERROR_LIMIT -> stringResource(R.string.speechkit_ime_error_limit)
    VoicePanelController.ERROR_OUTAGE -> stringResource(R.string.speechkit_ime_error_outage)
    VoicePanelController.ERROR_RIGHT -> stringResource(R.string.speechkit_ime_error_right)
    VoicePanelController.ERROR_CONSENT -> stringResource(R.string.speechkit_ime_error_consent)
    VoicePanelController.ERROR_EXPIRED -> stringResource(R.string.speechkit_ime_error_expired)
    else -> stringResource(R.string.speechkit_ime_error_generic)
}
