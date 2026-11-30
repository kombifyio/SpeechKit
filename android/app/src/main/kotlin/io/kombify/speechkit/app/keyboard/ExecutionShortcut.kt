package io.kombify.speechkit.app.keyboard

import androidx.compose.animation.AnimatedContent
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.gestures.awaitEachGesture
import androidx.compose.foundation.gestures.awaitFirstDown
import androidx.compose.foundation.gestures.waitForUpOrCancellation
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.rounded.Cloud
import androidx.compose.material.icons.rounded.Lock
import androidx.compose.material.icons.rounded.LockOpen
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.runtime.withFrameNanos
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.CornerRadius
import androidx.compose.ui.geometry.Rect
import androidx.compose.ui.geometry.RoundRect
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.Path
import androidx.compose.ui.graphics.PathMeasure
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.hapticfeedback.HapticFeedbackType
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalHapticFeedback
import androidx.annotation.DrawableRes
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.semantics.CustomAccessibilityAction
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.customActions
import androidx.compose.ui.semantics.onClick
import androidx.compose.ui.semantics.role
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp

private const val HOLD_MS = 650L
private const val HOLD_GRACE_MS = 150L

/** A per-invocation alternative; pointer cancellation never dispatches an action. */
@Composable
internal fun ExecutionShortcut(
    label: String,
    alternativeLabel: String,
    alternativeSymbol: String,
    modifier: Modifier = Modifier,
    onClick: () -> Unit,
    onAlternative: () -> Unit,
    onHoldStart: (() -> Unit)? = null,
    onHoldEnd: ((Boolean) -> Unit)? = null,
    icon: ImageVector? = null,
    @DrawableRes iconRes: Int? = null,
    compactIconOnly: Boolean = false,
    onHoldProgress: ((Float?) -> Unit)? = null,
) {
    val haptic = LocalHapticFeedback.current
    var pressed by remember { mutableStateOf(false) }
    // Hold progress on frame time, not an animation spec: animations follow the system animator
    // duration scale and snapped to "armed" on touch-down when it is 0. A short grace keeps a
    // quick tap free of any hold visual; the ring fills exactly when the 650 ms timeout arms.
    var progress by remember { mutableFloatStateOf(0f) }
    LaunchedEffect(pressed) {
        progress = 0f
        if (!pressed) return@LaunchedEffect
        val start = withFrameNanos { it }
        while (progress < 1f) {
            val elapsedMs = (withFrameNanos { it } - start) / 1_000_000L
            progress = ((elapsedMs - HOLD_GRACE_MS).toFloat() / (HOLD_MS - HOLD_GRACE_MS)).coerceIn(0f, 1f)
        }
    }
    androidx.compose.runtime.LaunchedEffect(pressed, progress) {
        onHoldProgress?.invoke(if (pressed) progress else null)
    }
    androidx.compose.runtime.DisposableEffect(Unit) {
        onDispose { onHoldProgress?.invoke(null) }
    }
    val ring = MaterialTheme.colorScheme.primary
    val borderPath = remember { Path() }
    val segmentPath = remember { Path() }
    val pathMeasure = remember { PathMeasure() }
    val isLocalAlternative = alternativeSymbol == "🔒"
    val cornerDp = if (compactIconOnly) 10.dp else 14.dp

    Surface(
        modifier = modifier
            .then(if (compactIconOnly) Modifier.size(38.dp) else Modifier)
            .semantics(mergeDescendants = true) {
                role = Role.Button
                contentDescription = label
                onClick { onClick(); true }
                customActions = listOf(CustomAccessibilityAction(alternativeLabel) { onAlternative(); true })
            }
            .pointerInput(onClick, onAlternative, onHoldStart, onHoldEnd) {
            awaitEachGesture {
                val down = awaitFirstDown(requireUnconsumed = false)
                down.consume()
                pressed = true
                var holding = false
                var completed = false
                try {
                    val early = withTimeoutOrNull(HOLD_MS) { true to waitForUpOrCancellation() }
                    if (early != null) {
                        early.second?.let { it.consume(); onClick() }
                    } else {
                        // Timeout arms the gesture; a canceled/dragged pointer still does nothing.
                        haptic.performHapticFeedback(HapticFeedbackType.LongPress)
                        if (onHoldStart != null) { holding = true; onHoldStart() }
                        val up = waitForUpOrCancellation()
                        if (up != null) { up.consume(); completed = true; if (!holding) onAlternative() }
                    }
                } finally {
                    pressed = false
                    if (holding) onHoldEnd?.invoke(completed)
                }
            }
        },
        shape = RoundedCornerShape(cornerDp),
        color = when {
            compactIconOnly && pressed -> MaterialTheme.colorScheme.surfaceVariant
            compactIconOnly -> Color.Transparent
            else -> MaterialTheme.colorScheme.surfaceVariant
        },
        tonalElevation = 0.dp,
    ) {
        Box(modifier = if (compactIconOnly) Modifier.fillMaxSize() else Modifier) {
            if (compactIconOnly && iconRes != null) {
                Icon(
                    painter = painterResource(iconRes),
                    contentDescription = null,
                    tint = MaterialTheme.colorScheme.onSurface,
                    modifier = Modifier.align(Alignment.Center).size(20.dp),
                )
            } else if (compactIconOnly && icon != null) {
                Icon(
                    imageVector = icon,
                    contentDescription = null,
                    tint = MaterialTheme.colorScheme.onSurface,
                    modifier = Modifier.align(Alignment.Center).size(20.dp),
                )
            } else {
                Row(
                    modifier = Modifier.padding(horizontal = 8.dp, vertical = 10.dp),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(6.dp),
                ) {
                    if (icon != null) {
                        Icon(
                            imageVector = icon,
                            contentDescription = null,
                            tint = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.size(17.dp),
                        )
                    }
                    Text(
                        text = label,
                        style = MaterialTheme.typography.labelMedium,
                        color = MaterialTheme.colorScheme.onSurface,
                        maxLines = 2,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
            }
            if (pressed && progress > 0f && onHoldProgress == null) {
                AnimatedContent(
                    targetState = progress >= 0.98f,
                    modifier = Modifier.align(Alignment.TopEnd).padding(
                        top = if (compactIconOnly) 2.dp else 4.dp,
                        end = if (compactIconOnly) 2.dp else 6.dp,
                    ),
                    label = "shortcut lock",
                ) { armed ->
                    val badgeIcon = when {
                        !isLocalAlternative -> Icons.Rounded.Cloud
                        armed -> Icons.Rounded.Lock
                        else -> Icons.Rounded.LockOpen
                    }
                    Icon(
                        imageVector = badgeIcon,
                        contentDescription = null,
                        tint = ring,
                        modifier = Modifier.size(if (compactIconOnly) 11.dp else 14.dp),
                    )
                }
            }
            if (onHoldProgress == null) {
                Canvas(Modifier.matchParentSize()) {
                    if (progress > 0f) {
                        val strokePx = 2.5.dp.toPx()
                        val half = strokePx / 2f
                        val radius = cornerDp.toPx()
                        borderPath.reset()
                        borderPath.addRoundRect(
                            RoundRect(
                                rect = Rect(half, half, size.width - half, size.height - half),
                                cornerRadius = CornerRadius(radius, radius),
                            ),
                        )
                        pathMeasure.setPath(borderPath, false)
                        segmentPath.reset()
                        pathMeasure.getSegment(0f, pathMeasure.length * progress, segmentPath, true)
                        drawPath(segmentPath, color = ring, style = Stroke(width = strokePx, cap = StrokeCap.Round))
                    }
                }
            }
        }
    }
}
