#!/usr/bin/env bash
# Builds one Apple slice of the C ABI as a c-archive, links a minimal C program against it, and checks both.
#
# Usage: scripts/build-apple.sh SLICE OUT_DIR
#   SLICE    tvos-arm64 | tvos-arm64-simulator | ios-arm64 | ios-arm64-simulator | macos-arm64 | macos-amd64
#            | macos-arm64_x86_64 (both macOS archives, joined with lipo)
#   OUT_DIR  receives OUT_DIR/SLICE/libsilodirect.a and libsilodirect.h (the test program is built in a temporary folder)
#
# Needs macOS with Xcode and Go. Floors: iOS 18, tvOS 26, macOS 26.
set -euo pipefail

slice=${1:?usage: build-apple.sh SLICE OUT_DIR}
out=${2:?usage: build-apple.sh SLICE OUT_DIR}
root=$(cd "$(dirname "$0")/.." && pwd)

# fail_unlike NAME GOT WANT
fail_unlike() {
	[[ $2 == "$3" ]] || {
		echo "FAIL $1: got '$2', want '$3'" >&2
		exit 1
	}
}

# check_slice ARCHIVE HEADER PLATFORM ARCH SDK MIN: the archive defines every function the header declares (nm, read once), and a
# minimal C program links against it for this slice's SDK and architecture and carries PLATFORM in its build version.
#
# A c-archive is not linked by Go's linker, so only this link runs the Apple linker over it: -force_load pulls in every
# member, so every symbol any member needs from the SDK must resolve here. vtool reads a Mach-O, never an archive, so it
# reads the linked program.
check_slice() {
	local archive=$1 header=$2 platform=$3 arch=$4 sdk=$5 min=$6 got name names syms tmp n=0
	names=$(awk '/^extern / && match($0, /silodirect_[a-z_]+\(/) { print substr($0, RSTART, RLENGTH - 1) }' "$header")
	[[ -n $names ]] || {
		echo "FAIL $header declares no silodirect function" >&2
		exit 1
	}
	syms=$(nm -gU "$archive")
	for name in $names; do
		grep -qE " T _$name\$" <<<"$syms" || {
			echo "FAIL $archive: $name is declared in the header and not defined in the archive" >&2
			exit 1
		}
		n=$((n + 1))
	done

	tmp=$(mktemp -d)
	printf '#include "libsilodirect.h"\nint main(void) { silodirect_free(0); return 0; }\n' >"$tmp/consumer.c"
	echo "-- link a C program against $archive (-arch $arch)"
	APPLE_SDK=$sdk APPLE_MIN=$min "$root/scripts/clangwrap.sh" -arch "$arch" -I "$(dirname "$header")" "$tmp/consumer.c" -Wl,-force_load,"$archive" -o "$tmp/consumer" || {
		echo "FAIL $archive: the SDK link failed (the compiler or linker error is above; an undefined symbol names what the archive needs from the SDK)" >&2
		exit 1
	}
	echo "-- vtool -show-build on the linked program"
	xcrun vtool -show-build "$tmp/consumer" | awk '$1 == "platform" || $1 == "minos" { printf "%s %s\n", $1, $2 }' | sort | uniq -c
	got=$(xcrun vtool -show-build "$tmp/consumer" | awk '$1 == "platform" { print $2 }' | sort -u)
	rm -rf "$tmp"
	fail_unlike "$archive platform" "$got" "$platform"
	echo "ok $archive: linked for $arch, platform $platform, $n functions defined"
}

if [[ $slice == macos-arm64_x86_64 ]]; then
	"$0" macos-arm64 "$out"
	"$0" macos-amd64 "$out"
	out=$(cd "$out" && pwd)
	mkdir -p "$out/$slice"
	lipo -create "$out/macos-arm64/libsilodirect.a" "$out/macos-amd64/libsilodirect.a" -output "$out/$slice/libsilodirect.a"
	cp "$out/macos-arm64/libsilodirect.h" "$out/$slice/libsilodirect.h"
	archs=$(lipo -archs "$out/$slice/libsilodirect.a" | tr ' ' '\n' | sort | tr '\n' ' ')
	fail_unlike "$slice archs" "$archs" "arm64 x86_64 "
	echo "ok $slice: $archs"
	exit 0
fi

case $slice in
tvos-arm64) goos=ios goarch=arm64 arch=arm64 sdk=appletvos min=26.0 platform=TVOS ;;
tvos-arm64-simulator) goos=ios goarch=arm64 arch=arm64 sdk=appletvsimulator min=26.0 platform=TVOSSIMULATOR ;;
ios-arm64) goos=ios goarch=arm64 arch=arm64 sdk=iphoneos min=18.0 platform=IOS ;;
ios-arm64-simulator) goos=ios goarch=arm64 arch=arm64 sdk=iphonesimulator min=18.0 platform=IOSSIMULATOR ;;
macos-arm64) goos=darwin goarch=arm64 arch=arm64 sdk=macosx min=26.0 platform=MACOS ;;
macos-amd64) goos=darwin goarch=amd64 arch=x86_64 sdk=macosx min=26.0 platform=MACOS ;;
*)
	echo "build-apple: unknown slice $slice" >&2
	exit 2
	;;
esac

mkdir -p "$out/$slice"
out=$(cd "$out" && pwd)

cd "$root"
CGO_ENABLED=1 GOOS=$goos GOARCH=$goarch CC="$root/scripts/clangwrap.sh" APPLE_SDK=$sdk APPLE_MIN=$min \
	go build -trimpath -buildmode=c-archive -o "$out/$slice/libsilodirect.a" ./cabi

check_slice "$out/$slice/libsilodirect.a" "$out/$slice/libsilodirect.h" "$platform" "$arch" "$sdk" "$min"
