package io.kombify.speechkit.app.keyboard

import android.content.Context
import androidx.annotation.DrawableRes
import androidx.annotation.StringRes
import io.kombify.speechkit.BuildConfig
import io.kombify.speechkit.R

/**
 * SpeechKit actions that can be pinned directly on the keyboard's top
 * suggestion strip alongside word predictions.
 *
 * Unpinned actions remain one tap away behind the top-left `>` button, while
 * any space not occupied by pinned icons stays available for word predictions.
 */
enum class KeyboardStripAction(
    val prefKey: String,
    @param:StringRes val labelRes: Int,
    @param:DrawableRes val iconRes: Int,
    val defaultPinned: Boolean,
) {
    TRANSCRIBE(
        prefKey = "pin_transcribe",
        labelRes = R.string.shortcut_transcribe,
        iconRes = R.drawable.ic_strip_transcribe,
        defaultPinned = true,
    ),
    VOICE_AGENT(
        prefKey = "pin_voice_agent",
        labelRes = R.string.shortcut_voice_agent,
        iconRes = R.drawable.ic_strip_voice_agent,
        defaultPinned = true,
    ),
    SUMMARIZE(
        prefKey = "pin_summarize",
        labelRes = R.string.speechkit_ime_shortcut_summarize,
        iconRes = R.drawable.ic_strip_summarize,
        defaultPinned = false,
    ),
    REWRITE(
        prefKey = "pin_rewrite",
        labelRes = R.string.speechkit_ime_shortcut_rewrite,
        iconRes = R.drawable.ic_strip_rewrite,
        defaultPinned = false,
    ),
    CORRECT(
        prefKey = "pin_correct",
        labelRes = R.string.speechkit_ime_shortcut_correct,
        iconRes = R.drawable.ic_strip_correct,
        defaultPinned = false,
    ),
    AUDIO_NOTE(
        prefKey = "pin_audio_note",
        labelRes = R.string.shortcut_transcribe_audio,
        iconRes = R.drawable.ic_strip_audio_note,
        defaultPinned = false,
    ),
    ANALYZE_SCREEN(
        prefKey = "pin_analyze_screen",
        labelRes = R.string.context_screen_action,
        iconRes = R.drawable.ic_strip_analyze_screen,
        defaultPinned = false,
    ),
    SETTINGS(
        prefKey = "pin_settings",
        labelRes = R.string.shortcut_speechkit_settings,
        iconRes = R.drawable.ic_strip_settings,
        defaultPinned = false,
    ),
}

object KeyboardStripPreferences {
    private const val PREFS_NAME = "speechkit_strip_actions"

    fun availableActions(): List<KeyboardStripAction> = buildList {
        add(KeyboardStripAction.TRANSCRIBE)
        add(KeyboardStripAction.VOICE_AGENT)
        if (BuildConfig.CONNECTION_SETUP_ENABLED && BuildConfig.HYBRID_ENABLED) {
            add(KeyboardStripAction.SUMMARIZE)
            add(KeyboardStripAction.REWRITE)
            add(KeyboardStripAction.CORRECT)
        }
        add(KeyboardStripAction.AUDIO_NOTE)
        if (BuildConfig.HYBRID_ENABLED && BuildConfig.CONTEXT_ACTIONS_ENABLED) {
            add(KeyboardStripAction.ANALYZE_SCREEN)
        }
        add(KeyboardStripAction.SETTINGS)
    }

    fun isPinned(context: Context, action: KeyboardStripAction): Boolean =
        context.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)
            .getBoolean(action.prefKey, action.defaultPinned)

    fun setPinned(context: Context, action: KeyboardStripAction, pinned: Boolean) {
        context.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)
            .edit()
            .putBoolean(action.prefKey, pinned)
            .apply()
    }
}
