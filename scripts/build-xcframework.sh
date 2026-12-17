#!/usr/bin/env bash
# Builds the C ABI for every Apple slice and packs them as SiloDirectC.xcframework, with its zip and checksum.
#
# Usage: scripts/build-xcframework.sh OUT_DIR
#   OUT_DIR  receives slices/ (scripts/build-apple.sh's output), SiloDirectC.xcframework, SiloDirectC.xcframework.zip and
#            checksum.txt (the zip's SwiftPM checksum). The XCFramework is also copied to apple/, where Package.swift names it.
#
# Each slice ships its header and module.modulemap in Headers/SiloDirectC/; the map's `link framework` lines make a consumer
# link what Go's runtime needs without a linker setting of its own. Needs macOS with Xcode and Go.
set -euo pipefail

out=${1:?usage: build-xcframework.sh OUT_DIR}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)

slices=(ios-arm64 ios-arm64-simulator tvos-arm64 tvos-arm64-simulator macos-arm64_x86_64)
args=()
for slice in "${slices[@]}"; do
	"$root/scripts/build-apple.sh" "$slice" "$out/slices"
	# -headers copies a whole folder, so give each slice a folder that holds the header and the map and nothing else. They sit
	# one level down, in Headers/SiloDirectC/: Xcode copies the headers of every static XCFramework an app links into one
	# include/ folder, so a module.modulemap at the root of Headers collides with any other XCFramework that puts one there
	# ("Multiple commands produce include/module.modulemap"). Clang still finds the map, in a folder named after its module.
	rm -rf "$out/headers/$slice"
	mkdir -p "$out/headers/$slice/SiloDirectC"
	cp "$out/slices/$slice/libsilodirect.h" "$out/slices/$slice/module.modulemap" "$out/headers/$slice/SiloDirectC/"
	args+=(-library "$out/slices/$slice/libsilodirect.a" -headers "$out/headers/$slice")
done

rm -rf "$out/SiloDirectC.xcframework" "$out/SiloDirectC.xcframework.zip"
xcodebuild -create-xcframework "${args[@]}" -output "$out/SiloDirectC.xcframework"
(cd "$out" && ditto -c -k --sequesterRsrc --keepParent SiloDirectC.xcframework SiloDirectC.xcframework.zip)
(cd "$root/apple" && swift package compute-checksum "$out/SiloDirectC.xcframework.zip") >"$out/checksum.txt"

rm -rf "$root/apple/SiloDirectC.xcframework"
cp -R "$out/SiloDirectC.xcframework" "$root/apple/SiloDirectC.xcframework"
echo "ok SiloDirectC.xcframework: $(wc -c <"$out/SiloDirectC.xcframework.zip" | tr -d ' ') byte zip, checksum $(cat "$out/checksum.txt")"
