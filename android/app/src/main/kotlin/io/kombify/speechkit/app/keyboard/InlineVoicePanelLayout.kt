package io.kombify.speechkit.app.keyboard

import android.graphics.Rect
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.view.ViewTreeObserver
import android.widget.FrameLayout
import androidx.core.view.ViewCompat
import androidx.core.view.WindowInsetsCompat

/** One composition moves between the native shortcut slot and the full keyboard area. */
internal class InlineVoicePanelLayout(
    private val keys: View,
    private val strip: View,
    private val suggestions: View,
    private val container: FrameLayout,
    private val content: View,
    private val onCompactAvailabilityChanged: (Boolean) -> Unit,
) {
    private val originalParams = FrameLayout.LayoutParams(container.layoutParams as FrameLayout.LayoutParams)
    private val stripVisibility = strip.visibility
    private var baseHeight = keys.height.coerceAtLeast(1)
    private val originalAlpha = keys.alpha
    private val originalAccessibility = keys.importantForAccessibility
    private val originalClickable = container.isClickable
    private val panelPadding = intArrayOf(container.paddingLeft, container.paddingTop, container.paddingRight, container.paddingBottom)
    private val suggestionAlpha = suggestions.alpha
    private val suggestionAccessibility = suggestions.importantForAccessibility
    private val moreKey: View? = strip.findViewById(helium314.keyboard.latin.R.id.suggestions_strip_toolbar_key)
    private val pinnedKeys: View? = strip.findViewById(helium314.keyboard.latin.R.id.pinned_keys)
    private val moreKeyAlpha = moreKey?.alpha ?: 1f
    private val moreKeyAccessibility = moreKey?.importantForAccessibility ?: View.IMPORTANT_FOR_ACCESSIBILITY_AUTO
    private val pinnedKeysAlpha = pinnedKeys?.alpha ?: 1f
    private val pinnedKeysAccessibility = pinnedKeys?.importantForAccessibility ?: View.IMPORTANT_FOR_ACCESSIBILITY_AUTO
    private var compactAvailable: Boolean? = null
    private var compact = false
    private var fullStrip = false
    private var bounded = false
    private var closed = false
    private var initialized = false
    private val listener = ViewTreeObserver.OnGlobalLayoutListener { positionPanel() }

    init {
        keys.viewTreeObserver.addOnGlobalLayoutListener(listener)
        container.isClickable = true
    }

    fun show(compact: Boolean, bounded: Boolean, fullStrip: Boolean = false) {
        if (closed || (initialized && this.compact == compact && this.bounded == bounded && this.fullStrip == fullStrip)) return
        initialized = true
        this.compact = compact
        this.bounded = bounded
        this.fullStrip = fullStrip
        if (keys.height > 0) baseHeight = keys.height
        // LatinIME still measures the real frame for its touchable region.
        keys.visibility = if (compact || bounded) View.VISIBLE else View.INVISIBLE
        keys.alpha = if (!compact && bounded) 0f else originalAlpha
        keys.importantForAccessibility = if (!compact && bounded) View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS else originalAccessibility
        positionPanel()
        content.requestLayout()
    }

    private fun positionPanel() {
        if (closed) return
        if (keys.height > 0) baseHeight = keys.height
        val available = if (fullStrip) {
            strip.visibility == View.VISIBLE && strip.width > 0 && strip.height > 0
        } else {
            suggestions.visibility == View.VISIBLE && suggestions.width > 0
        }
        if (compactAvailable != available) {
            compactAvailable = available
            onCompactAvailabilityChanged(available)
        }
        // Toolbar-only mode has no free center slot. Let the host expand;
        // never cover or remove that mode's native shortcut scroller.
        if (compact && !available) {
            container.visibility = View.GONE
            return
        }
        container.visibility = View.VISIBLE
        strip.visibility = if (compact) View.VISIBLE else stripVisibility
        val hideStripChrome = compact && fullStrip
        suggestions.alpha = if (compact) 0f else suggestionAlpha
        suggestions.importantForAccessibility = if (compact) View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS else suggestionAccessibility
        moreKey?.alpha = if (hideStripChrome) 0f else moreKeyAlpha
        moreKey?.isEnabled = !hideStripChrome
        moreKey?.importantForAccessibility = if (hideStripChrome) View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS else moreKeyAccessibility
        pinnedKeys?.alpha = if (hideStripChrome) 0f else pinnedKeysAlpha
        pinnedKeys?.isEnabled = !hideStripChrome
        pinnedKeys?.importantForAccessibility = if (hideStripChrome) View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS else pinnedKeysAccessibility
        val insets = ViewCompat.getRootWindowInsets(container)
        val navInset = insets?.getInsets(WindowInsetsCompat.Type.navigationBars())?.bottom ?: 0
        val imeNavInset = insets?.getInsets(WindowInsetsCompat.Type.systemBars())?.bottom ?: 0
        val keyboardBottomPad = (keys.paddingBottom).coerceAtLeast(0)
        // Reserve space for both gesture pill and Android's IME dismiss/globe bar.
        val reservedBottom = maxOf(navInset, imeNavInset, keyboardBottomPad)
        val navigation = if (!compact && bounded) reservedBottom else 0
        val bottom = panelPadding[3] + navigation
        if (container.paddingBottom != bottom) container.setPadding(panelPadding[0], panelPadding[1], panelPadding[2], bottom)
        val next = FrameLayout.LayoutParams(originalParams)
        if (compact) {
            val parentGroup = container.parent as ViewGroup
            val stripBounds = Rect(0, 0, strip.width, strip.height)
            parentGroup.offsetDescendantRectToMyCoords(strip, stripBounds)
            if (fullStrip) {
                next.gravity = Gravity.TOP or Gravity.LEFT
                next.leftMargin = stripBounds.left
                next.topMargin = stripBounds.top
                next.width = stripBounds.width().coerceAtLeast(1)
                next.height = stripBounds.height().coerceAtLeast(1)
            } else {
                // Anchor between the native More button and Pinned shortcuts so typing
                // a character (and HeliBoard's animateLayoutChanges on suggestions_strip)
                // never shifts or cancels taps on the compact Opal controls.
                val leftEdge = moreKey?.takeIf { it.visibility == View.VISIBLE && it.width > 0 }?.let { view ->
                    val r = Rect(0, 0, view.width, view.height)
                    parentGroup.offsetDescendantRectToMyCoords(view, r)
                    r.right
                } ?: run {
                    val r = Rect(0, 0, suggestions.width, suggestions.height)
                    parentGroup.offsetDescendantRectToMyCoords(suggestions, r)
                    r.left
                }
                val rightEdge = pinnedKeys?.takeIf { it.visibility == View.VISIBLE && it.width > 0 }?.let { view ->
                    val r = Rect(0, 0, view.width, view.height)
                    parentGroup.offsetDescendantRectToMyCoords(view, r)
                    r.left
                } ?: run {
                    val r = Rect(0, 0, suggestions.width, suggestions.height)
                    parentGroup.offsetDescendantRectToMyCoords(suggestions, r)
                    r.right
                }
                val slotWidth = (rightEdge - leftEdge).coerceAtLeast(1)
                next.gravity = Gravity.TOP or Gravity.LEFT
                next.leftMargin = leftEdge
                next.topMargin = stripBounds.top
                next.width = slotWidth
                next.height = stripBounds.height().coerceAtLeast(1)
            }
        } else {
            next.gravity = Gravity.BOTTOM
            next.height = if (bounded) baseHeight else ViewGroup.LayoutParams.WRAP_CONTENT
        }
        val current = container.layoutParams as FrameLayout.LayoutParams
        if (current.width != next.width || current.height != next.height || current.gravity != next.gravity ||
            current.leftMargin != next.leftMargin || current.topMargin != next.topMargin) container.layoutParams = next
    }

    fun close() {
        closed = true
        if (keys.viewTreeObserver.isAlive) keys.viewTreeObserver.removeOnGlobalLayoutListener(listener)
        strip.visibility = stripVisibility
        suggestions.alpha = suggestionAlpha
        suggestions.importantForAccessibility = suggestionAccessibility
        moreKey?.alpha = moreKeyAlpha
        moreKey?.isEnabled = true
        moreKey?.importantForAccessibility = moreKeyAccessibility
        pinnedKeys?.alpha = pinnedKeysAlpha
        pinnedKeys?.isEnabled = true
        pinnedKeys?.importantForAccessibility = pinnedKeysAccessibility
        keys.visibility = View.VISIBLE
        keys.alpha = originalAlpha
        keys.importantForAccessibility = originalAccessibility
        container.isClickable = originalClickable
        container.setPadding(panelPadding[0], panelPadding[1], panelPadding[2], panelPadding[3])
        container.layoutParams = originalParams
    }
}
