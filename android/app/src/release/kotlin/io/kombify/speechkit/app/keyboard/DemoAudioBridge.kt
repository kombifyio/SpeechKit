package io.kombify.speechkit.app.keyboard

import android.content.Context
import io.kombify.speechkit.audio.AudioCapture
import io.kombify.speechkit.audio.MicAudioCapture

/** Release builds always use the real microphone and record nothing; see the debug variant. */
internal object DemoAudioBridge {
    fun capture(@Suppress("UNUSED_PARAMETER") context: Context): AudioCapture = MicAudioCapture()

    @Suppress("UNUSED_PARAMETER")
    fun tee(context: Context, pcm: ByteArray) = Unit
}
