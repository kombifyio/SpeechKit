package io.kombify.speechkit.app.debug

import android.os.Bundle
import androidx.annotation.Keep
import com.google.firebase.appcheck.debug.InternalDebugSecretProvider
import com.google.firebase.components.Component
import com.google.firebase.components.ComponentRegistrar

/**
 * Safe replacement for `firebase-appcheck-debug-testing`'s registrar.
 *
 * The upstream registrar calls `InstrumentationRegistry.getArguments()` without
 * checking whether instrumentation is active, which throws `IllegalStateException`
 * on every interactive debug launch. Returning `null` outside instrumentation
 * lets `DebugAppCheckProvider` fall back to its normal persisted debug secret
 * while instrumentation tests still supply `firebaseAppCheckDebugSecret`.
 */
@Keep
class SafeDebugAppCheckRegistrar : ComponentRegistrar {
    override fun getComponents(): List<Component<*>> = listOf(
        Component.builder(InternalDebugSecretProvider::class.java)
            .name("speechkit-safe-debug-app-check")
            .factory {
                InternalDebugSecretProvider {
                    runCatching {
                        val registry = Class.forName("androidx.test.platform.app.InstrumentationRegistry")
                        val args = registry.getMethod("getArguments").invoke(null) as? Bundle
                        args?.getString("firebaseAppCheckDebugSecret")
                    }.getOrNull()
                }
            }
            .build(),
    )
}
