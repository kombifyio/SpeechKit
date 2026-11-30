package io.kombify.speechkit.app.keyboard

import androidx.annotation.DrawableRes
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.rounded.AutoAwesome
import androidx.compose.material.icons.rounded.ChevronLeft
import androidx.compose.material.icons.rounded.Cloud
import androidx.compose.material.icons.rounded.Lock
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import io.kombify.speechkit.R
import io.kombify.speechkit.domain.ExecutionMode

/**
 * Compact single-row icon toolbar that lives inside the narrow top suggestion
 * strip while keeping the QWERTY keyboard fully visible and usable below.
 *
 * Page 1 (this bar): SpeechKit AI & voice actions (icon-only, short-tap =
 * default, 650 ms hold = inverse default) plus SpeechKit Settings.
 * Page 2 (right keyboard button): HeliBoard's classic keyboard quick actions
 * (clipboard, undo/redo, copy/paste, cursor arrows, keyboard settings).
 */
@Composable
fun ShortcutsPage(
    onTranscribe: (Boolean) -> Unit,
    onVoiceAgent: (Boolean) -> Unit,
    onTextAction: (KeyboardTextAction, Boolean) -> Unit,
    onAnalyzeScreen: (Boolean) -> Unit,
    alternativeSymbol: String,
    onVoiceHoldStart: (() -> Unit)? = null,
    onVoiceHoldEnd: ((Boolean) -> Unit)? = null,
    onDictationHoldStart: (() -> Unit)? = null,
    onDictationHoldEnd: ((Boolean) -> Unit)? = null,
    onTranscribeAudio: (Boolean) -> Unit,
    onSummarizeAudio: (Boolean) -> Unit,
    onKeyboardSettings: () -> Unit,
    onSpeechKitSettings: () -> Unit,
    onClose: () -> Unit,
    onHybrid: () -> Unit = {},
    onClassicToolbar: (() -> Unit)? = null,
    executionMode: ExecutionMode? = null,
    modifier: Modifier = Modifier,
) {
    val altLabel = stringResource(R.string.speechkit_ime_shortcut_alternative)
    val closeLabel = stringResource(R.string.shortcuts_close)
    val moreTitle = stringResource(R.string.shortcuts_title)
    val altIsCloud = alternativeSymbol == "☁"
    val holdModeLabel = stringResource(if (altIsCloud) R.string.strip_hold_cloud_mode else R.string.strip_hold_local_mode)
    var activeHoldProgress by remember { mutableStateOf<Float?>(null) }
    var activeHoldShowOnLeft by remember { mutableStateOf(true) }
    fun trackHold(showOnLeft: Boolean): (Float?) -> Unit = { progress ->
        if (progress != null) {
            activeHoldShowOnLeft = showOnLeft
            activeHoldProgress = progress
        } else {
            activeHoldProgress = null
        }
    }
    Surface(
        modifier = modifier
            .fillMaxSize()
            .semantics { contentDescription = moreTitle },
        color = MaterialTheme.colorScheme.surface,
        tonalElevation = 0.dp,
    ) {
        Box(modifier = Modifier.fillMaxSize()) {
            Row(
                modifier = Modifier
                    .fillMaxSize()
                    .padding(horizontal = 4.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(2.dp),
            ) {
                StripIconButton(
                    icon = Icons.Rounded.ChevronLeft,
                    label = closeLabel,
                    onClick = onClose,
                )
                Row(
                    modifier = Modifier
                        .weight(1f)
                        .horizontalScroll(rememberScrollState()),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(2.dp, Alignment.CenterHorizontally),
                ) {
                    ExecutionShortcut(
                        label = stringResource(R.string.shortcut_transcribe),
                        alternativeLabel = altLabel,
                        alternativeSymbol = alternativeSymbol,
                        onClick = { onTranscribe(false) },
                        onAlternative = { onTranscribe(true) },
                        onHoldStart = onDictationHoldStart,
                        onHoldEnd = onDictationHoldEnd,
                        iconRes = R.drawable.ic_strip_transcribe,
                        compactIconOnly = true,
                        onHoldProgress = trackHold(showOnLeft = false),
                    )
                    ExecutionShortcut(
                        label = stringResource(R.string.shortcut_voice_agent),
                        alternativeLabel = altLabel,
                        alternativeSymbol = alternativeSymbol,
                        onClick = { onVoiceAgent(false) },
                        onAlternative = { onVoiceAgent(true) },
                        onHoldStart = onVoiceHoldStart,
                        onHoldEnd = onVoiceHoldEnd,
                        iconRes = R.drawable.ic_strip_voice_agent,
                        compactIconOnly = true,
                        onHoldProgress = trackHold(showOnLeft = false),
                    )
                    if (io.kombify.speechkit.BuildConfig.CONNECTION_SETUP_ENABLED && io.kombify.speechkit.BuildConfig.HYBRID_ENABLED) {
                        ExecutionShortcut(
                            label = stringResource(R.string.speechkit_ime_shortcut_summarize),
                            alternativeLabel = altLabel,
                            alternativeSymbol = alternativeSymbol,
                            onClick = { onTextAction(KeyboardTextAction.SUMMARIZE, false) },
                            onAlternative = { onTextAction(KeyboardTextAction.SUMMARIZE, true) },
                            iconRes = R.drawable.ic_strip_summarize,
                            compactIconOnly = true,
                            onHoldProgress = trackHold(showOnLeft = true),
                        )
                        ExecutionShortcut(
                            label = stringResource(R.string.speechkit_ime_shortcut_rewrite),
                            alternativeLabel = altLabel,
                            alternativeSymbol = alternativeSymbol,
                            onClick = { onTextAction(KeyboardTextAction.REWRITE, false) },
                            onAlternative = { onTextAction(KeyboardTextAction.REWRITE, true) },
                            iconRes = R.drawable.ic_strip_rewrite,
                            compactIconOnly = true,
                            onHoldProgress = trackHold(showOnLeft = true),
                        )
                        ExecutionShortcut(
                            label = stringResource(R.string.speechkit_ime_shortcut_correct),
                            alternativeLabel = altLabel,
                            alternativeSymbol = alternativeSymbol,
                            onClick = { onTextAction(KeyboardTextAction.CORRECT, false) },
                            onAlternative = { onTextAction(KeyboardTextAction.CORRECT, true) },
                            iconRes = R.drawable.ic_strip_correct,
                            compactIconOnly = true,
                            onHoldProgress = trackHold(showOnLeft = true),
                        )
                    }
                    ExecutionShortcut(
                        label = stringResource(R.string.shortcut_transcribe_audio),
                        alternativeLabel = altLabel,
                        alternativeSymbol = alternativeSymbol,
                        onClick = { onTranscribeAudio(false) },
                        onAlternative = { onTranscribeAudio(true) },
                        iconRes = R.drawable.ic_strip_audio_note,
                        compactIconOnly = true,
                        onHoldProgress = trackHold(showOnLeft = true),
                    )
                    if (io.kombify.speechkit.BuildConfig.HYBRID_ENABLED && io.kombify.speechkit.BuildConfig.CONTEXT_ACTIONS_ENABLED) {
                        ExecutionShortcut(
                            label = stringResource(R.string.context_screen_action),
                            alternativeLabel = altLabel,
                            alternativeSymbol = alternativeSymbol,
                            onClick = { onAnalyzeScreen(false) },
                            onAlternative = { onAnalyzeScreen(true) },
                            iconRes = R.drawable.ic_strip_analyze_screen,
                            compactIconOnly = true,
                            onHoldProgress = trackHold(showOnLeft = true),
                        )
                    }
                    if (io.kombify.speechkit.BuildConfig.HYBRID_ENABLED) {
                        StripIconButton(
                            icon = Icons.Rounded.AutoAwesome,
                            label = stringResource(R.string.hybrid_title),
                            onClick = onHybrid,
                        )
                    }
                }
                StripIconButton(
                    iconRes = R.drawable.ic_strip_settings,
                    label = stringResource(R.string.shortcut_speechkit_settings),
                    onClick = onSpeechKitSettings,
                )
                StripIconButton(
                    iconRes = R.drawable.ic_strip_keyboard,
                    label = stringResource(R.string.shortcut_keyboard_settings),
                    onClick = onClassicToolbar ?: onKeyboardSettings,
                )
            }
            val holdProgress = activeHoldProgress
            if (holdProgress != null && holdProgress > 0f) {
                HoldModeProgressPill(
                    label = holdModeLabel,
                    isCloud = altIsCloud,
                    progress = holdProgress.coerceIn(0f, 1f),
                    modifier = Modifier
                        .align(if (activeHoldShowOnLeft) Alignment.CenterStart else Alignment.CenterEnd)
                        .padding(horizontal = 8.dp, vertical = 4.dp),
                )
            }
        }
    }
}

@Composable
private fun HoldModeProgressPill(
    label: String,
    isCloud: Boolean,
    progress: Float,
    modifier: Modifier = Modifier,
) {
    val accent = MaterialTheme.colorScheme.primary
    val shape = RoundedCornerShape(10.dp)
    Surface(
        modifier = modifier.height(34.dp).widthIn(min = 140.dp, max = 200.dp),
        shape = shape,
        color = MaterialTheme.colorScheme.surface,
        border = BorderStroke(1.dp, accent.copy(alpha = 0.45f)),
        shadowElevation = 2.dp,
    ) {
        Box(modifier = Modifier.fillMaxSize().clip(shape)) {
            Box(
                modifier = Modifier
                    .fillMaxHeight()
                    .fillMaxWidth(progress)
                    .background(accent.copy(alpha = 0.22f)),
            )
            Box(
                modifier = Modifier
                    .align(Alignment.BottomStart)
                    .height(3.dp)
                    .fillMaxWidth(progress)
                    .background(accent),
            )
            Row(
                modifier = Modifier
                    .align(Alignment.Center)
                    .padding(horizontal = 12.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(6.dp),
            ) {
                Icon(
                    imageVector = if (isCloud) Icons.Rounded.Cloud else Icons.Rounded.Lock,
                    contentDescription = null,
                    tint = accent,
                    modifier = Modifier.size(15.dp),
                )
                Text(
                    text = label,
                    style = MaterialTheme.typography.labelMedium,
                    fontWeight = FontWeight.SemiBold,
                    color = MaterialTheme.colorScheme.onSurface,
                    maxLines = 1,
                )
            }
        }
    }
}

@Composable
private fun StripIconButton(
    label: String,
    onClick: () -> Unit,
    icon: ImageVector? = null,
    @DrawableRes iconRes: Int? = null,
) {
    Surface(
        modifier = Modifier
            .size(38.dp)
            .semantics(mergeDescendants = true) {
                role = Role.Button
                contentDescription = label
            }
            .clickable(onClick = onClick),
        shape = RoundedCornerShape(10.dp),
        color = Color.Transparent,
        tonalElevation = 0.dp,
    ) {
        Box(contentAlignment = Alignment.Center) {
            if (iconRes != null) {
                Icon(
                    painter = painterResource(iconRes),
                    contentDescription = null,
                    tint = MaterialTheme.colorScheme.onSurface,
                    modifier = Modifier.size(20.dp),
                )
            } else if (icon != null) {
                Icon(
                    imageVector = icon,
                    contentDescription = null,
                    tint = MaterialTheme.colorScheme.onSurface,
                    modifier = Modifier.size(20.dp),
                )
            }
        }
    }
}
