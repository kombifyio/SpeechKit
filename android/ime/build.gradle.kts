import org.jetbrains.kotlin.gradle.dsl.JvmTarget

plugins {
    alias(libs.plugins.android.library)
    alias(libs.plugins.kotlin.compose)
    alias(libs.plugins.ksp)
    alias(libs.plugins.hilt)
}

android {
    namespace = "io.kombify.speechkit.ime"
    compileSdk = 37

    defaultConfig {
        minSdk = 26
        consumerProguardFiles("consumer-rules.pro")
    }

    buildFeatures {
        compose = true
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    // The keyboard screen catalog renders the panels on the JVM for a local
    // look (`mise run android:screens:serve`). It records pictures and
    // asserts nothing, so it lives apart from tests.
    sourceSets.getByName("test").kotlin.srcDir("src/screenCatalog/kotlin")
    testOptions.unitTests.isIncludeAndroidResources = true
}

dependencies {
    implementation(project(":core"))
    implementation(project(":domain"))
    implementation(project(":net"))
    implementation(project(":voice-ui-compose"))

    implementation(platform(libs.compose.bom))
    implementation(libs.compose.ui)
    implementation(libs.compose.material3)
    implementation(libs.compose.runtime)
    implementation(libs.compose.material.icons.extended)
    implementation(libs.compose.ui.tooling.preview)
    debugImplementation(libs.compose.ui.tooling)

    // Trampoline activity (permission request without a visible UI).
    implementation(libs.activity.ktx)

    implementation(libs.lifecycle.runtime)
    implementation(libs.coroutines.android)
    implementation(libs.hilt.android)
    ksp(libs.hilt.compiler)
    implementation(libs.timber)

    testImplementation(platform(libs.compose.bom))
    testImplementation(libs.compose.ui.test.junit4)
    testImplementation(libs.compose.ui.test.manifest)
    testImplementation(libs.robolectric)
    testImplementation(libs.roborazzi)
    testImplementation(libs.junit4)
}

// Renders only when asked: -PscreenCatalogDir=<dir> [-PscreenCatalogOnly=<id,...>]
// [-PscreenCatalogQualifiers=<resource qualifiers of the language>].
val screenCatalogDir = providers.gradleProperty("screenCatalogDir")
val screenCatalogOnly = providers.gradleProperty("screenCatalogOnly").orElse("")
val screenCatalogQualifiers = providers.gradleProperty("screenCatalogQualifiers").orElse("")
tasks.withType<Test>().configureEach {
    onlyIf { screenCatalogDir.isPresent }
    if (screenCatalogDir.isPresent) {
        filter.includeTestsMatching("io.kombify.speechkit.ime.catalog.*")
        systemProperty("screenCatalog.dir", file(screenCatalogDir.get()).absolutePath)
        systemProperty("screenCatalog.only", screenCatalogOnly.get())
        systemProperty("screenCatalog.qualifiers", screenCatalogQualifiers.get())
        systemProperty("roborazzi.test.record", "true")
        systemProperty("robolectric.pixelCopyRenderMode", "hardware")
        outputs.upToDateWhen { false }
    }
}

// Kotlin 2.4 turned the kotlinOptions DSL from deprecated into an error.
kotlin {
    compilerOptions {
        jvmTarget.set(JvmTarget.JVM_17)
    }
}
