import org.jetbrains.kotlin.gradle.dsl.JvmTarget

// The example app: one player screen that walks the bundle's contract in order (Integration.kt).
//
// Build inputs, all Gradle properties:
//   -PsilodirectRepo=DIR      the Maven folder that holds org.siloserver:direct-android (scripts/build-aar.sh writes it)
//   -PsilodirectVersion=V     the bundle's version
//   -PexampleBaseUrl=URL      the server (a real app gets this from its sign-in)
//   -PexampleToken=TOKEN      the bearer token of a signed-in session (Silo refuses to enroll an API key)
//   -PexampleProfile=ID       the household profile that watches (GET /api/v2/profiles lists them)
//   -PexampleItem=ID          the item to play: one with an H.264 and AAC MP4 file, which this player claims to play

plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

fun property(name: String) = providers.gradleProperty(name).get()

android {
    namespace = "org.siloserver.example"
    compileSdk = 36
    buildToolsVersion = "36.0.0"

    defaultConfig {
        applicationId = "org.siloserver.example"
        minSdk = 24
        targetSdk = 36
        versionCode = 1
        versionName = "1"
        buildConfigField("String", "EXAMPLE_BASE_URL", "\"${property("exampleBaseUrl")}\"")
        buildConfigField("String", "EXAMPLE_TOKEN", "\"${property("exampleToken")}\"")
        buildConfigField("String", "EXAMPLE_PROFILE", "\"${property("exampleProfile")}\"")
        buildConfigField("String", "EXAMPLE_ITEM", "\"${property("exampleItem")}\"")
    }

    buildFeatures { buildConfig = true }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    // The bundle's native library is 16 KB aligned; do not repack it.
    packaging { jniLibs { useLegacyPackaging = false } }
}

kotlin { compilerOptions { jvmTarget.set(JvmTarget.JVM_17) } }

dependencies {
    implementation("org.siloserver:direct-android:${property("silodirectVersion")}")
    implementation("androidx.media3:media3-exoplayer:1.11.1")
    implementation("androidx.media3:media3-ui:1.11.1")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.10.2")
}
