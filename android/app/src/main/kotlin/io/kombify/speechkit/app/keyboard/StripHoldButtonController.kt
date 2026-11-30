package io.kombify.speechkit.app.keyboard

import android.animation.ValueAnimator
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.ColorFilter
import android.graphics.Paint
import android.graphics.Path
import android.graphics.PixelFormat
import android.graphics.RectF
import android.graphics.Typeface
import android.graphics.drawable.Drawable
import android.os.Handler
import android.os.Looper
import android.view.HapticFeedbackConstants
import android.view.MotionEvent
import android.view.View
import android.view.animation.LinearInterpolator
import kotlin.math.roundToInt

/**
 * Attaches short-tap (default mode) and 650 ms long-press (inverse mode) to
 * native strip `ImageButton`s in `R.id.pinned_keys`, rendering an animated
 * horizontal progress bar ("Ladebalken") with a crisp "Local mode" / "Cloud
 * mode" label to the **left** of the pinned buttons — never hidden under the
 * user's thumb.
 */
internal object StripHoldButtonController {

    private const val HOLD_DURATION_MS = 650L
    private const val FLASH_MS = 160L

    data class HoldTarget(
        val label: String,
        val isCloud: Boolean,
    )

    fun attach(
        view: View,
        stripHost: View,
        pinnedContainer: View,
        moreKey: View?,
        accentColor: Int,
        stripBgColor: Int,
        stripFgColor: Int,
        targetProvider: () -> HoldTarget,
        onShortTap: () -> Unit,
        onLongPress: () -> Unit,
    ) {
        val density = view.resources.displayMetrics.density
        val indicator = ensureIndicator(stripHost, density, accentColor, stripBgColor, stripFgColor)

        // Remove any legacy per-button overlay left from earlier versions.
        val legacy = view.getTag(io.kombify.speechkit.R.id.speechkit_hold_overlay_tag) as? Drawable
        if (legacy != null) {
            view.overlay.remove(legacy)
            view.setTag(io.kombify.speechkit.R.id.speechkit_hold_overlay_tag, null)
        }

        // Keep accessibility click support wired to the short-tap action.
        view.setOnClickListener { onShortTap() }
        view.setOnLongClickListener(null)
        view.isLongClickable = false

        val mainHandler = Handler(Looper.getMainLooper())
        var animator: ValueAnimator? = null
        var holdRunnable: Runnable? = null
        var active = false
        var triggered = false
        var flashClear: Runnable? = null

        fun updateIndicatorBounds() {
            val hostW = stripHost.width
            val hostH = stripHost.height
            if (hostW <= 0 || hostH <= 0) return
            val margin = (4f * density).roundToInt()
            val rightLimit = (pinnedContainer.left - margin).coerceAtMost(hostW - margin)
            val afterMore = ((moreKey?.takeIf { it.visibility == View.VISIBLE }?.right) ?: 0) + margin
            val minWidthPx = (132f * density).roundToInt()
            val leftEdge = if (rightLimit - afterMore >= minWidthPx) afterMore else margin
            val safeRight = rightLimit.coerceAtLeast(leftEdge + (64f * density).roundToInt()).coerceAtMost(hostW - margin)
            indicator.setBounds(leftEdge, 0, safeRight, hostH)
        }

        fun resetIndicator() {
            animator?.cancel()
            animator = null
            holdRunnable?.let { mainHandler.removeCallbacks(it) }
            holdRunnable = null
            flashClear?.let { mainHandler.removeCallbacks(it) }
            flashClear = null
            indicator.update(progress = 0f, visible = false, label = "", isCloud = false, completed = false)
        }

        fun completeHold(v: View, target: HoldTarget) {
            if (triggered) return
            triggered = true
            active = false
            v.isPressed = false
            v.performHapticFeedback(HapticFeedbackConstants.LONG_PRESS)
            updateIndicatorBounds()
            indicator.update(progress = 1f, visible = true, label = target.label, isCloud = target.isCloud, completed = true)
            val clear = Runnable {
                indicator.update(progress = 0f, visible = false, label = "", isCloud = false, completed = false)
            }
            flashClear = clear
            mainHandler.postDelayed(clear, FLASH_MS)
            onLongPress()
        }

        view.setOnTouchListener { v, event ->
            when (event.actionMasked) {
                MotionEvent.ACTION_DOWN -> {
                    resetIndicator()
                    active = true
                    triggered = false
                    v.isPressed = true
                    val target = targetProvider()
                    updateIndicatorBounds()
                    // Ask the animator itself, not the global setting: the process keeps the scale it
                    // started with, so after a settings change a zero-scale animator would finish at
                    // once and turn every tap into a hold.
                    val reducedMotion = !ValueAnimator.areAnimatorsEnabled()

                    if (reducedMotion) {
                        indicator.update(progress = 1f, visible = true, label = target.label, isCloud = target.isCloud, completed = false)
                        val fire = Runnable {
                            if (active) completeHold(v, target)
                        }
                        holdRunnable = fire
                        mainHandler.postDelayed(fire, HOLD_DURATION_MS)
                    } else {
                        indicator.update(progress = 0.04f, visible = true, label = target.label, isCloud = target.isCloud, completed = false)
                        animator = ValueAnimator.ofFloat(0.04f, 1f).apply {
                            duration = HOLD_DURATION_MS
                            interpolator = LinearInterpolator()
                            addUpdateListener { anim ->
                                if (!active) return@addUpdateListener
                                val value = anim.animatedValue as Float
                                updateIndicatorBounds()
                                indicator.update(
                                    progress = value,
                                    visible = true,
                                    label = target.label,
                                    isCloud = target.isCloud,
                                    completed = false,
                                )
                                if (value >= 1f && !triggered) {
                                    completeHold(v, target)
                                }
                            }
                            start()
                        }
                    }
                    true
                }

                MotionEvent.ACTION_MOVE -> {
                    if (active) {
                        val slop = 10f * density
                        val inside = event.x >= -slop && event.x <= v.width + slop &&
                            event.y >= -slop && event.y <= v.height + slop
                        if (!inside) {
                            active = false
                            v.isPressed = false
                            resetIndicator()
                        }
                    }
                    true
                }

                MotionEvent.ACTION_UP -> {
                    val wasShortTap = active && !triggered
                    active = false
                    v.isPressed = false
                    if (!triggered) resetIndicator()
                    if (wasShortTap) {
                        v.performClick()
                    }
                    true
                }

                MotionEvent.ACTION_CANCEL -> {
                    active = false
                    v.isPressed = false
                    if (!triggered) resetIndicator()
                    true
                }

                else -> false
            }
        }
    }

    private fun ensureIndicator(
        stripHost: View,
        density: Float,
        accentColor: Int,
        stripBgColor: Int,
        stripFgColor: Int,
    ): HoldProgressBarDrawable {
        val existing = stripHost.getTag(io.kombify.speechkit.R.id.speechkit_hold_overlay_tag) as? HoldProgressBarDrawable
        if (existing != null) {
            existing.updatePalette(accentColor, stripBgColor, stripFgColor)
            return existing
        }
        return HoldProgressBarDrawable(density, accentColor, stripBgColor, stripFgColor).also { drawable ->
            stripHost.setTag(io.kombify.speechkit.R.id.speechkit_hold_overlay_tag, drawable)
            stripHost.overlay.add(drawable)
        }
    }

    private class HoldProgressBarDrawable(
        private val density: Float,
        accentColor: Int,
        stripBgColor: Int,
        stripFgColor: Int,
    ) : Drawable() {

        private var progress = 0f
        private var visible = false
        private var label = ""
        private var isCloud = false
        private var completed = false

        private val maskPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply { style = Paint.Style.FILL }
        private val trackPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply { style = Paint.Style.FILL }
        private val fillPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply { style = Paint.Style.FILL }
        private val barPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply { style = Paint.Style.FILL }
        private val borderPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.STROKE
            strokeWidth = 1f * density
        }
        private val iconPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.STROKE
            strokeWidth = 1.65f * density
            strokeCap = Paint.Cap.ROUND
            strokeJoin = Paint.Join.ROUND
        }
        private val textPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            textSize = 12.5f * density
            typeface = Typeface.create(Typeface.DEFAULT, Typeface.BOLD)
            textAlign = Paint.Align.LEFT
        }

        private val pillRect = RectF()
        private val fillRect = RectF()
        private val barRect = RectF()
        private val clipPath = Path()
        private val iconPath = Path()

        init {
            updatePalette(accentColor, stripBgColor, stripFgColor)
        }

        fun updatePalette(accentColor: Int, stripBgColor: Int, stripFgColor: Int) {
            val opaqueBg = Color.argb(255, Color.red(stripBgColor), Color.green(stripBgColor), Color.blue(stripBgColor))
            maskPaint.color = opaqueBg
            trackPaint.color = Color.argb(30, Color.red(accentColor), Color.green(accentColor), Color.blue(accentColor))
            fillPaint.color = Color.argb(64, Color.red(accentColor), Color.green(accentColor), Color.blue(accentColor))
            barPaint.color = accentColor
            borderPaint.color = Color.argb(110, Color.red(accentColor), Color.green(accentColor), Color.blue(accentColor))
            iconPaint.color = accentColor
            textPaint.color = stripFgColor
        }

        fun update(progress: Float, visible: Boolean, label: String, isCloud: Boolean, completed: Boolean) {
            this.progress = progress.coerceIn(0f, 1f)
            this.visible = visible
            this.label = label
            this.isCloud = isCloud
            this.completed = completed
            invalidateSelf()
        }

        override fun draw(canvas: Canvas) {
            if (!visible || bounds.width() <= 0 || bounds.height() <= 0) return

            val vInset = 4f * density
            pillRect.set(
                bounds.left.toFloat(),
                bounds.top + vInset,
                bounds.right.toFloat(),
                bounds.bottom - vInset,
            )
            if (pillRect.width() <= 0f || pillRect.height() <= 0f) return
            val radius = (pillRect.height() * 0.34f).coerceIn(6f * density, 12f * density)

            // Mask underlying word suggestions cleanly while holding.
            canvas.drawRoundRect(pillRect, radius, radius, maskPaint)
            canvas.drawRoundRect(pillRect, radius, radius, trackPaint)

            // Clipped left-to-right progress fill + crisp bottom progress bar.
            canvas.save()
            clipPath.reset()
            clipPath.addRoundRect(pillRect, radius, radius, Path.Direction.CW)
            canvas.clipPath(clipPath)

            val fillRight = pillRect.left + pillRect.width() * progress
            fillRect.set(pillRect.left, pillRect.top, fillRight, pillRect.bottom)
            fillPaint.alpha = if (completed) 105 else 64
            canvas.drawRect(fillRect, fillPaint)

            val barHeight = 3.2f * density
            barRect.set(pillRect.left, pillRect.bottom - barHeight, fillRight, pillRect.bottom)
            canvas.drawRect(barRect, barPaint)
            canvas.restore()

            canvas.drawRoundRect(pillRect, radius, radius, borderPaint)

            // Centered vector icon + label inside the pill.
            val iconSize = 14f * density
            val gap = 6f * density
            val textWidth = textPaint.measureText(label)
            val totalWidth = iconSize + gap + textWidth
            val contentLeft = (pillRect.centerX() - totalWidth / 2f).coerceAtLeast(pillRect.left + 8f * density)
            val contentCenterY = pillRect.centerY() - 0.8f * density

            drawModeIcon(canvas, contentLeft, contentCenterY - iconSize / 2f, iconSize, isCloud)

            val fm = textPaint.fontMetrics
            val textBaseline = contentCenterY - (fm.ascent + fm.descent) / 2f
            canvas.drawText(label, contentLeft + iconSize + gap, textBaseline, textPaint)
        }

        private fun drawModeIcon(canvas: Canvas, x: Float, y: Float, size: Float, cloud: Boolean) {
            iconPath.reset()
            if (cloud) {
                // Crisp outline cloud matching the unified keyboard outline style.
                val w = size
                val h = size
                iconPath.moveTo(x + w * 0.28f, y + h * 0.76f)
                iconPath.lineTo(x + w * 0.76f, y + h * 0.76f)
                iconPath.cubicTo(
                    x + w * 0.94f, y + h * 0.76f,
                    x + w * 0.96f, y + h * 0.48f,
                    x + w * 0.77f, y + h * 0.45f,
                )
                iconPath.cubicTo(
                    x + w * 0.74f, y + h * 0.22f,
                    x + w * 0.42f, y + h * 0.18f,
                    x + w * 0.34f, y + h * 0.40f,
                )
                iconPath.cubicTo(
                    x + w * 0.14f, y + h * 0.42f,
                    x + w * 0.12f, y + h * 0.76f,
                    x + w * 0.28f, y + h * 0.76f,
                )
                canvas.drawPath(iconPath, iconPaint)
            } else {
                // Crisp outline padlock representing on-device local mode.
                val bodyTop = y + size * 0.44f
                val bodyRect = RectF(x + size * 0.18f, bodyTop, x + size * 0.82f, y + size * 0.88f)
                canvas.drawRoundRect(bodyRect, 2f * density, 2f * density, iconPaint)
                val shackle = RectF(x + size * 0.31f, y + size * 0.14f, x + size * 0.69f, y + size * 0.54f)
                canvas.drawArc(shackle, 180f, 180f, false, iconPaint)
            }
        }

        override fun setAlpha(alpha: Int) {
            textPaint.alpha = alpha
            invalidateSelf()
        }

        override fun setColorFilter(colorFilter: ColorFilter?) {
            textPaint.colorFilter = colorFilter
            invalidateSelf()
        }

        @Deprecated("Deprecated in Java")
        override fun getOpacity(): Int = PixelFormat.TRANSLUCENT
    }
}
