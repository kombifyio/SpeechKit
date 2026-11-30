package io.kombify.speechkit.voiceui

import android.os.SystemClock
import android.view.View
import androidx.compose.foundation.Canvas
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.SideEffect
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.remember
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.CornerRadius
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalView
import kotlinx.coroutines.delay
import kotlin.math.PI
import kotlin.math.abs
import kotlin.math.sin

/**
 * Interactive audio-reactive voice wave placed directly beside [VoiceOpal] so
 * users always have unmistakable live feedback that SpeechKit is actively
 * listening (or speaking).
 *
 * Drawn entirely on a single GPU [Canvas] (zero layout-property animation) and
 * honours Android's reduced-motion setting ([opalMotionSuppressed]).
 */
@Composable
fun VoiceLiveWave(
    state: VoiceAuraState,
    level: Float,
    modifier: Modifier = Modifier,
    barCount: Int = 5,
    reduceMotion: Boolean = opalMotionSuppressed(),
) {
    val view = LocalView.current
    val tracker = remember { WaveLevelTracker() }
    val tick = remember { mutableLongStateOf(0L) }

    SideEffect {
        tracker.targetLevel = if (level.isFinite()) level.coerceIn(0f, 1f) else 0f
    }

    val active = state == VoiceAuraState.LISTENING ||
        state == VoiceAuraState.SPEAKING ||
        state == VoiceAuraState.CONNECTING ||
        state == VoiceAuraState.PROCESSING
    val animate = active && !reduceMotion

    LaunchedEffect(animate, view) {
        if (!animate) return@LaunchedEffect
        while (true) {
            if (view.isShown && view.windowVisibility == View.VISIBLE) {
                tick.longValue = SystemClock.uptimeMillis()
            }
            delay(if (view.isShown && view.windowVisibility == View.VISIBLE) 36L else 400L)
        }
    }

    val colors = remember(state) { waveColorsFor(state) }

    Canvas(modifier = modifier) {
        val nowMs = tick.longValue
        val smoothed = tracker.step(nowMs, reduced = !animate)
        val count = barCount.coerceAtLeast(3)
        val totalW = size.width
        val totalH = size.height
        if (totalW <= 0f || totalH <= 0f) return@Canvas

        val gap = (totalW / (count * 2.2f)).coerceAtLeast(2f)
        val barWidth = ((totalW - gap * (count - 1)) / count).coerceAtLeast(2.5f)
        val radius = barWidth / 2f
        val timeSec = if (animate) (nowMs % 60_000L) / 1000.0 else 0.0
        val brush = Brush.verticalGradient(colors = colors)

        for (i in 0 until count) {
            val normPos = if (count == 1) 0f else (i.toFloat() / (count - 1)) * 2f - 1f
            // Center-weighted silhouette so the middle bars rise tallest like a real voice wave.
            val envelope = (1f - 0.42f * abs(normPos)).coerceIn(0.45f, 1f)
            val fraction = when {
                !active -> 0.18f * envelope
                reduceMotion -> (0.28f + 0.55f * smoothed) * envelope
                state == VoiceAuraState.CONNECTING || state == VoiceAuraState.PROCESSING -> {
                    val ripple = (0.5 + 0.5 * sin(timeSec * 5.2 - i * 0.85)).toFloat()
                    (0.22f + 0.48f * ripple) * envelope
                }
                else -> {
                    // Clear living wave even in quiet pauses + vivid voice-driven swing while speaking.
                    val phase = i * 1.15 + (i % 2) * 0.6
                    val idleWave = (0.5 + 0.5 * sin(timeSec * 4.4 + phase)).toFloat()
                    val voiceWave = (0.62 + 0.38 * sin(timeSec * 11.5 + phase * 1.7 + PI * 0.25)).toFloat()
                    val base = 0.28f + 0.26f * idleWave
                    val dynamic = smoothed * 0.72f * voiceWave
                    ((base + dynamic) * envelope).coerceIn(0.22f, 1f)
                }
            }
            val barH = (totalH * fraction).coerceAtLeast(barWidth)
            val left = i * (barWidth + gap)
            val top = (totalH - barH) / 2f
            drawRoundRect(
                brush = brush,
                topLeft = Offset(left, top),
                size = Size(barWidth, barH),
                cornerRadius = CornerRadius(radius, radius),
            )
        }
    }
}

private class WaveLevelTracker {
    var targetLevel: Float = 0f
    private var smoothed: Float = 0f
    private var lastTick: Long = 0L

    fun step(nowMs: Long, reduced: Boolean): Float {
        if (reduced) {
            smoothed = targetLevel
            lastTick = nowMs
            return smoothed
        }
        val dt = if (lastTick == 0L) 0.036f else ((nowMs - lastTick) / 1000f).coerceIn(0.01f, 0.15f)
        lastTick = nowMs
        // Fast attack on speech onset, smooth natural release between syllables.
        val alpha = if (targetLevel > smoothed) {
            (1f - kotlin.math.exp((-dt / 0.055f).toDouble()).toFloat())
        } else {
            (1f - kotlin.math.exp((-dt / 0.15f).toDouble()).toFloat())
        }
        smoothed += (targetLevel - smoothed) * alpha.coerceIn(0.08f, 0.85f)
        return smoothed.coerceIn(0f, 1f)
    }
}

private fun waveColorsFor(state: VoiceAuraState): List<Color> = when (state) {
    VoiceAuraState.LISTENING -> listOf(Color(0xFF22D3EE), Color(0xFF0EA5E9), Color(0xFF14B8A6))
    VoiceAuraState.SPEAKING -> listOf(Color(0xFFA78BFA), Color(0xFF818CF8), Color(0xFF38BDF8))
    VoiceAuraState.CONNECTING,
    VoiceAuraState.PROCESSING,
    VoiceAuraState.RECOVERING,
    -> listOf(Color(0xFF38BDF8), Color(0xFF818CF8))
    VoiceAuraState.ERROR -> listOf(Color(0xFFF87171), Color(0xFFFB7185))
    else -> listOf(Color(0xFF94A3B8), Color(0xFF64748B))
}
