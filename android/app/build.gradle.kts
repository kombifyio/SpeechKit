import java.net.HttpURLConnection
import java.net.URI
import java.security.MessageDigest
import java.io.FileInputStream
import java.util.Properties
import org.jetbrains.kotlin.gradle.dsl.JvmTarget
import com.android.build.api.variant.ResValue

plugins {
    alias(libs.plugins.android.application)
    alias(libs.plugins.kotlin.compose)
    alias(libs.plugins.ksp)
    alias(libs.plugins.hilt)
    id("io.sentry.android.gradle") version "6.27.0"
}

/**
 * A build-time value from a Gradle property or an environment variable, empty
 * when neither is set. CI passes these for the tester lane; a developer build
 * gets nothing and falls back to the on-device tier.
 */
fun speechKitBuildValue(property: String, environment: String): String =
    (providers.gradleProperty(property).orNull ?: System.getenv(environment) ?: "")
        .trim()
        .replace("\\", "\\\\")
        .replace("\"", "\\\"")

android {
    namespace = "io.kombify.speechkit"
    compileSdk = 37

    defaultConfig {
        applicationId = "io.kombify.speechkit"
        minSdk = 26
        targetSdk = 36
        versionCode = 8418
        versionName = "0.84.18"
        testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner"
        val hybridEnabled = !speechKitBuildValue("speechkitHybridEnabled", "SPEECHKIT_HYBRID_ENABLED").equals("false", ignoreCase = true)
        val firebaseCloud = speechKitBuildValue("speechkitFirebaseAllowCloud", "SPEECHKIT_FIREBASE_ALLOW_CLOUD").equals("true", ignoreCase = true)
        buildConfigField("boolean", "HYBRID_ENABLED", hybridEnabled.toString())
        val contextActions = hybridEnabled && !speechKitBuildValue("speechkitContextActionsEnabled", "SPEECHKIT_CONTEXT_ACTIONS_ENABLED").equals("false", ignoreCase = true)
        buildConfigField("boolean", "CONTEXT_ACTIONS_ENABLED", contextActions.toString())
        manifestPlaceholders["contextActionsEnabled"] = contextActions.toString()
        buildConfigField("boolean", "CONNECTION_SETUP_ENABLED",
            (!speechKitBuildValue("speechkitConnectionSetupEnabled", "SPEECHKIT_CONNECTION_SETUP_ENABLED").equals("false", ignoreCase = true)).toString())
        // Public OAuth application identifier; credentials are obtained only after explicit Connect.
        buildConfigField("String", "CLOUD_AUTH_CLIENT_ID",
            "\"" + speechKitBuildValue("speechkit.cloudAuthClientId", "SPEECHKIT_CLOUD_AUTH_CLIENT_ID") + "\"")
        buildConfigField("boolean", "VOICE_AGENT_OPAL_ENABLED",
            (!speechKitBuildValue("speechkitVoiceAgentOpalEnabled", "SPEECHKIT_VOICE_AGENT_OPAL_ENABLED").equals("false", ignoreCase = true)).toString())
        buildConfigField("boolean", "FIREBASE_CLOUD_ENABLED", firebaseCloud.toString())
        for ((field, names) in mapOf(
            "FIREBASE_APPLICATION_ID" to ("speechkitFirebaseApplicationId" to "SPEECHKIT_FIREBASE_APPLICATION_ID"),
            "FIREBASE_PROJECT_ID" to ("speechkitFirebaseProjectId" to "SPEECHKIT_FIREBASE_PROJECT_ID"),
            "FIREBASE_API_KEY" to ("speechkitFirebaseApiKey" to "SPEECHKIT_FIREBASE_API_KEY"),
            "FIREBASE_CLOUD_MODEL" to ("speechkitFirebaseCloudModel" to "SPEECHKIT_FIREBASE_CLOUD_MODEL"),
        )) buildConfigField("String", field, "\"" + speechKitBuildValue(names.first, names.second) + "\"")
        // An OSS installation has no admitted hosted media origin.
        buildConfigField("String", "HOSTED_VOICE_ORIGIN", "\"\"")
    }

    // Lint findings that predate the android-pr gate live in the baseline;
    // anything new fails the build. Fixing a baselined finding and running
    // `./gradlew :app:updateLintBaseline` shrinks it.
    lint {
        baseline = file("lint-baseline.xml")
    }

    // Release signing identity.
    //
    // This exists for speechkit.coinstall.v1: Companion pins the SHA-256 of
    // the certificate that signs THIS app and refuses any other caller. With
    // no release signingConfig, assembleRelease produced an unsigned APK and
    // every tester build fell back to a per-machine debug key, so no stable
    // fingerprint existed to pin and the cloud handshake could never succeed.
    //
    // The keystore is never committed: signing/keystore.properties is
    // gitignored and supplied locally or by CI. Without it the release build
    // falls back to debug signing so an ordinary checkout still builds — that
    // fallback is fine for compiling and wrong for distribution, which is why
    // the coinstall pin is what actually gates the cloud path.
    signingConfigs {
        create("release") {
            val propsFile = file("signing/keystore.properties")
            if (propsFile.exists()) {
                val props = Properties()
                FileInputStream(propsFile).use { props.load(it) }
                storeFile = file(props.getProperty("storeFile"))
                storePassword = props.getProperty("storePassword")
                keyAlias = props.getProperty("keyAlias")
                keyPassword = props.getProperty("keyPassword")
            }
        }
    }

    buildTypes {
        debug {
            // Debug only: a privately distributed test build may carry a registered
            // App Check debug token from the build environment, never from source.
            // Firebase ignores this resource in non-debuggable builds; release never sets it.
            val appCheckDebugToken = (providers.gradleProperty("speechkitAppCheckDebugToken").orNull
                ?: System.getenv("SPEECHKIT_APP_CHECK_DEBUG_TOKEN") ?: "").trim()
            if (appCheckDebugToken.isNotEmpty()) {
                require(appCheckDebugToken.matches(Regex("[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}"))) {
                    "The App Check debug token must be a UUID"
                }
                resValue("string", "firebase_app_check_debug_token", appCheckDebugToken)
            }
        }
        release {
            isMinifyEnabled = true
            proguardFiles(
                getDefaultProguardFile("proguard-android-optimize.txt"),
                "proguard-rules.pro"
            )
            signingConfig = if (file("signing/keystore.properties").exists()) {
                signingConfigs.getByName("release")
            } else {
                signingConfigs.getByName("debug")
            }
        }
    }

    flavorDimensions += "distribution"
    productFlavors {
        create("oss") {
            dimension = "distribution"
            applicationIdSuffix = ".oss"
            versionNameSuffix = "-oss"
        }
        create("kombify") {
            dimension = "distribution"
            // Company reporting is compiled only into the managed flavor and
            // activated only by the Firebase delivery job.
            val sentryEnabled = speechKitBuildValue("speechkitSentryEnabled", "SPEECHKIT_SENTRY_ENABLED") == "true"
            val sentryDsn = speechKitBuildValue("speechkitSentryDsn", "SPEECHKIT_SENTRY_DSN")
            val sentryRelease = speechKitBuildValue("speechkitSentryRelease", "SPEECHKIT_SENTRY_RELEASE")
            val sentryEnvironment = speechKitBuildValue("speechkitSentryEnvironment", "SPEECHKIT_SENTRY_ENVIRONMENT")
            if (sentryEnabled) {
                require(sentryDsn.matches(Regex("https://[0-9a-f]{32}@o[0-9]+\\.ingest\\.de\\.sentry\\.io/4512500311523408"))) { "Managed Sentry requires an EU DSN" }
                require(sentryRelease.matches(Regex("[a-f0-9]{40}"))) { "Managed Sentry requires the full source SHA" }
                require(sentryEnvironment in setOf("dev", "preview", "prod")) { "Managed Sentry requires a known environment" }
            }
            buildConfigField("boolean", "SENTRY_ENABLED", sentryEnabled.toString())
            buildConfigField("String", "SENTRY_DSN", "\"$sentryDsn\"")
            buildConfigField("String", "SENTRY_RELEASE", "\"$sentryRelease\"")
            buildConfigField("String", "SENTRY_ENVIRONMENT", "\"$sentryEnvironment\"")
            proguardFile("src/kombify/proguard-rules.pro")
            // Distribution authority, never accepted from a Binder request.
            buildConfigField("String", "HOSTED_VOICE_ORIGIN",
                "\"" + speechKitBuildValue("speechkit.hostedVoiceOrigin", "SPEECHKIT_HOSTED_VOICE_ORIGIN") + "\"")

            // A connection the build can ship so a tester install exercises
            // every mode without pairing anything first. Both default to
            // empty: nothing is committed, the oss flavor never sees them,
            // and a developer build behaves exactly as before.
            //
            // Read this for what it is - a token inside an APK is not a
            // secret. Anyone holding the artifact can read it out, and
            // android/app/src ships as GPL corresponding source, so a value
            // hardcoded here would land in the public mirror as well. Pass
            // one only for a closed tester lane, keep it scoped and
            // revocable, and never set it for a public release.
            buildConfigField(
                "String",
                "DEFAULT_SERVER_URL",
                "\"" + speechKitBuildValue("speechkit.defaultServerUrl", "SPEECHKIT_DEFAULT_SERVER_URL") + "\"",
            )
            buildConfigField(
                "String",
                "DEFAULT_SERVER_TOKEN",
                "\"" + speechKitBuildValue("speechkit.defaultServerToken", "SPEECHKIT_DEFAULT_SERVER_TOKEN") + "\"",
            )
        }
    }

    // Without an NDK the packaging step cannot find llvm-strip and logs
    // "Unable to strip library ... Packaging it as is" for every native
    // library -- ONNX Runtime and the keyboard's dictionary engine alike.
    // Matches the version the :heliboard module builds against.
    ndkVersion = "28.0.13004108"

    buildFeatures {
        compose = true
        buildConfig = true
        resValues = true
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    // The setup screens in the keyboard's screen catalog (`mise run
    // android:screens:serve`): pictures on the JVM, no assertions.
    sourceSets.getByName("test").kotlin.srcDir("src/screenCatalog/kotlin")
    testOptions.unitTests.isIncludeAndroidResources = true
}

// Renders only when asked, with the properties :ime takes.
val screenCatalogDir = providers.gradleProperty("screenCatalogDir")
val screenCatalogOnly = providers.gradleProperty("screenCatalogOnly").orElse("")
val screenCatalogQualifiers = providers.gradleProperty("screenCatalogQualifiers").orElse("")
tasks.withType<Test>().configureEach {
    onlyIf { screenCatalogDir.isPresent }
    if (screenCatalogDir.isPresent) {
        filter.includeTestsMatching("io.kombify.speechkit.app.catalog.*")
        systemProperty("screenCatalog.dir", file(screenCatalogDir.get()).absolutePath)
        systemProperty("screenCatalog.only", screenCatalogOnly.get())
        systemProperty("screenCatalog.qualifiers", screenCatalogQualifiers.get())
        systemProperty("roborazzi.test.record", "true")
        systemProperty("robolectric.pixelCopyRenderMode", "hardware")
        outputs.upToDateWhen { false }
    }
}

// Generate a mapping identifier without auto-upload, instrumentation or SDK installation.
sentry {
    ignoredFlavors.set(setOf("oss"))
    includeProguardMapping.set(true)
    autoUploadProguardMapping.set(false)
    uploadNativeSymbols.set(false)
    autoUploadNativeSymbols.set(false)
    includeNativeSources.set(false)
    includeSourceContext.set(false)
    includeDependenciesReport.set(false)
    telemetry.set(false)
    autoInstallation { enabled.set(false) }
    tracingInstrumentation {
        enabled.set(false)
        logcat { enabled.set(false) }
    }
}
// Sentry's UUID task finalizes Compose mapping, while packaging consumes the
// UUID. Make the mapping a package input so Gradle schedules it before the
// assemble finalizer; the collection is empty for non-minified variants.
tasks.configureEach {
    val match = Regex("package(Kombify(?:Debug|Release))").matchEntire(name)
    if (match != null) {
        val composeMapping = "merge${match.groupValues[1]}ComposeMapping"
        if (composeMapping in tasks.names) dependsOn(tasks.named(composeMapping))
    }
}
// HeliBoard uses these resources for both provider registration and URI
// creation. Keep the managed flavor's historical authorities for upgrades;
// namespace OSS by the final application ID, including any debug suffix.
androidComponents {
    onVariants(selector().withFlavor("distribution" to "oss")) { variant ->
        for ((name, suffix) in mapOf(
            "clipboard_provider_authority" to "clipprovider",
            "gesture_data_provider_authority" to "provider",
        )) {
            variant.resValues.put(
                variant.makeResValueKey("string", name),
                variant.applicationId.map { applicationId -> ResValue("$applicationId.$suffix", null) },
            )
        }
    }
}

// sherpa-onnx, the runtime of the on-device neural voices (io.kombify.speechkit.app.voice). The release's
// "static-link-onnxruntime" AAR carries ONNX Runtime inside libsherpa-onnx-jni.so: the other flavour ships its own
// libonnxruntime.so, which would collide with the one Java ONNX Runtime (Silero VAD, :core) brings. It is not on
// Maven Central, so the build fetches it from the pinned GitHub release into the build directory, checks the
// SHA-256 and drops the ABIs this app does not ship (the Phonon engine builds arm64-v8a and x86_64 only; the 32-bit
// and x86 libraries would add 48 MB and an x86 libonnxruntime.so that clashes with Java ONNX Runtime's). The binary
// is never committed. It is a file dependency, which a library module cannot publish: that is why the voice lives
// in this module and :assistant only sees the NeuralReplyVoice interface.
//
// The version is pinned to 1.13.8, the runtime the desktop sidecar speaks with (sherpa-onnx-go v1.13.8). It is not the
// newest release on purpose: sherpa-onnx v2.0.0 dropped the espeak-ng frontend, and the Piper voices are phoneme
// models - without the frontend they cannot turn text into token IDs at all ("phoneme_codepoints is empty, no
// lexicon, and no frontend available"). Since v2.0.0 a text-to-phoneme conversion needs an external phonemizer and a
// lexicon, which the shipped voices do not carry. 1.13.8 still phonemizes with espeak-ng from the voice archive's
// espeak-ng-data, so the phone speaks exactly like the desktop.
val sherpaOnnxVersion = "1.13.8"
val sherpaOnnxAarSha256 = "b22c3fc1b6a45666d28892bb2f7694beeb77a8362d7ebd77c1a5431ec9435471"
val sherpaOnnxDir = layout.buildDirectory.dir("sherpa-onnx")

fun sha256Of(file: File): String {
    val digest = MessageDigest.getInstance("SHA-256")
    file.inputStream().use { input ->
        val buffer = ByteArray(1 shl 16)
        while (true) {
            val n = input.read(buffer)
            if (n < 0) break
            digest.update(buffer, 0, n)
        }
    }
    return digest.digest().joinToString("") { "%02x".format(it) }
}

val fetchSherpaOnnxAar = tasks.register("fetchSherpaOnnxAar") {
    description = "Downloads sherpa-onnx $sherpaOnnxVersion (static-link-onnxruntime AAR) and checks its SHA-256"
    val target = sherpaOnnxDir.map { it.file("upstream/sherpa-onnx-static-link-onnxruntime-$sherpaOnnxVersion.aar").asFile }
    val url = "https://github.com/k2-fsa/sherpa-onnx/releases/download/v$sherpaOnnxVersion/" +
        "sherpa-onnx-static-link-onnxruntime-$sherpaOnnxVersion.aar"
    inputs.property("sha256", sherpaOnnxAarSha256)
    outputs.file(target)
    outputs.upToDateWhen { target.get().isFile && sha256Of(target.get()) == sherpaOnnxAarSha256 }
    doLast {
        val out = target.get()
        out.parentFile.mkdirs()
        val partial = File(out.parentFile, out.name + ".partial")
        val connection = URI(url).toURL().openConnection() as HttpURLConnection
        connection.instanceFollowRedirects = true
        connection.connectTimeout = 30_000
        connection.readTimeout = 60_000
        if (connection.responseCode != 200) {
            throw GradleException("sherpa-onnx download failed: HTTP ${connection.responseCode} for $url")
        }
        connection.inputStream.use { input -> partial.outputStream().use { input.copyTo(it) } }
        val got = sha256Of(partial)
        if (got != sherpaOnnxAarSha256) {
            partial.delete()
            throw GradleException("sherpa-onnx AAR failed verification: SHA-256 $got, expected $sherpaOnnxAarSha256")
        }
        if (out.exists()) out.delete()
        if (!partial.renameTo(out)) throw GradleException("could not install $out")
    }
}

val trimSherpaOnnxAar = tasks.register<Zip>("trimSherpaOnnxAar") {
    description = "Repackages the sherpa-onnx AAR with only the ABIs the app ships"
    dependsOn(fetchSherpaOnnxAar)
    from(zipTree(sherpaOnnxDir.map { it.file("upstream/sherpa-onnx-static-link-onnxruntime-$sherpaOnnxVersion.aar") })) {
        exclude("jni/armeabi-v7a/**", "jni/x86/**")
    }
    destinationDirectory.set(sherpaOnnxDir.map { it.dir("trimmed") })
    archiveFileName.set("sherpa-onnx-static-link-onnxruntime-$sherpaOnnxVersion.aar")
    isPreserveFileTimestamps = false
    isReproducibleFileOrder = true
}

dependencies {
    implementation(project(":core"))
    implementation(project(":hybrid"))
    implementation(project(":domain"))
    implementation(project(":assistant"))
    // Manifest merger lifts the voice IME service (`android.view.InputMethod`)
    // from :ime's library manifest into this APK — an IME only exists for the
    // system if it ships inside an installed application.
    implementation(project(":ime"))
    implementation(project(":net"))
    implementation(project(":coinstall"))
    implementation(project(":voice-ui-compose"))
    // On-device neural voices: the sherpa-onnx runtime (fetched above) and bzip2/tar for the voice archives.
    implementation(files(trimSherpaOnnxAar.flatMap { it.archiveFile }))
    implementation(libs.commons.compress)
    // The HeliBoard keyboard. GPL-3.0: linking it puts this APK under GPL-3.0
    // as a whole, so no proprietary Kombify code may enter here. Companion
    // integration stays IPC-only. See android/HELIBOARD.md.
    implementation(project(":heliboard"))

    // Compose
    implementation(platform(libs.compose.bom))
    implementation(libs.compose.ui)
    implementation(libs.compose.ui.graphics)
    implementation(libs.compose.material3)
    implementation(libs.compose.material.icons.extended)
    implementation(libs.compose.ui.tooling.preview)
    debugImplementation(libs.compose.ui.tooling)
    implementation(libs.activity.compose)

    // Navigation
    implementation(libs.navigation.compose)
    implementation(libs.hilt.navigation.compose)

    // Lifecycle
    implementation(libs.lifecycle.runtime)
    implementation(libs.lifecycle.viewmodel)
    implementation(libs.lifecycle.viewmodel.compose)

    // DI
    implementation(libs.hilt.android)
    ksp(libs.hilt.compiler)

    // The public OSS artifact carries no company telemetry SDK.
    add("kombifyImplementation", libs.sentry.android.core)
    add("kombifyImplementation", libs.okhttp)

    // Logging
    implementation(libs.timber)

    // Screen catalog
    testImplementation(platform(libs.compose.bom))
    testImplementation(libs.compose.ui.test.junit4)
    testImplementation(libs.compose.ui.test.manifest)
    testImplementation(libs.robolectric)
    testImplementation(libs.roborazzi)
    testImplementation(libs.junit4)

    // Testing
    androidTestImplementation(platform(libs.compose.bom))
    androidTestImplementation("androidx.compose.ui:ui-test-junit4")
    androidTestImplementation(libs.androidx.test.runner)
    androidTestImplementation(libs.espresso.core)
    // Firebase discovers the test-secret component from the target app manifest.
    debugImplementation("com.google.firebase:firebase-appcheck-debug-testing:20.1.0")
}

// Kotlin 2.4 turned the kotlinOptions DSL from deprecated into an error.
kotlin {
    compilerOptions {
        jvmTarget.set(JvmTarget.JVM_17)
    }
}
