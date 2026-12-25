#!/usr/bin/env bash
# Builds a throwaway Android app that depends on org.siloserver:direct-android the way an app does, with Gradle's dependency
# verification on for it, and checks that the APK carries the native library for each ABI.
#
# Usage: scripts/check-android-consumer.sh OUT_DIR maven REPO VERSION
#        scripts/check-android-consumer.sh OUT_DIR release BASE VERSION
#   OUT_DIR  receives the app's project and its build
#   maven    REPO is a Maven repository, a folder (scripts/build-aar.sh writes one to its repo/) or a URL
#   release  BASE is where a GitHub release serves its files: https://github.com/Silo-Server/silo-direct/releases/download
#            for a published release, or a folder laid out the same way (BASE/vVERSION/direct-android-VERSION.aar, .module and
#            .pom) to check one before it is published. Gradle reads it as an Ivy repository with this pattern, and takes the
#            dependencies from the Gradle module file, so no Maven repository needs to host the release
#   VERSION  the bundle's version
#
# The verification metadata pins the AAR and the module file to the SHA-256 of the files the check finds in REPO or BASE
# (Gradle verifies both and reads the POM only when there is no module file); every other dependency is trusted, so the
# check proves those two checksums are the ones an app pins. It also checks that the AAR carries the notices (LICENSE and
# THIRD_PARTY_NOTICES.txt under assets/silo-direct/) equal to the checkout's. Needs a JDK, the Android SDK (ANDROID_HOME) with platform 36
# and build tools 36.0.0, and Gradle's distribution and plugins over the network.
set -euo pipefail

usage="usage: check-android-consumer.sh OUT_DIR maven|release REPO VERSION"
out=${1:?$usage}
kind=${2:?$usage}
repo=${3:?$usage}
version=${4:?$usage}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)

artifact=direct-android-$version
case $kind in
maven) path=org/siloserver/direct-android/$version ;;
release) path=v$version ;;
*)
	echo "FAIL check-android-consumer: the kind is maven or release, not $kind" >&2
	exit 2
	;;
esac
# A folder becomes a file:// URL; Gradle takes either.
case $repo in
*://*) url=${repo%/} ;;
*) url=file://$(cd "$repo" && pwd) ;;
esac
# The values go into Kotlin and XML string literals below.
for value in "$url" "$version"; do
	[[ $value != *[\"\\\$\<\>\&]* ]] || {
		echo "FAIL check-android-consumer: a quote, backslash, \$, < > or & would break the build files: $value" >&2
		exit 1
	}
done

echo "-- the checksums an app pins, from $url/$path"
sha256_of() {
	local file=$out/fetched/$1
	curl --fail --silent --show-error --location --retry 3 --output "$file" "$url/$path/$1"
	if command -v sha256sum >/dev/null; then sha256sum "$file" | cut -d' ' -f1; else shasum -a 256 "$file" | cut -d' ' -f1; fi
}
rm -rf "$out/fetched" "$out/app"
mkdir -p "$out/fetched"
aar_sha=$(sha256_of "$artifact.aar")
module_sha=$(sha256_of "$artifact.module")
echo "$artifact.aar $aar_sha"
echo "$artifact.module $module_sha"

# The notices an app ships with the bundle: LICENSE and THIRD_PARTY_NOTICES.txt under the AAR's assets/silo-direct/, equal to
# the checkout's (scripts/build-aar.sh copies them), so a copy that went stale fails here.
echo "-- the notices in the AAR"
for notice in LICENSE THIRD_PARTY_NOTICES.txt; do
	unzip -p "$out/fetched/$artifact.aar" "assets/silo-direct/$notice" 2>/dev/null | cmp -s - "$root/$notice" || {
		echo "FAIL check-android-consumer: assets/silo-direct/$notice is missing from the AAR or differs from the checkout's $notice" >&2
		exit 1
	}
	echo "ok assets/silo-direct/$notice equals $notice"
done

# The Android plugin and Kotlin versions of the library's own build.
agp=$(sed -n 's/.*id("com.android.library") version "\([^"]*\)".*/\1/p' "$root/android/build.gradle.kts")
kotlin=$(sed -n 's/.*id("org.jetbrains.kotlin.android") version "\([^"]*\)".*/\1/p' "$root/android/build.gradle.kts")
[[ -n $agp && -n $kotlin ]] || {
	echo "FAIL check-android-consumer: could not read the plugin versions from android/build.gradle.kts" >&2
	exit 1
}

app=$out/app
mkdir -p "$app/app/src/main/kotlin/org/siloserver/consumer" "$app/gradle"
cp -R "$root/android/gradle/wrapper" "$app/gradle/wrapper"
cp "$root/android/gradlew" "$app/gradlew"

if [[ $kind == maven ]]; then
	repository="maven {
                    name = \"SiloDirect\"
                    url = uri(\"$url\")
                }"
else
	repository="ivy {
                    name = \"SiloDirect\"
                    url = uri(\"$url\")
                    patternLayout { artifact(\"v[revision]/[artifact]-[revision](-[classifier]).[ext]\") }
                    metadataSources { gradleMetadata() }
                }"
fi
cat >"$app/settings.gradle.kts" <<EOF
pluginManagement {
    repositories {
        google()
        mavenCentral()
        gradlePluginPortal()
    }
}

dependencyResolutionManagement {
    repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
    repositories {
        // The bundle comes only from this repository, and this repository serves nothing else.
        exclusiveContent {
            forRepository {
                $repository
            }
            filter { includeModule("org.siloserver", "direct-android") }
        }
        google()
        mavenCentral()
    }
}

rootProject.name = "consumer"
include(":app")
EOF
cat >"$app/build.gradle.kts" <<EOF
plugins {
    id("com.android.application") version "$agp" apply false
    id("org.jetbrains.kotlin.android") version "$kotlin" apply false
}
EOF
cat >"$app/gradle.properties" <<'EOF'
org.gradle.daemon=false
org.gradle.jvmargs=-Xmx1536m -Dfile.encoding=UTF-8
android.useAndroidX=true
EOF
cat >"$app/app/build.gradle.kts" <<EOF
import org.jetbrains.kotlin.gradle.dsl.JvmTarget

plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

android {
    namespace = "org.siloserver.consumer"
    compileSdk = 36
    buildToolsVersion = "36.0.0"
    defaultConfig {
        applicationId = "org.siloserver.consumer"
        minSdk = 24
        targetSdk = 36
        versionCode = 1
        versionName = "1"
    }
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}

kotlin { compilerOptions { jvmTarget.set(JvmTarget.JVM_17) } }

dependencies {
    implementation("org.siloserver:direct-android:$version")
}
EOF
cat >"$app/app/src/main/AndroidManifest.xml" <<'EOF'
<manifest xmlns:android="http://schemas.android.com/apk/res/android">
    <application />
</manifest>
EOF
# Naming SiloDirectClient makes the app compile against the bundle's classes.
cat >"$app/app/src/main/kotlin/org/siloserver/consumer/Consumer.kt" <<'EOF'
package org.siloserver.consumer

import org.siloserver.direct.SiloDirectClient

val bundleClient = SiloDirectClient::class
EOF
cat >"$app/gradle/verification-metadata.xml" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<verification-metadata xmlns="https://schema.gradle.org/dependency-verification" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:schemaLocation="https://schema.gradle.org/dependency-verification https://schema.gradle.org/dependency-verification/dependency-verification-1.3.xsd">
   <configuration>
      <verify-metadata>true</verify-metadata>
      <verify-signatures>false</verify-signatures>
      <trusted-artifacts>
         <trust group="^(?!org[.]siloserver\$).*\$" regex="true"/>
      </trusted-artifacts>
   </configuration>
   <components>
      <component group="org.siloserver" name="direct-android" version="$version">
         <artifact name="$artifact.aar">
            <sha256 value="$aar_sha" origin="check-android-consumer.sh"/>
         </artifact>
         <artifact name="$artifact.module">
            <sha256 value="$module_sha" origin="check-android-consumer.sh"/>
         </artifact>
      </component>
   </components>
</verification-metadata>
EOF

echo "-- build the app (Gradle verifies the bundle against the checksums above)"
cd "$app"
./gradlew --console=plain --no-daemon :app:assembleDebug
apk=$app/app/build/outputs/apk/debug/app-debug.apk
listing=$(unzip -l "$apk")
for abi in arm64-v8a armeabi-v7a x86_64; do
	grep -q "lib/$abi/libgojni.so" <<<"$listing" || {
		echo "FAIL check-android-consumer: the APK has no lib/$abi/libgojni.so" >&2
		exit 1
	}
done
echo "ok check-android-consumer: an app resolves org.siloserver:direct-android:$version ($kind, $url), verifies it, finds the notices in its assets and packs libgojni.so for three ABIs"
