import org.jetbrains.kotlin.gradle.dsl.JvmTarget

// The Android library of the bundle: SiloDirectClient, shunpike's Kotlin glue and gomobile's output in one AAR.
//
// scripts/build-aar.sh runs it and passes the two inputs:
//   -PsilodirectAar=FILE   gomobile's AAR of ./silodirect (scripts/build-android.sh writes it)
//   -PshunpikeGlue=DIR     shunpike's device/android folder, from the same shunpike version the Go side uses
//   -PsilodirectVersion=V  the version of the publication (default 0.0.0-dev)
//
// The Android plugin refuses a direct local .aar dependency when it builds an AAR, so the build unpacks gomobile's AAR:
// its classes.jar becomes a local JAR dependency, which the plugin packs into this AAR's libs/, and its jni/ folder is
// a generated jniLibs source, which becomes this AAR's jni/. The glue's Kotlin files join the main source set.

plugins {
    id("com.android.library")
    id("org.jetbrains.kotlin.android")
    `maven-publish`
}

val gomobileAar = providers.gradleProperty("silodirectAar")
val shunpikeGlue = providers.gradleProperty("shunpikeGlue")
val publishVersion = providers.gradleProperty("silodirectVersion").orElse("0.0.0-dev")
val gomobileDir = layout.buildDirectory.dir("gomobile")

val unpackGomobile = tasks.register<Sync>("unpackGomobile") {
    from(gomobileAar.map { zipTree(it) })
    into(gomobileDir)
}

// Every build step starts at preBuild, so the unpacked files exist before anything reads them.
tasks.matching { it.name == "preBuild" }.configureEach { dependsOn(unpackGomobile) }

android {
    namespace = "org.siloserver.direct"
    compileSdk = 36
    // Pinned to what GitHub's Ubuntu runner image holds, so a CI build installs nothing into the SDK.
    buildToolsVersion = "36.0.0"
    // From gradle.properties, which scripts/build-android.sh reads too, so gomobile and this build use one NDK.
    ndkVersion = providers.gradleProperty("silodirect.ndkVersion").get()

    defaultConfig {
        minSdk = 24
        testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner"
        // gomobile's own keep rules for the classes that its native library calls by name.
        consumerProguardFiles(gomobileDir.get().file("proguard.txt").asFile)
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    sourceSets.getByName("main") {
        shunpikeGlue.orNull?.let { java.srcDir(file(it)) }
        jniLibs.srcDir(gomobileDir.get().dir("jni").asFile)
    }

    publishing {
        singleVariant("release")
    }
}

kotlin {
    compilerOptions {
        jvmTarget.set(JvmTarget.JVM_17)
    }
}

dependencies {
    implementation(files(gomobileDir.get().file("classes.jar").asFile).builtBy(unpackGomobile))
    // Flow is in the public API.
    api("org.jetbrains.kotlinx:kotlinx-coroutines-core:1.10.2")

    androidTestImplementation("androidx.test:runner:1.7.0")
    androidTestImplementation("androidx.test.ext:junit:1.3.0")
}

afterEvaluate {
    publishing {
        publications {
            register<MavenPublication>("release") {
                groupId = "org.siloserver"
                artifactId = "direct-android"
                version = publishVersion.get()
                from(components["release"])
                pom {
                    name.set("Silo Direct for Android")
                    description.set("Carries Silo media over a Direct connection: SiloDirectClient over a Go library.")
                    url.set("https://github.com/Silo-Server/silo-direct")
                    licenses {
                        license {
                            name.set("BSD-3-Clause")
                            url.set("https://github.com/Silo-Server/silo-direct/blob/main/LICENSE")
                        }
                    }
                    scm {
                        url.set("https://github.com/Silo-Server/silo-direct")
                    }
                }
            }
        }
        repositories {
            // The publication format, written to a folder: the example app resolves the library from here.
            maven {
                name = "local"
                url = uri(layout.buildDirectory.dir("repo"))
            }
        }
    }
}
