#!/usr/bin/env bash
# Builds the Android AAR: gomobile binds ./silodirect for arm64-v8a, armeabi-v7a and x86_64 at API 24.
#
# Usage: scripts/build-android.sh OUT_DIR
#   OUT_DIR  receives silodirect.aar (and bin/, the two pinned tools built from go.mod)
#
# Needs Go, a JDK with javac, the Android SDK (ANDROID_HOME) and an NDK r28 or later
# (ANDROID_NDK_HOME, else the newest under $ANDROID_HOME/ndk). The androidcheck image has all of them.
set -euo pipefail

out=${1:?usage: build-android.sh OUT_DIR}
root=$(cd "$(dirname "$0")/.." && pwd)

mkdir -p "$out/bin"
out=$(cd "$out" && pwd)
cd "$root"

# gomobile finds gobind on PATH, so build both tools at the versions go.mod pins into a private bin directory.
go build -o "$out/bin/" golang.org/x/mobile/cmd/gomobile golang.org/x/mobile/cmd/gobind

# The NDK links 16 KB segment alignment by default only for the 64-bit ABIs; armeabi-v7a links at 4 KB, so ask the linker
# for 16 KB on every ABI (scripts/check-elf-align.sh holds all three to exactly 0x4000).
PATH="$out/bin:$PATH" gomobile bind -v \
	-target=android/arm64,android/arm,android/amd64 \
	-androidapi 24 \
	-ldflags=-extldflags=-Wl,-z,max-page-size=16384 \
	-o "$out/silodirect.aar" \
	./silodirect
