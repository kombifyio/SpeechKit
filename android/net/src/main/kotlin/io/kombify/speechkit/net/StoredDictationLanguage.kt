package io.kombify.speechkit.net

import android.content.Context

/**
 * Persisted dictation language preference chosen in SpeechKit Settings.
 *
 * Defaults to `"multi"` (automatic multilingual recognition). Stored in the
 * shared `speechkit_config` preferences so both the app Settings screen and
 * the keyboard / voice IME services read the exact same choice without showing
 * an inline language switcher inside the keyboard bar.
 */
object StoredDictationLanguage {
    const val DEFAULT_LANGUAGE = "multi"
    private const val KEY_DICTATION_LANGUAGE = "dictation_language"

    fun read(context: Context): String =
        context.getSharedPreferences(StoredServerProfile.PREFS_NAME, Context.MODE_PRIVATE)
            .getString(KEY_DICTATION_LANGUAGE, null)
            ?.trim()
            ?.ifEmpty { null }
            ?: DEFAULT_LANGUAGE

    fun write(context: Context, language: String) {
        val normalized = language.trim().ifEmpty { DEFAULT_LANGUAGE }
        context.getSharedPreferences(StoredServerProfile.PREFS_NAME, Context.MODE_PRIVATE)
            .edit()
            .putString(KEY_DICTATION_LANGUAGE, normalized)
            .apply()
    }
}
