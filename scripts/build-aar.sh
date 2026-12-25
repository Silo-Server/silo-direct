#!/usr/bin/env bash
# Builds the Android library as the AAR that an app depends on, in the publication format (a Maven folder).
#
# Usage: scripts/build-aar.sh OUT_DIR [VERSION]
#   OUT_DIR  receives gomobile/ (scripts/build-android.sh's output) and repo/, the Maven folder with
#            org/siloserver/direct-android/VERSION/direct-android-VERSION.aar, its POM and its module file
#   VERSION  the publication's version; default 0.0.0-dev
#
# Gradle gets two inputs from here: gomobile's AAR, and shunpike's Kotlin glue from the shunpike version this module's
# Go side builds against (`go list -m`, so the glue and the Go core always come from the same version; SHUNPIKE_DIR overrides).
#
# Needs what scripts/build-android.sh needs, and Gradle's distribution and dependencies over the network.
set -euo pipefail

out=${1:?usage: build-aar.sh OUT_DIR [VERSION]}
version=${2:-0.0.0-dev}
root=$(cd "$(dirname "$0")/.." && pwd)

mkdir -p "$out"
out=$(cd "$out" && pwd)

"$root/scripts/build-android.sh" "$out/gomobile"

echo "-- the classes gomobile bound (the Kotlin client calls these)"
javap_dir=$(mktemp -d)
unzip -q -o "$out/gomobile/silodirect.aar" classes.jar -d "$javap_dir"
javap -cp "$javap_dir/classes.jar" silodirect.Silodirect silodirect.Client silodirect.Config silodirect.TrustVerifier
rm -rf "$javap_dir"

# The Kotlin glue and the Go core must come from one shunpike version. SHUNPIKE_DIR names a shunpike tree to take the glue from
# (a tree whose Go core the module graph already pins, with glue that is not committed yet); without it the
# glue comes from the version go.mod pins.
cd "$root"
shunpike=${SHUNPIKE_DIR:-}
if [[ -z $shunpike ]]; then
	shunpike=$(go list -m -f '{{.Dir}}' github.com/darthShadow/shunpike 2>/dev/null || true)
fi
if [[ -z $shunpike ]]; then
	go mod download github.com/darthShadow/shunpike
	shunpike=$(go list -m -f '{{.Dir}}' github.com/darthShadow/shunpike)
fi
glue=$shunpike/device/android
[[ -d $glue ]] || {
	echo "FAIL build-aar: $glue does not exist: the shunpike version in use has no Android glue" >&2
	exit 1
}

# Gradle builds in a copy of android/, so it writes its caches and build folders under OUT_DIR and never into the checkout
# (a run leaves the checkout as it found it). Its downloads go to GRADLE_USER_HOME as usual.
rm -rf "$out/repo" "$out/android"
cp -R "$root/android" "$out/android"
rm -rf "$out/android/.gradle" "$out/android/.kotlin" "$out/android/library/build" "$out/android/build"
# The notices ride in the AAR as assets, so an app that bundles it can show them (the contract, step 1); the copy sits in
# the build copy, never in the checkout, and scripts/check-android-consumer.sh compares it with the root files.
mkdir -p "$out/android/library/src/main/assets/silo-direct"
cp "$root/LICENSE" "$root/THIRD_PARTY_NOTICES.txt" "$out/android/library/src/main/assets/silo-direct/"
cd "$out/android"
./gradlew --console=plain --no-daemon :library:publishReleasePublicationToLocalRepository \
	-PsilodirectAar="$out/gomobile/silodirect.aar" \
	-PshunpikeGlue="$glue" \
	-PsilodirectVersion="$version"
cp -R library/build/repo "$out/repo"
# The instrumented tests (scripts/run-android-tests.sh) build in this copy and need the same glue.
echo "$glue" >"$out/glue-dir.txt"
ls -l "$out/repo/org/siloserver/direct-android/$version/"
