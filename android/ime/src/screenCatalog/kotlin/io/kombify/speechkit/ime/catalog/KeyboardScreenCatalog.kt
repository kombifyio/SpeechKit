package io.kombify.speechkit.ime.catalog

import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import androidx.compose.ui.test.junit4.createComposeRule
import androidx.compose.ui.test.onRoot
import com.github.takahirom.roborazzi.captureRoboImage
import io.kombify.speechkit.ime.VoicePanelState
import io.kombify.speechkit.ime.ui.VoiceDictationOpalPanel
import io.kombify.speechkit.ime.ui.VoicePanelUi
import kotlinx.coroutines.flow.MutableStateFlow
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.ParameterizedRobolectricTestRunner
import org.robolectric.annotation.Config
import org.robolectric.annotation.GraphicsMode
import java.io.File

/**
 * Keyboard screen catalog for a local look: the dictation panels of the
 * keyboard in each state, rendered on the JVM (no emulator). It records
 * pictures and asserts nothing; `mise run android:screens:serve` shows them.
 */
@RunWith(ParameterizedRobolectricTestRunner::class)
@GraphicsMode(GraphicsMode.Mode.NATIVE)
@Config(sdk = [35], qualifiers = "w411dp-h891dp-xxhdpi")
class KeyboardScreenCatalog(private val screen: Screen, private val dark: Boolean) {

    /** One catalog entry: an id for the address and the panel it draws. */
    class Screen(val id: String, val title: String, val content: @Composable () -> Unit) {
        override fun toString() = id
    }

    @get:Rule
    val compose = createComposeRule()

    @Test
    fun render() {
        compose.setContent {
            MaterialTheme(colorScheme = if (dark) darkColorScheme() else lightColorScheme()) {
                screen.content()
            }
        }
        val name = "${screen.id}-${if (dark) "dark" else "light"}.png"
        compose.onRoot().captureRoboImage(File(outputDir, name).path)
    }

    companion object {
        private val outputDir = File(System.getProperty("screenCatalog.dir") ?: "build/screen-catalog")
        private val level = MutableStateFlow(0.42f)
        private val noop: () -> Unit = {}

        @Composable
        private fun panel(state: VoicePanelState) =
            VoicePanelUi(state, onMicToggle = noop, onRetry = noop, onSwitchKeyboard = noop, onStartAgent = noop)

        @Composable
        private fun opal(state: VoicePanelState, expanded: Boolean) = VoiceDictationOpalPanel(
            state = state,
            expanded = expanded,
            compactAvailable = true,
            inputLevelFlow = level,
            onExpandedChange = {},
            onMicToggle = noop,
            onRetry = noop,
            onSwitchKeyboard = noop,
            onStartAgent = noop,
            modifier = Modifier.fillMaxWidth(),
        )

        val screens = listOf(
            Screen("panel-opening", "Panel: right after the tap, session still opening") { panel(VoicePanelState.Connecting) },
            Screen("panel-listening", "Panel: listening") { panel(VoicePanelState.Listening("Hallo, ich")) },
            Screen("panel-finishing", "Panel: finishing") { panel(VoicePanelState.Finishing) },
            Screen("opal-opening", "Opal, expanded: right after the tap, session still opening") { opal(VoicePanelState.Connecting, true) },
            Screen("opal-listening", "Opal, expanded: listening") { opal(VoicePanelState.Listening("Hallo, ich"), true) },
            Screen("opal-compact-opening", "Opal, compact: right after the tap, session still opening") { opal(VoicePanelState.Connecting, false) },
            Screen("opal-finishing", "Opal, expanded: finishing") { opal(VoicePanelState.Finishing, true) },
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
