#!/usr/bin/env bash
# Builds the Apple example app against the Swift package for every slice and checks what it built.
#
# Usage: scripts/build-example-apple.sh OUT_DIR
#   OUT_DIR  receives derived/ (xcodebuild's derived data); the example's executable per slice is under
#            derived/Build/Products/<Configuration>-<sdk>/ExamplePlayer
#
# Needs apple/SiloDirectC.xcframework (scripts/build-xcframework.sh) and macOS with Xcode. The example is a Swift package
# executable that depends on ../../apple the way an app does, so linking it proves each XCFramework slice, the module map's
# link lines and the package's glue target on that platform. Per slice it checks:
#   - vtool names the platform the slice is for (an executable of the wrong platform would link and not run);
#   - the package's resource bundle holds PrivacyInfo.xcprivacy, which the package's privacy manifest ships as.
set -euo pipefail

out=${1:?usage: build-example-apple.sh OUT_DIR}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)

[[ -d $root/apple/SiloDirectC.xcframework ]] || {
	echo "FAIL build-example-apple: apple/SiloDirectC.xcframework does not exist: run scripts/build-xcframework.sh" >&2
	exit 1
}

# SLICE DESTINATION PRODUCTS_FOLDER PLATFORM
slices=(
	"ios-device|generic/platform=iOS|Debug-iphoneos|IOS"
	"ios-simulator|generic/platform=iOS Simulator|Debug-iphonesimulator|IOSSIMULATOR"
	"tvos-device|generic/platform=tvOS|Debug-appletvos|TVOS"
	"tvos-simulator|generic/platform=tvOS Simulator|Debug-appletvsimulator|TVOSSIMULATOR"
	"macos|platform=macOS|Debug|MACOS"
)

cd "$root/examples/apple/ExamplePlayer"
for entry in "${slices[@]}"; do
	IFS='|' read -r name destination folder platform <<<"$entry"
	echo "-- build the example for $name"
	# The bundle's simulator slices are arm64 only, so a generic simulator destination must not build x86_64 too.
	archs=()
	[[ $name == *-simulator ]] && archs=(ARCHS=arm64 ONLY_ACTIVE_ARCH=NO)
	xcodebuild build -scheme ExamplePlayer -configuration Debug -destination "$destination" \
		-derivedDataPath "$out/derived" CODE_SIGNING_ALLOWED=NO ${archs[@]+"${archs[@]}"} -quiet
	products=$out/derived/Build/Products/$folder
	binary=$products/ExamplePlayer
	[[ -f $binary ]] || {
		echo "FAIL $name: $binary was not built" >&2
		exit 1
	}
	got=$(xcrun vtool -show-build "$binary" | awk '$1 == "platform" { print $2 }' | sort -u | tr '\n' ' ')
	[[ $got == "$platform " ]] || {
		echo "FAIL $name platform: got '$got', want '$platform'" >&2
		exit 1
	}
	xcrun vtool -show-build "$binary" | awk '$1 == "platform" || $1 == "minos" { printf "%s %s\n", $1, $2 }' | sort | uniq -c
	manifest=$(find "$products" -path '*_SiloDirect.bundle/*' -name PrivacyInfo.xcprivacy | head -n 1)
	[[ -n $manifest ]] || {
		echo "FAIL $name: no SiloDirect resource bundle with PrivacyInfo.xcprivacy under $products" >&2
		exit 1
	}
	echo "ok $name: platform $platform, privacy manifest at ${manifest#"$products"/}"
done
