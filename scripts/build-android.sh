#!/usr/bin/env bash
# Builds the Android AAR: gomobile binds ./silodirect for arm64-v8a, armeabi-v7a and x86_64 at API 24.
#
# Usage: scripts/build-android.sh OUT_DIR
#   OUT_DIR  receives silodirect.aar (and bin/, the two pinned tools built from go.mod)
#
# Needs Go, a JDK with javac, the Android SDK (ANDROID_HOME) and, under $ANDROID_HOME/ndk, the NDK that android/gradle.properties
# names in silodirect.ndkVersion (r28 or later). The android job in .github/workflows/ci.yml sets all of them up.
set -euo pipefail

out=${1:?usage: build-android.sh OUT_DIR}
root=$(cd "$(dirname "$0")/.." && pwd)

mkdir -p "$out/bin"
out=$(cd "$out" && pwd)
cd "$root"

# Bind with the NDK the library build uses, whatever ANDROID_NDK_HOME says on entry: GitHub's Ubuntu runners point it at an older one.
ndk=$(sed -n 's/^silodirect\.ndkVersion=//p' android/gradle.properties)
export ANDROID_NDK_HOME=${ANDROID_HOME:?set ANDROID_HOME to the Android SDK}/ndk/${ndk:?android/gradle.properties names no silodirect.ndkVersion}
[[ -d $ANDROID_NDK_HOME ]] || {
	echo "FAIL build-android: NDK $ndk is not installed: sdkmanager --install 'ndk;$ndk'" >&2
	exit 1
}

# gomobile finds gobind on PATH, so build both tools at the versions go.mod pins into a private bin directory.
go build -o "$out/bin/" golang.org/x/mobile/cmd/gomobile golang.org/x/mobile/cmd/gobind

# The NDK links 16 KB segment alignment by default only for the 64-bit ABIs; armeabi-v7a links at 4 KB, so ask the linker
# for 16 KB on every ABI (scripts/check-elf-align.sh holds all three to exactly 0x4000).
#
# -trimpath, as scripts/build-apple.sh passes to go build: without it the library names the module cache, this checkout and
# gomobile's temporary folder, whose random name made every build differ. One path stays: gomobile binds from a generated
# module that replaces this module with the checkout's folder, and Go records that replacement in the library's build
# information, so two checkouts at different paths still build different bytes. That holds for the library in the published
# AAR, which the Android plugin strips (scripts/build-aar.sh); the unstripped one in OUT_DIR/silodirect.aar also keeps the
# NDK's include folders in its C debug information.
PATH="$out/bin:$PATH" gomobile bind -v -trimpath \
	-target=android/arm64,android/arm,android/amd64 \
	-androidapi 24 \
	-ldflags=-extldflags=-Wl,-z,max-page-size=16384 \
	-o "$out/silodirect.aar" \
	./silodirect
