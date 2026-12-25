package io.kombify.speechkit.ime.catalog

import android.content.Context
import android.content.pm.PackageManager
import com.github.takahirom.roborazzi.ExperimentalRoborazziApi
import com.github.takahirom.roborazzi.captureScreenRoboImage
import io.kombify.speechkit.ime.MicPermissionTrampolineActivity
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.ParameterizedRobolectricTestRunner
import org.robolectric.Robolectric
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.GraphicsMode
import org.robolectric.shadows.ShadowLooper
import java.io.File

/**
 * The dialogs with which the keyboard asks for the microphone, for a local
 * look: the real activity on the JVM, with Android's answer played in. It
 * records pictures and asserts nothing.
 */
@OptIn(ExperimentalRoborazziApi::class)
@RunWith(ParameterizedRobolectricTestRunner::class)
@GraphicsMode(GraphicsMode.Mode.NATIVE)
@Config(sdk = [35], qualifiers = "w411dp-h891dp-xxhdpi")
class MicrophoneDialogCatalog(private val screen: Screen, private val dark: Boolean) {

    /** One catalog entry: a tap on the microphone before or after a lasting refusal. */
    class Screen(val id: String, val title: String, val refused: Boolean = false) {
        override fun toString() = id
    }

    @Test
    fun render() {
        System.getProperty("screenCatalog.qualifiers")?.takeIf(String::isNotEmpty)
            ?.let { RuntimeEnvironment.setQualifiers("+$it") }
        RuntimeEnvironment.setQualifiers(if (dark) "+night" else "+notnight")
        if (screen.refused) {
            // What an earlier tap left behind (MicPermissionRefusal).
            RuntimeEnvironment.getApplication().getSharedPreferences("speechkit_microphone", Context.MODE_PRIVATE)
                .edit().putBoolean("refused_for_good", true).commit()
        }
        val activity = Robolectric.buildActivity(MicPermissionTrampolineActivity::class.java).setup().get()
        ShadowLooper.idleMainLooper()
        if (screen.refused) {
            val request = shadowOf(activity).lastRequestedPermission
            activity.onRequestPermissionsResult(
                request.requestCode, request.requestedPermissions, intArrayOf(PackageManager.PERMISSION_DENIED),
            )
            ShadowLooper.idleMainLooper()
        }
        captureScreenRoboImage(File(outputDir, "${screen.id}-${if (dark) "dark" else "light"}.png").path)
    }

    companion object {
        private val outputDir = File(System.getProperty("screenCatalog.dir") ?: "build/screen-catalog")

        val screens = listOf(
            Screen("microphone-explained", "Keyboard: what the microphone is for, before Android asks"),
            Screen("microphone-refused", "Keyboard: the one dialog of a tap after a lasting refusal", refused = true),
        )

        @JvmStatic
        @ParameterizedRobolectricTestRunner.Parameters(name = "{0}-dark={1}")
        fun parameters(): List<Array<Any>> {
            val only = (System.getProperty("screenCatalog.only") ?: "").split(',').map(String::trim).filter(String::isNotEmpty).toSet()
            return screens.filter { only.isEmpty() || it.id in only }
                .flatMap { listOf(arrayOf<Any>(it, false), arrayOf<Any>(it, true)) }
        }
    }
}
