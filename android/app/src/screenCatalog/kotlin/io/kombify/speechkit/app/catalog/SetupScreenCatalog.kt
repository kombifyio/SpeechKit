package io.kombify.speechkit.app.catalog

import android.app.Application
import android.content.ComponentName
import androidx.activity.ComponentActivity
import androidx.activity.compose.LocalActivityResultRegistryOwner
import androidx.activity.result.ActivityResultRegistry
import androidx.activity.result.ActivityResultRegistryOwner
import androidx.activity.result.contract.ActivityResultContract
import androidx.compose.material3.Surface
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.ui.test.junit4.createComposeRule
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.onRoot
import androidx.compose.ui.test.performClick
import androidx.compose.ui.test.performScrollTo
import androidx.core.app.ActivityOptionsCompat
import com.github.takahirom.roborazzi.captureRoboImage
import io.kombify.speechkit.R
import io.kombify.speechkit.app.ui.onboarding.SpeechKitOnboardingFlow
import io.kombify.speechkit.app.ui.theme.SpeechKitTheme
import org.junit.Rule
import org.junit.Test
import org.junit.rules.ExternalResource
import org.junit.runner.RunWith
import org.robolectric.ParameterizedRobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.annotation.GraphicsMode
import java.io.File

/**
 * The setup a person sees on the first start of the app, for a local look:
 * rendered on the JVM with example values, next to the keyboard's own catalog.
 * It records pictures and asserts nothing.
 */
@RunWith(ParameterizedRobolectricTestRunner::class)
@GraphicsMode(GraphicsMode.Mode.NATIVE)
@Config(application = Application::class, sdk = [35], qualifiers = "w411dp-h891dp-xxhdpi")
class SetupScreenCatalog(private val screen: Screen, private val dark: Boolean) {

    /** One catalog entry: the setup step it opens and whether the microphone was refused for good. */
    class Screen(val id: String, val title: String, val step: Int, val refused: Boolean = false) {
        override fun toString() = id
    }

    @get:Rule(order = 0)
    val device = object : ExternalResource() {
        override fun before() {
            // An app's unit tests run on its own manifest, which does not name Compose's empty test activity.
            val app = RuntimeEnvironment.getApplication()
            shadowOf(app.packageManager)
                .addActivityIfNotPresent(ComponentName(app.packageName, ComponentActivity::class.java.name))
            System.getProperty("screenCatalog.qualifiers")?.takeIf(String::isNotEmpty)
                ?.let { RuntimeEnvironment.setQualifiers("+$it") }
        }
    }

    @get:Rule(order = 1)
    val compose = createComposeRule()

    @Test
    fun render() {
        compose.setContent {
            CompositionLocalProvider(LocalActivityResultRegistryOwner provides refusingAndroid) {
                SpeechKitTheme(darkTheme = dark) {
                    Surface { Setup() }
                }
            }
        }
        if (screen.refused) {
            val allow = RuntimeEnvironment.getApplication().getString(R.string.onboarding_mic_action)
            compose.onNodeWithText(allow).performScrollTo().performClick()
        }
        val name = "${screen.id}-${if (dark) "dark" else "light"}.png"
        compose.onRoot().captureRoboImage(File(outputDir, name).path)
    }

    @Composable
    private fun Setup() = SpeechKitOnboardingFlow(
        initialStep = screen.step,
        isKeyboardEnabled = true,
        isCloudConnected = false,
        onConnectCloud = {},
        onComplete = {},
    )

    companion object {
        private val outputDir = File(System.getProperty("screenCatalog.dir") ?: "build/screen-catalog")

        /** Answers every permission request like an Android that does not ask any more. */
        private val refusingAndroid = object : ActivityResultRegistryOwner {
            override val activityResultRegistry = object : ActivityResultRegistry() {
                override fun <I, O> onLaunch(
                    requestCode: Int,
                    contract: ActivityResultContract<I, O>,
                    input: I,
                    options: ActivityOptionsCompat?,
                ) {
                    dispatchResult(requestCode, false)
                }
            }
        }

        val screens = listOf(
            Screen("setup-start", "Setup: the first start asks for nothing", step = 0),
            Screen("setup-microphone", "Setup: what the microphone is for", step = 2),
            Screen("setup-microphone-refused", "Setup: after a lasting refusal", step = 2, refused = true),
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
