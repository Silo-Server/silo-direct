#!/usr/bin/env bash
# Builds a throwaway package that links the Swift package beside a second static-library XCFramework, for the iOS simulator,
# and fails when the build fails or the built SiloDirect resource bundle lacks the package's notices.
#
# Usage: scripts/check-apple-consumer.sh OUT_DIR [URL VERSION]
#   OUT_DIR  receives neighbor/ (the second XCFramework), consumer/ (the package) and derived/ (xcodebuild's derived data)
#   URL      depend on the package the way an app does, by the URL of its git repository and exactly VERSION, instead of
#            on apple/ by path: https://github.com/Silo-Server/silo-direct for a published release, or the file:// URL of
#            the stand-in that scripts/check-swift-release.sh tags before one is published
#
# Needs macOS with Xcode, and without URL apple/SiloDirectC.xcframework (scripts/build-xcframework.sh).
#
# Xcode copies the headers of every static-library XCFramework a target links into one include/ folder. The second
# XCFramework here puts its module.modulemap at the root of its Headers, as LibDovi's does, so if SiloDirectC put its own
# there too the two would collide ("Multiple commands produce .../include/module.modulemap"). The example app links no
# second XCFramework, so only this check sees that.
set -euo pipefail

out=${1:?usage: check-apple-consumer.sh OUT_DIR [URL VERSION]}
url=${2:-}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)

if [[ -n $url ]]; then
	version=${3:?usage: check-apple-consumer.sh OUT_DIR [URL VERSION]}
	dependency=".package(url: \"$url\", exact: \"$version\")"
	# SwiftPM names a package it resolves by URL after the URL's last component.
	identity=${url%/}
	identity=${identity##*/}
	identity=${identity%.git}
	echo "-- the package from $url, version $version"
else
	[[ -d $root/apple/SiloDirectC.xcframework ]] || {
		echo "FAIL check-apple-consumer: apple/SiloDirectC.xcframework does not exist: run scripts/build-xcframework.sh" >&2
		exit 1
	}
	dependency=".package(path: \"$root/apple\")"
	# SwiftPM names a path package by its folder.
	identity=apple
fi
# The path, the URL and the version go into Swift string literals below.
for value in "$root" "$url" "${version:-}"; do
	[[ $value != *[\"\\]* ]] || {
		echo "FAIL check-apple-consumer: a quote or a backslash would break the manifest: $value" >&2
		exit 1
	}
done

echo "-- a second static XCFramework, Neighbor, with its module map at the root of Headers"
neighbor=$out/neighbor
rm -rf "$neighbor"
mkdir -p "$neighbor/headers"
printf 'int neighbor_answer(void) { return 42; }\n' >"$neighbor/neighbor.c"
printf 'int neighbor_answer(void);\n' >"$neighbor/headers/neighbor.h"
printf 'module Neighbor {\n    header "neighbor.h"\n    export *\n}\n' >"$neighbor/headers/module.modulemap"
xcrun --sdk iphonesimulator clang -arch arm64 -mios-simulator-version-min=18.0 -c "$neighbor/neighbor.c" -o "$neighbor/neighbor.o"
xcrun libtool -static -o "$neighbor/libneighbor.a" "$neighbor/neighbor.o"
xcodebuild -create-xcframework -library "$neighbor/libneighbor.a" -headers "$neighbor/headers" \
	-output "$neighbor/Neighbor.xcframework" >/dev/null

echo "-- the consumer: one executable that links SiloDirect and Neighbor"
consumer=$out/consumer
rm -rf "$consumer"
mkdir -p "$consumer/Sources/Consumer"
cp -R "$neighbor/Neighbor.xcframework" "$consumer/Neighbor.xcframework"
cat >"$consumer/Package.swift" <<EOF
// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "Consumer",
    platforms: [.iOS(.v18)],
    dependencies: [$dependency],
    targets: [
        .binaryTarget(name: "Neighbor", path: "Neighbor.xcframework"),
        .executableTarget(name: "Consumer", dependencies: [.product(name: "SiloDirect", package: "$identity"), "Neighbor"]),
    ],
    swiftLanguageModes: [.v5]
)
EOF
# Naming SiloDirectClient makes the executable link the SiloDirect target and, through it, the Go archive; neighbor_answer
# makes it link Neighbor's.
cat >"$consumer/Sources/Consumer/main.swift" <<'EOF'
import Neighbor
import SiloDirect

print(neighbor_answer(), String(describing: SiloDirectClient.self))
EOF

cd "$consumer"
rm -rf "$out/derived"
xcodebuild build -scheme Consumer -configuration Debug -destination "generic/platform=iOS Simulator" \
	-derivedDataPath "$out/derived" CODE_SIGNING_ALLOWED=NO ARCHS=arm64 ONLY_ACTIVE_ARCH=NO -quiet
products=$out/derived/Build/Products/Debug-iphonesimulator
[[ -f $products/Consumer ]] || {
	echo "FAIL check-apple-consumer: $products/Consumer was not built" >&2
	exit 1
}
# The check means something only while Xcode copies both XCFrameworks' headers into the shared include/ folder: Neighbor's
# map at its root, SiloDirectC's one level down.
if ! grep -q 'module Neighbor' "$products/include/module.modulemap" 2>/dev/null ||
	! grep -q 'module SiloDirectC' "$products/include/SiloDirectC/module.modulemap" 2>/dev/null; then
	echo "FAIL check-apple-consumer: $products/include does not hold Neighbor's map at its root and SiloDirectC's in SiloDirectC/," \
		"so this build did not test the collision" >&2
	exit 1
fi
# The notices an app ships with the package: both files sit at the root of the built SiloDirect resource bundle and equal the
# checkout's (apple/Sources/SiloDirect/Resources/ holds copies, which CI also compares with the root).
bundle=$products/SiloDirect_SiloDirect.bundle
for notice in LICENSE THIRD_PARTY_NOTICES.txt; do
	cmp -s "$bundle/$notice" "$root/$notice" || {
		echo "FAIL check-apple-consumer: $bundle/$notice is missing or differs from the checkout's $notice" >&2
		exit 1
	}
done
echo "ok check-apple-consumer: SiloDirect links beside a second static XCFramework (iOS simulator) and carries its notices"
