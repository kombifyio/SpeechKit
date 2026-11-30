package io.kombify.speechkit.ime.ui

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.ExpandLess
import androidx.compose.material.icons.filled.ExpandMore
import androidx.compose.material3.Icon
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.remember
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.text.rememberTextMeasurer
import androidx.compose.ui.unit.Constraints
import androidx.compose.ui.unit.dp
import io.kombify.speechkit.ime.ImeVoiceAgentController
import io.kombify.speechkit.ime.R
import io.kombify.speechkit.ime.VoicePanelController
import io.kombify.speechkit.net.KombifyLinks
import io.kombify.speechkit.net.VoiceAgentUiState
import io.kombify.speechkit.net.R as NetR
import io.kombify.speechkit.voiceui.OpalProfile
import io.kombify.speechkit.voiceui.VoiceAuraState
import io.kombify.speechkit.voiceui.VoiceOpal
import java.text.BreakIterator
import java.util.Locale

/** The host owns capture and playback across both layouts. */
@Composable
fun VoiceAgentOpalPanel(
    state: VoiceAgentUiState,
    holding: Boolean,
    expanded: Boolean,
    compactAvailable: Boolean,
    onExpandedChange: (Boolean) -> Unit,
    onHoldChange: (Boolean) -> Unit,
    onEnd: () -> Unit,
    onSwitchToDictation: () -> Unit,
    onSetup: () -> Unit,
    onRetry: (() -> Unit)? = null,
    inputLevel: Float = 0f,
    outputLevel: Float = 0f,
    provider: String? = null,
    modifier: Modifier = Modifier,
    inputLevelFlow: StateFlow<Float>? = null,
    outputLevelFlow: StateFlow<Float>? = null,
) {
    val inputFlow = inputLevelFlow ?: remember(inputLevel) { MutableStateFlow(inputLevel) }
    val outputFlow = outputLevelFlow ?: remember(outputLevel) { MutableStateFlow(outputLevel) }
    Surface(modifier = modifier.fillMaxWidth(), color = MaterialTheme.colorScheme.surface, tonalElevation = 0.dp) {
        if (expanded) {
            ExpandedAgent(state, holding, compactAvailable, onExpandedChange, onHoldChange, onEnd, onSwitchToDictation, onSetup, onRetry, inputFlow, outputFlow, provider)
        } else {
            CompactAgent(state, holding, onExpandedChange, onHoldChange, onEnd, inputFlow, outputFlow, provider)
        }
    }
}

@Composable
private fun OpalMeter(
    auraState: VoiceAuraState,
    inputLevelFlow: StateFlow<Float>,
    outputLevelFlow: StateFlow<Float>,
    sizeDp: Int,
    profile: OpalProfile,
    modifier: Modifier = Modifier,
) {
    val input by inputLevelFlow.collectAsState()
    val output by outputLevelFlow.collectAsState()
    VoiceOpal(auraState, modifier = modifier, inputLevel = input, outputLevel = output, sizeDp = sizeDp, profile = profile)
}

@Composable
private fun CompactAgent(
    state: VoiceAgentUiState, holding: Boolean, onExpandedChange: (Boolean) -> Unit,
    onHoldChange: (Boolean) -> Unit, onEnd: () -> Unit,
    inputLevelFlow: StateFlow<Float>, outputLevelFlow: StateFlow<Float>, provider: String?,
) {
    val active = state.phase in setOf(VoiceAgentUiState.Phase.Listening, VoiceAgentUiState.Phase.Processing, VoiceAgentUiState.Phase.Speaking)
    val auraState = opalState(state)
    val opalLabel = stringResource(if (active) {
        if (holding) R.string.speechkit_ime_agent_send else R.string.speechkit_ime_agent_talk
    } else R.string.speechkit_ime_agent_title)
    Row(
        Modifier.fillMaxSize().padding(horizontal = 4.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(4.dp),
    ) {
        // The native toolbar determines the hit target height (36–44 dp).
        ShortcutButton(opalLabel, { if (active) onHoldChange(!holding) else onExpandedChange(true) }, width = 40.dp) {
            OpalMeter(auraState, inputLevelFlow, outputLevelFlow, sizeDp = 38, profile = OpalProfile.SMALL)
        }
        Box(Modifier.weight(1f).fillMaxHeight().clickable(role = Role.Button) { onExpandedChange(true) }, contentAlignment = Alignment.CenterStart) {
            val current = currentText(state)
            val sentence = remember(current) { latestSentence(current) }
            when {
                state.errorCode == ImeVoiceAgentController.ERROR_NO_SERVER -> Text(stringResource(R.string.speechkit_ime_agent_setup_hint), style = MaterialTheme.typography.labelMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                state.error != null || state.errorCode != null -> Text(stringResource(R.string.speechkit_ime_agent_attention), style = MaterialTheme.typography.labelMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
                sentence.isNotBlank() -> TrailingTranscript(sentence)
                else -> Text(agentStatusLabel(state, provider), style = MaterialTheme.typography.labelMedium, maxLines = 1, overflow = TextOverflow.Ellipsis)
            }
        }
        ShortcutButton(stringResource(R.string.speechkit_ime_agent_expand), { onExpandedChange(true) }) {
            Icon(Icons.Filled.ExpandMore, contentDescription = null, modifier = Modifier.size(20.dp))
        }
        ShortcutButton(stringResource(R.string.speechkit_ime_agent_action_end), onEnd) {
            Icon(Icons.Filled.Close, contentDescription = null, modifier = Modifier.size(20.dp))
        }
    }
}

@Composable
private fun ShortcutButton(
    label: String,
    onClick: () -> Unit,
    width: androidx.compose.ui.unit.Dp = 36.dp,
    content: @Composable () -> Unit,
) {
    Box(Modifier.width(width).fillMaxHeight().semantics { contentDescription = label }
        .clickable(role = Role.Button, onClick = onClick), contentAlignment = Alignment.Center, content = { content() })
}

@Composable
private fun ExpandedAgent(
    state: VoiceAgentUiState, holding: Boolean, compactAvailable: Boolean, onExpandedChange: (Boolean) -> Unit,
    onHoldChange: (Boolean) -> Unit, onEnd: () -> Unit, onSwitchToDictation: () -> Unit,
    onSetup: () -> Unit, onRetry: (() -> Unit)?,
    inputLevelFlow: StateFlow<Float>, outputLevelFlow: StateFlow<Float>, provider: String?,
) {
    BoxWithConstraints(Modifier.fillMaxSize()) {
        val needsSetup = state.errorCode == ImeVoiceAgentController.ERROR_NO_SERVER
        val hasFailure = state.phase == VoiceAgentUiState.Phase.Ended &&
            !needsSetup &&
            (state.error != null || state.errorCode != null)
        val quietIconTint = MaterialTheme.colorScheme.onSurface.copy(alpha = 0.45f)

        if (needsSetup || hasFailure) {
            val recoverySize = (minOf(maxWidth.value, maxHeight.value) * 0.38f).toInt().coerceIn(72, 112)
            Column(
                Modifier.fillMaxSize().padding(horizontal = 16.dp, vertical = 6.dp),
                horizontalAlignment = Alignment.CenterHorizontally,
            ) {
                Row(
                    Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.End,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    IconButton(onClick = onEnd, modifier = Modifier.sizeIn(minWidth = 40.dp, minHeight = 40.dp)) {
                        Icon(
                            Icons.Filled.Close,
                            contentDescription = stringResource(R.string.speechkit_ime_agent_action_end),
                            tint = quietIconTint,
                            modifier = Modifier.size(20.dp),
                        )
                    }
                }
                AgentOpal(state, holding, inputLevelFlow, outputLevelFlow, recoverySize, onHoldChange)
                if (needsSetup) {
                    SetupPrompt(onSetup, Modifier.weight(1f).fillMaxWidth())
                } else {
                    Column(
                        Modifier.weight(1f).fillMaxWidth().verticalScroll(rememberScrollState()).padding(vertical = 6.dp),
                        horizontalAlignment = Alignment.CenterHorizontally,
                        verticalArrangement = Arrangement.Center,
                    ) {
                        AgentError(state, compact = false)
                    }
                    Row(
                        Modifier.fillMaxWidth().padding(bottom = 4.dp),
                        horizontalArrangement = Arrangement.SpaceEvenly,
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        AgentRecoveryControls(state, onEnd, onSwitchToDictation, onSetup, onRetry)
                    }
                }
            }
        } else {
            // Pure hands-free Hero Orbit stage: no equalizer bars, no bottom button chrome,
            // and a quiet translucent live teleprompter caption along the bottom edge.
            val heroDiameter = (minOf(maxWidth.value, maxHeight.value) * 0.78f).toInt().coerceIn(148, 256)
            val current = currentText(state)
            val caption = remember(current) { latestSentence(current) }
                .ifBlank { agentStatusLabel(state, provider) }

            Box(Modifier.fillMaxSize()) {
                // Subtle translucent teleprompter running unobtrusively behind/below the Hero Orbit.
                Text(
                    text = caption,
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurface.copy(alpha = 0.42f),
                    textAlign = TextAlign.Center,
                    maxLines = 2,
                    overflow = TextOverflow.Ellipsis,
                    modifier = Modifier
                        .align(Alignment.BottomCenter)
                        .fillMaxWidth()
                        .padding(horizontal = 24.dp, vertical = 10.dp),
                )

                // Hero Orbit takes full visual focus in the center of the conversation surface.
                Box(
                    modifier = Modifier
                        .align(Alignment.Center)
                        .padding(bottom = 18.dp),
                    contentAlignment = Alignment.Center,
                ) {
                    AgentOpal(state, holding, inputLevelFlow, outputLevelFlow, heroDiameter, onHoldChange)
                }

                // Ultra-quiet corner escape controls so the hands-free stage stays uncluttered.
                Row(
                    modifier = Modifier
                        .align(Alignment.TopEnd)
                        .padding(horizontal = 4.dp, vertical = 2.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    if (compactAvailable) {
                        IconButton(
                            onClick = { onExpandedChange(false) },
                            modifier = Modifier.sizeIn(minWidth = 36.dp, minHeight = 36.dp),
                        ) {
                            Icon(
                                Icons.Filled.ExpandLess,
                                contentDescription = stringResource(R.string.speechkit_ime_agent_collapse),
                                tint = quietIconTint,
                                modifier = Modifier.size(20.dp),
                            )
                        }
                    }
                    IconButton(
                        onClick = onEnd,
                        modifier = Modifier.sizeIn(minWidth = 36.dp, minHeight = 36.dp),
                    ) {
                        Icon(
                            Icons.Filled.Close,
                            contentDescription = stringResource(R.string.speechkit_ime_agent_action_end),
                            tint = quietIconTint,
                            modifier = Modifier.size(20.dp),
                        )
                    }
                }
            }
        }
    }
}

@Composable
private fun SetupPrompt(onSetup: () -> Unit, modifier: Modifier) {
    Column(
        modifier.verticalScroll(rememberScrollState()).padding(vertical = 4.dp),
        verticalArrangement = Arrangement.spacedBy(8.dp, Alignment.CenterVertically),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        Text(stringResource(R.string.speechkit_ime_agent_setup_body), style = MaterialTheme.typography.bodyMedium,
            textAlign = TextAlign.Center)
        Button(onClick = onSetup, modifier = Modifier.heightIn(min = 44.dp)) {
            Text(stringResource(R.string.speechkit_ime_agent_setup))
        }
    }
}

@Composable
private fun AgentOpal(state: VoiceAgentUiState, holding: Boolean, input: StateFlow<Float>, output: StateFlow<Float>, size: Int, onHoldChange: (Boolean) -> Unit) {
    val active = state.phase in setOf(VoiceAgentUiState.Phase.Listening, VoiceAgentUiState.Phase.Processing, VoiceAgentUiState.Phase.Speaking)
    val speaking = state.phase == VoiceAgentUiState.Phase.Speaking
    val tapLabel = stringResource(if (speaking || !holding) R.string.speechkit_ime_agent_talk else R.string.speechkit_ime_agent_send)
    val modifier = if (active) {
        Modifier.clickable(role = Role.Button, onClickLabel = tapLabel) {
            onHoldChange(if (speaking) true else !holding)
        }
    } else Modifier
    OpalMeter(opalState(state), input, output, sizeDp = size, profile = OpalProfile.ORIGINAL, modifier = modifier)
}

private fun opalState(state: VoiceAgentUiState): VoiceAuraState =
    if ((state.error != null || state.errorCode != null) && state.errorCode != ImeVoiceAgentController.ERROR_NO_SERVER) VoiceAuraState.ERROR else state.phase.toAuraState()

@Composable
private fun AgentRecoveryControls(
    state: VoiceAgentUiState,
    onEnd: () -> Unit,
    onSwitchToDictation: () -> Unit,
    onSetup: () -> Unit,
    onRetry: (() -> Unit)? = null,
) {
    val needsAccountAction = state.errorClass in setOf(
        io.kombify.speechkit.net.VoiceErrorClass.EXPIRED,
        io.kombify.speechkit.net.VoiceErrorClass.RIGHT,
        io.kombify.speechkit.net.VoiceErrorClass.CONSENT,
    )
    if (needsAccountAction) {
        TextButton(
            onClick = onSetup,
            modifier = Modifier.heightIn(min = 44.dp),
            colors = ButtonDefaults.textButtonColors(contentColor = MaterialTheme.colorScheme.primary),
        ) {
            Text(stringResource(R.string.speechkit_ime_agent_setup))
        }
    } else if (onRetry != null) {
        TextButton(
            onClick = onRetry,
            modifier = Modifier.heightIn(min = 44.dp),
            colors = ButtonDefaults.textButtonColors(contentColor = MaterialTheme.colorScheme.primary),
        ) {
            Text(stringResource(R.string.speechkit_ime_action_retry))
        }
    }
    TextButton(
        onClick = onSwitchToDictation,
        modifier = Modifier.heightIn(min = 44.dp),
        colors = ButtonDefaults.textButtonColors(contentColor = MaterialTheme.colorScheme.onSurface),
    ) {
        Text(stringResource(R.string.speechkit_ime_agent_action_dictation))
    }
    IconButton(onClick = onEnd, modifier = Modifier.sizeIn(minWidth = 44.dp, minHeight = 44.dp)) {
        Icon(Icons.Filled.Close, contentDescription = stringResource(R.string.speechkit_ime_agent_action_end))
    }
}

@Composable
private fun AgentError(state: VoiceAgentUiState, compact: Boolean) {
    if (state.errorCode == ImeVoiceAgentController.ERROR_NO_SERVER || (state.error == null && state.errorCode == null)) return
    Text(agentErrorLabel(state.errorCode, state.error, state.errorClass), style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error, maxLines = if (compact) 2 else Int.MAX_VALUE, overflow = TextOverflow.Ellipsis)
    if (VoicePanelController.isPlanDenialCode(state.errorCode)) {
        val context = LocalContext.current
        TextButton(onClick = { KombifyLinks.open(context, KombifyLinks.PLANS_URL) }, modifier = Modifier.heightIn(min = 48.dp)) {
            Text(stringResource(NetR.string.plan_denial_see_plans))
        }
    }
}

private fun currentText(state: VoiceAgentUiState): String = when (state.latestSpeaker) {
    VoiceAgentUiState.Speaker.USER -> state.userText
    VoiceAgentUiState.Speaker.AGENT -> state.agentText
    null -> ""
}

/** Keep the newest words visible without scrolling or moving the transcript container. */
@Composable
internal fun TrailingTranscript(sentence: String) {
    val measurer = rememberTextMeasurer()
    val density = LocalDensity.current
    val style = MaterialTheme.typography.bodySmall
    BoxWithConstraints(Modifier.fillMaxWidth()) {
        val width = with(density) { maxWidth.roundToPx() }.coerceAtLeast(1)
        val text = remember(sentence, width, density, style) {
            fun fits(value: String) = !measurer.measure(value, style, maxLines = 1,
                constraints = Constraints(maxWidth = width)).hasVisualOverflow
            if (fits(sentence)) sentence else {
                val boundaries = mutableListOf<Int>()
                val words = BreakIterator.getCharacterInstance(Locale.getDefault()).apply { setText(sentence) }
                var boundary = words.first()
                while (boundary != BreakIterator.DONE) {
                    boundaries.add(boundary)
                    boundary = words.next()
                }
                var low = 0
                var high = boundaries.lastIndex
                while (low < high) {
                    val mid = (low + high) / 2
                    if (fits("…" + sentence.substring(boundaries[mid]).trimStart())) high = mid else low = mid + 1
                }
                "…" + sentence.substring(boundaries[low]).trimStart()
            }
        }
        Text(text, style = style, maxLines = 1)
    }
}

private fun latestSentence(text: String): String {
    val trimmed = text.trim()
    if (trimmed.isEmpty()) return ""
    val iterator = BreakIterator.getSentenceInstance(Locale.getDefault()).apply { setText(trimmed) }
    val end = iterator.last()
    val start = iterator.previous().let { if (it == BreakIterator.DONE) 0 else it }
    return trimmed.substring(start, end).trim()
}
