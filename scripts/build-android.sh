#!/usr/bin/env bash
# Builds the Android AAR: gomobile binds ./silodirect for arm64-v8a, armeabi-v7a and x86_64 at API 24.
#
# Usage: scripts/build-android.sh OUT_DIR
#   OUT_DIR  receives silodirect.aar (and bin/, the two pinned tools built from go.mod, and the replaced Go runtime file)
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

# 32-bit Android must keep the 32-bit time system calls. Go picks futex_time64 and timer_settime64 from the kernel version alone
# (5.1 or newer), but the app sandbox of Android 8 to 10 kills a process that makes either, and some devices run those versions
# on a newer kernel: the third-generation Fire TV Cube does (golang/go#83366). So the build replaces that one line of the
# runtime. It fails when a Go upgrade moves the line; drop this once Go has its own fix.
#
# go refuses to replace a file under its module cache, where a toolchain it downloaded lives, so the build reaches the toolchain
# through a link in OUT_DIR. gomobile runs go in a module of its own: GOTOOLCHAIN=local keeps that go on this same toolchain.
goroot=$out/goroot
ln -sfn "$(go env GOROOT)" "$goroot"
runtime=$goroot/src/runtime/os_linux32.go
sed 's/use64bitsTimeOn32bits = kv\.GE(5, 1)$/use64bitsTimeOn32bits = GOOS != "android" \&\& kv.GE(5, 1)/' "$runtime" >"$out/os_linux32.go"
changed=$(diff "$runtime" "$out/os_linux32.go" | grep -c '^>' || true)
[[ $changed == 1 ]] || {
	echo "FAIL build-android: the kernel check to replace is on $changed lines of $runtime, not 1: see golang/go#83366" >&2
	exit 1
}
printf '{"Replace": {"%s": "%s"}}\n' "$runtime" "$out/os_linux32.go" >"$out/overlay.json"

# The NDK links 16 KB segment alignment by default only for the 64-bit ABIs; armeabi-v7a links at 4 KB, so ask the linker
# for 16 KB on every ABI (scripts/check-elf-align.sh holds all three to exactly 0x4000).
#
# -trimpath, as scripts/build-apple.sh passes to go build: without it the library names the module cache, this checkout and
# gomobile's temporary folder, whose random name made every build differ. One path stays: gomobile binds from a generated
# module that replaces this module with the checkout's folder, and Go records that replacement in the library's build
# information, so two checkouts at different paths still build different bytes. That holds for the library in the published
# AAR, which the Android plugin strips (scripts/build-aar.sh); the unstripped one in OUT_DIR/silodirect.aar also keeps the
# NDK's include folders in its C debug information.
GOROOT=$goroot GOTOOLCHAIN=local PATH="$out/bin:$goroot/bin:$PATH" gomobile bind -v -trimpath -overlay "$out/overlay.json" \
	-target=android/arm64,android/arm,android/amd64 \
	-androidapi 24 \
	-ldflags=-extldflags=-Wl,-z,max-page-size=16384 \
	-o "$out/silodirect.aar" \
	./silodirect
