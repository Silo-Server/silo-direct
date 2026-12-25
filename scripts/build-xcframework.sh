#!/usr/bin/env bash
# Builds the C ABI for every Apple slice and packs them as SiloDirectC.xcframework, with its zip and checksum.
#
# Usage: scripts/build-xcframework.sh OUT_DIR
#   OUT_DIR  receives slices/ (scripts/build-apple.sh's output), SiloDirectC.xcframework, SiloDirectC.xcframework.zip and
#            checksum.txt (the zip's SwiftPM checksum). The XCFramework is also copied to apple/, where Package.swift names it.
#            The zip holds LICENSE and THIRD_PARTY_NOTICES.txt beside the framework, and OUT_DIR holds the copies it zipped.
#
# Each slice ships its header and module.modulemap in Headers/SiloDirectC/; the map's `link framework` lines make a consumer
# link what Go's runtime needs without a linker setting of its own. Needs macOS with Xcode and Go.
set -euo pipefail
# The zip records each file's mode, so the mode must not depend on the caller's umask.
umask 022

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
# xcodebuild lists the slices in Info.plist in a different order on each run. Sorted by identifier, the same slices always
# make the same file.
python3 -I - "$out/SiloDirectC.xcframework/Info.plist" <<'EOF'
import plistlib
import sys

path = sys.argv[1]
with open(path, "rb") as f:
    info = plistlib.load(f)
for library in info["AvailableLibraries"]:
    library["SupportedArchitectures"].sort()
info["AvailableLibraries"].sort(key=lambda library: library["LibraryIdentifier"])
with open(path, "wb") as f:
    plistlib.dump(info, f, sort_keys=True)
EOF
# The same XCFramework always zips to the same bytes, so the same commit gets the same SwiftPM checksum: every entry gets one
# fixed time (1980-01-01, the earliest a zip holds; TZ=UTC because a zip stores local time), entries go in byte order, and -X
# leaves out the extra fields that would carry the builder's uid, gid and file times.
(
	cd "$out"
	export TZ=UTC LC_ALL=C
	# A file copied over one from an earlier run keeps that file's mode, whatever the umask.
	chmod -R u=rwX,go=rX SiloDirectC.xcframework
	find SiloDirectC.xcframework -exec touch -h -t 198001010000 {} +
	# The notices ride in the zip beside the framework, for an app that takes the zip without SwiftPM (the contract, step 1).
	cp "$root/LICENSE" "$root/THIRD_PARTY_NOTICES.txt" .
	chmod u=rw,go=r LICENSE THIRD_PARTY_NOTICES.txt
	touch -t 198001010000 LICENSE THIRD_PARTY_NOTICES.txt
	{ find SiloDirectC.xcframework; echo LICENSE; echo THIRD_PARTY_NOTICES.txt; } | sort | /usr/bin/zip -q -X -@ SiloDirectC.xcframework.zip
)
zipped=$(unzip -Z1 "$out/SiloDirectC.xcframework.zip")
for notice in LICENSE THIRD_PARTY_NOTICES.txt; do
	grep -qx "$notice" <<<"$zipped" || {
		echo "FAIL build-xcframework: the zip holds no $notice beside the framework" >&2
		exit 1
	}
done
(cd "$root/apple" && swift package compute-checksum "$out/SiloDirectC.xcframework.zip") >"$out/checksum.txt"

rm -rf "$root/apple/SiloDirectC.xcframework"
cp -R "$out/SiloDirectC.xcframework" "$root/apple/SiloDirectC.xcframework"
echo "ok SiloDirectC.xcframework: $(wc -c <"$out/SiloDirectC.xcframework.zip" | tr -d ' ') byte zip, checksum $(cat "$out/checksum.txt")"
