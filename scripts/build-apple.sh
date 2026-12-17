#!/usr/bin/env bash
# Builds one Apple slice of the C ABI as a c-archive, links a minimal C program against it, and checks both.
#
# Usage: scripts/build-apple.sh SLICE OUT_DIR
#   SLICE    tvos-arm64 | tvos-arm64-simulator | ios-arm64 | ios-arm64-simulator | macos-arm64 | macos-amd64
#            | macos-arm64_x86_64 (both macOS archives, joined with lipo)
#   OUT_DIR  receives OUT_DIR/SLICE/libsilodirect.a, libsilodirect.h and module.modulemap (the test program is built in a
#            temporary folder)
#
# Needs macOS with Xcode and Go. Floors: iOS 18, tvOS 26, macOS 26.
set -euo pipefail
# The archive records each member's file mode, so the mode must not depend on the caller's umask.
umask 022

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

# check_slice ARCHIVE HEADER PLATFORM ARCH SDK MIN [LINKFLAG...]: the archive defines every function the header declares (nm, read once), and a
# minimal C program links against it for this slice's SDK and architecture and carries PLATFORM in its build version.
#
# A c-archive is not linked by Go's linker, so only this link runs the Apple linker over it: -force_load pulls in every
# member, so every symbol any member needs from the SDK must resolve here. vtool reads a Mach-O, never an archive, so it
# reads the linked program. LINKFLAG... are the flags a consumer must pass (go_link_flags): a c-archive does not carry them.
check_slice() {
	local archive=$1 header=$2 platform=$3 arch=$4 sdk=$5 min=$6 got name names syms tmp n=0
	shift 6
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
	APPLE_SDK=$sdk APPLE_MIN=$min "$root/scripts/clangwrap.sh" -arch "$arch" -I "$(dirname "$header")" "$tmp/consumer.c" -Wl,-force_load,"$archive" -o "$tmp/consumer" "$@" || {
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

# go_link_flags: one flag per line, the linker flags the Go packages behind ./cabi ask of whoever links the archive: the
# `//go:cgo_ldflag` lines of the Go files this slice compiles (runtime/sys_ios_arm64.go asks for `-framework CoreFoundation`
# on the ios GOOS, so on every tvOS and iOS slice; crypto/x509 and net will add Security and resolv when something imports
# them) and the packages' `#cgo LDFLAGS`. Go's linker does not forward them for -buildmode=c-archive.
go_link_flags() {
	local list files
	# shellcheck disable=SC2016 # the braces are Go template actions, not shell expansions
	list=$(go list -deps -f '{{$d := .Dir}}{{range .CgoLDFLAGS}}{{.}}{{"\n"}}{{end}}{{range .GoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}' ./cabi) || return 1
	{ grep -v '^/' <<<"$list" || true; }
	files=$(grep '^/' <<<"$list") || return 1
	{ xargs grep -h '^//go:cgo_ldflag' <<<"$files" || true; } | sed -E 's|^//go:cgo_ldflag +"([^"]*)".*$|\1|'
}

# write_modulemap FILE FLAG...: the clang module map that ships beside the header. A consumer that imports the module links
# what the archive needs (`link framework` is `-framework`, `link` is `-l`), so a Swift package or an Xcode app that uses the
# XCFramework needs no linker setting of its own.
write_modulemap() {
	local file=$1
	shift
	{
		echo "module SiloDirectC {"
		echo '    header "libsilodirect.h"'
		if (($# > 0)); then
			printf '%s\n' "$@" | awk '
				prev == "-framework" { print "    link framework \"" $0 "\""; prev = ""; next }
				$0 == "-framework" { prev = $0; next }
				/^-l/ { print "    link \"" substr($0, 3) "\""; next }
				{ print "go_link_flags: unhandled flag " $0 > "/dev/stderr"; bad = 1 }
				END { exit bad }' | awk '!seen[$0]++'
		fi
		echo "    export *"
		echo "}"
	} >"$file"
}

if [[ $slice == macos-arm64_x86_64 ]]; then
	"$0" macos-arm64 "$out"
	"$0" macos-amd64 "$out"
	out=$(cd "$out" && pwd)
	mkdir -p "$out/$slice"
	lipo -create "$out/macos-arm64/libsilodirect.a" "$out/macos-amd64/libsilodirect.a" -output "$out/$slice/libsilodirect.a"
	cp "$out/macos-arm64/libsilodirect.h" "$out/macos-arm64/module.modulemap" "$out/$slice/"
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
# The SDK and minimum ride in CC, not the environment: Go's build cache keys cgo objects on CC and the CGO_* flags, never on
# what clangwrap.sh reads from the environment. With them outside CC, the four GOOS=ios slices shared one set of cached C
# objects, and the archive built second carried the first one's platform. For the same reason CC names the compiler's
# version and the SDK's build: Go would key on the compiler's version itself, but it asks the first word of CC, which is env.
# Without them a cache filled by one Xcode would serve another's objects.
# -trimpath strips the checkout's path from Go's output and -ffile-prefix-map from the C objects' debug info, so two
# checkouts at different paths build the same bytes. CGO_CFLAGS replaces cgo's default, which is -O2 -g.
# The rest makes every build of a commit the same bytes:
#   - The second -ffile-prefix-map writes the SDK paths in that debug info as if Xcode were at its default location, so a
#     runner's /Applications/Xcode_<version>.app and a Mac's /Applications/Xcode.app give the same bytes for one Xcode version.
#     The folder comes from xcrun, which resolves it as clang sees it (no symlink, no trailing slash).
#   - ZERO_AR_DATE=1 is for the ar that Go's linker runs to write the archive: without it the archive's symbol table member
#     carries the time of the build and the uid and gid of whoever ran it.
#   - -buildid= leaves out Go's build ID, which hashes the build's flags, and so the checkout's path in CGO_CFLAGS.
#   - -buildvcs=false leaves out the git state Go stamps into the build: the commit, whether the tree has changes, and a
#     version taken from the tags, which tagging a release would change.
#   - The umask at the top fixes the file modes that ar records for each member.
platform_path=$(xcrun --sdk "$sdk" --show-sdk-platform-path)
developer=${platform_path%/Platforms/*}
clang_version=$(xcrun --sdk "$sdk" clang --version | head -n 1 | shasum -a 256 | cut -c1-16)
sdk_build=$(xcrun --sdk "$sdk" --show-sdk-build-version)
ZERO_AR_DATE=1 CGO_ENABLED=1 GOOS=$goos GOARCH=$goarch \
	CC="env APPLE_SDK=$sdk APPLE_MIN=$min APPLE_CLANG=$clang_version APPLE_SDK_BUILD=$sdk_build $root/scripts/clangwrap.sh" \
	CGO_CFLAGS="-O2 -g -ffile-prefix-map=$root=. -ffile-prefix-map=$developer=/Applications/Xcode.app/Contents/Developer" \
	go build -trimpath -buildvcs=false -ldflags=-buildid= -buildmode=c-archive -o "$out/$slice/libsilodirect.a" ./cabi

flagtext=$(CGO_ENABLED=1 GOOS=$goos GOARCH=$goarch go_link_flags) || {
	echo "FAIL $slice: could not read the link flags of the Go packages" >&2
	exit 1
}
flags=()
if [[ -n $flagtext ]]; then
	while IFS= read -r flag; do flags+=("$flag"); done <<<"$flagtext"
fi
echo "-- link flags the archive needs: ${flags[*]-none}"
write_modulemap "$out/$slice/module.modulemap" ${flags[@]+"${flags[@]}"}
check_slice "$out/$slice/libsilodirect.a" "$out/$slice/libsilodirect.h" "$platform" "$arch" "$sdk" "$min" ${flags[@]+"${flags[@]}"}
