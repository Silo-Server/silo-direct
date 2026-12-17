#!/usr/bin/env bash
# Puts a release together from what CI built: the files to attach, the root Package.swift of the release commit and the
# release notes. release.yml runs it; it publishes nothing.
#
# Usage: scripts/release-assemble.sh BUILT_DIR VERSION OUT_DIR [REPOSITORY]
#   BUILT_DIR   the artifacts of release.yml's run, one folder each: apple/ (SiloDirectC.xcframework.zip, checksum.txt,
#               toolchain.txt), apple-rebuild/ (checksum.txt of a second build on another runner), android-api24/ and
#               android-api36/ (the AAR, POM and module file each API level's job built)
#   VERSION     the release's version, such as 0.1.0; the tag is vVERSION
#   OUT_DIR     receives assets/ (the files to attach, with SHA256SUMS), Package.swift and notes.md
#   REPOSITORY  owner/name on GitHub; default Silo-Server/silo-direct
#
# It fails when the zip's checksum is not the one its build recorded, when a file is missing, when THIRD_PARTY_NOTICES.txt
# no longer matches the module graph, or when the binaries hold an absolute path of a build machine it does not expect.
# Whether two builds matched it reports in the notes rather than failing: the notes say so plainly either way. Needs Go,
# git, unzip and strings.
set -euo pipefail

usage="usage: release-assemble.sh BUILT_DIR VERSION OUT_DIR [REPOSITORY]"
built=${1:?$usage}
version=${2:?$usage}
out=${3:?$usage}
repository=${4:-Silo-Server/silo-direct}
root=$(cd "$(dirname "$0")/.." && pwd)
built=$(cd "$built" && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)
cd "$root"

tag=v$version
url=https://github.com/$repository
download=$url/releases/download/$tag
artifact=direct-android-$version
commit=$(git rev-parse HEAD)

fail() {
	echo "FAIL release-assemble: $*" >&2
	exit 1
}
sha256() {
	if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi
}
need() {
	[[ -f $1 ]] || fail "$1 is missing"
}

assets=$out/assets
rm -rf "$assets"
mkdir -p "$assets"

echo "-- the files to attach"
need "$built/apple/SiloDirectC.xcframework.zip"
need "$built/apple/checksum.txt"
checksum=$(tr -d '[:space:]' <"$built/apple/checksum.txt")
[[ $(sha256 "$built/apple/SiloDirectC.xcframework.zip") == "$checksum" ]] ||
	fail "the zip's SHA-256 is not the checksum its build recorded ($checksum)"
cp "$built/apple/SiloDirectC.xcframework.zip" "$assets/"
for ext in aar module pom; do
	need "$built/android-api36/$artifact.$ext"
	cp "$built/android-api36/$artifact.$ext" "$assets/"
done
scripts/third-party-notices.sh --check THIRD_PARTY_NOTICES.txt
cp LICENSE THIRD_PARTY_NOTICES.txt "$assets/"
sums=$(cd "$assets" && for file in *; do echo "$(sha256 "$file")  $file"; done)
echo "$sums" >"$assets/SHA256SUMS"
cat "$assets/SHA256SUMS"

echo "-- the release commit's Package.swift"
scripts/release-manifest.sh "$out/Package.swift" "$download/SiloDirectC.xcframework.zip" "$checksum"

echo "-- two builds of each"
again=$(tr -d '[:space:]' <"$built/apple-rebuild/checksum.txt" 2>/dev/null || true)
if [[ $again == "$checksum" ]]; then
	apple_repro="Two builds on separate GitHub macOS runners, one of them without the Go build cache, made the same zip, byte for byte."
else
	apple_repro="Two builds on separate GitHub macOS runners made different zips: the published one has checksum \`$checksum\`, the other \`${again:-none recorded}\`. The published zip is the one the checks ran on."
fi
android_diff=()
for ext in aar module pom; do
	need "$built/android-api24/$artifact.$ext"
	[[ $(sha256 "$built/android-api24/$artifact.$ext") == $(sha256 "$built/android-api36/$artifact.$ext") ]] || android_diff+=("$ext")
done
if ((${#android_diff[@]} == 0)); then
	android_repro="Two builds on separate GitHub Ubuntu runners, one of them without the Go build cache, made the same AAR, POM and module file, byte for byte."
else
	android_repro="Two builds on separate GitHub Ubuntu runners differed in: ${android_diff[*]}. The published files are one of the two, and SHA256SUMS lists them."
fi
echo "Apple: $apple_repro"
echo "Android: $android_repro"

echo "-- absolute paths in the binaries"
scan=$(mktemp -d)
trap 'rm -rf "$scan"' EXIT
unzip -q -o "$assets/$artifact.aar" 'jni/*' -d "$scan/aar"
unzip -q -o "$assets/SiloDirectC.xcframework.zip" -d "$scan/xcframework"
android_libs=("$scan"/aar/jni/*/libgojni.so)
apple_libs=("$scan"/xcframework/SiloDirectC.xcframework/*/libsilodirect.a)
[[ ${#android_libs[@]} == 3 && -f ${android_libs[0]} ]] || fail "the AAR does not hold libgojni.so for three ABIs"
[[ ${#apple_libs[@]} == 5 && -f ${apple_libs[0]} ]] || fail "the XCFramework does not hold libsilodirect.a for five slices"
# The folders where a build machine keeps users, checkouts, tools and temporary files, on GitHub's runners and on a Mac. A
# path is matched wherever it occurs, since Go stores its strings back to back; these prefixes are specific enough that a
# Go import path such as tailscale.com/types/opt/bool.go does not match.
machine='(/home/|/Users/|/root/|/Volumes/|/private/var/|/var/folders/|/tmp/|/opt/hostedtoolcache|/opt/homebrew|/usr/local/lib/android|/usr/local/Cellar|/github/|/__w/|/Applications/|/Library/Developer)'
# paths OUT FILE...: writes to OUT each distinct path under those folders in the files, cut to its first four parts, a tab,
# and the number of times it occurs.
paths() {
	local out=$1
	shift
	strings -a "$@" >"$scan/strings.txt"
	grep -oE "$machine"'[^[:space:]"'"'"'()<>]*' "$scan/strings.txt" >"$scan/matches.txt" || [[ $? == 1 ]]
	awk -F/ '{ p = "/" $2; for (i = 3; i <= 5 && i <= NF; i++) p = p "/" $i; print p }' "$scan/matches.txt" |
		LC_ALL=C sort | uniq -c | awk '{ print $2 "\t" $1 }' >"$out"
}
paths "$scan/android-paths.txt" "${android_libs[@]}"
paths "$scan/apple-paths.txt" "${apple_libs[@]}"
printf 'Android:\n'
cat "$scan/android-paths.txt"
printf 'Apple:\n'
cat "$scan/apple-paths.txt"

echo "-- the notes"
toolchain() { [[ -f $built/apple/toolchain.txt ]] && sed -n "s/^$1=//p" "$built/apple/toolchain.txt" || true; }
xcode=$(toolchain xcode)
gobuilt=$(toolchain go)
contract=$(find contract -name 'v[0-9]*.md' | sed 's|.*/||; s|\.md$||' | sort -V | tail -n 1)
ios=$(sed -n 's/.*\.iOS(\.v\([0-9][0-9]*\)).*/\1/p' apple/Package.swift)
tvos=$(sed -n 's/.*\.tvOS("\([0-9.]*\)").*/\1/p' apple/Package.swift)
macos=$(sed -n 's/.*\.macOS("\([0-9.]*\)").*/\1/p' apple/Package.swift)
minsdk=$(sed -n 's/^ *minSdk = \([0-9][0-9]*\)$/\1/p' android/library/build.gradle.kts)
compilesdk=$(sed -n 's/^ *compileSdk = \([0-9][0-9]*\)$/\1/p' android/library/build.gradle.kts)
ndk=$(sed -n 's/^silodirect\.ndkVersion=//p' android/gradle.properties)
agp=$(sed -n 's/.*id("com.android.library") version "\([^"]*\)".*/\1/p' android/build.gradle.kts)
kotlin=$(sed -n 's/.*id("org.jetbrains.kotlin.android") version "\([^"]*\)".*/\1/p' android/build.gradle.kts)
gomod=go$(sed -n 's/^go //p' go.mod)
gomobile=$(go list -m -f '{{.Version}}' golang.org/x/mobile)
shunpike=$(go list -m -f '{{.Version}}' github.com/darthShadow/shunpike)
# Every path the scan finds must be one of these, each with what it is: PREFIX|WHAT. Anything else fails the release, since
# it would be a path of the machine that built it.
known=(
	"/home/runner/work/|the folder this release was built from on GitHub's runner, which Go records in the build information: gomobile builds through a module that replaces silo-direct with that folder"
	"/Volumes/Android/buildbot|part of the NDK linker's version string, the same in every build with NDK $ndk"
	"/Applications/Xcode.app/Contents/Developer|the SDK in the C debug information, written as Xcode's default location whatever folder the runner's Xcode is in"
	"/tmp/go-build|the name Go gives its temporary build folder in place of the real one"
)
# explain FILE: one Markdown list item per path in FILE (from paths), with what it is; fails on a path no entry explains.
explain() {
	local path count entry what
	while IFS=$'\t' read -r path count; do
		what=
		for entry in "${known[@]}"; do
			[[ $path == "${entry%%|*}"* ]] && what=${entry#*|}
		done
		[[ -n $what ]] || fail "the binaries hold $path ($count times), which is not a path this script knows to expect"
		echo "  - \`$path\` ($count): $what."
	done <"$1"
}
android_explained=$(explain "$scan/android-paths.txt")
apple_explained=$(explain "$scan/apple-paths.txt")
aar_sha=$(sha256 "$assets/$artifact.aar")
module_sha=$(sha256 "$assets/$artifact.module")
for value in "$contract" "$ios" "$tvos" "$macos" "$minsdk" "$compilesdk" "$ndk" "$agp" "$kotlin" "$gomobile" "$shunpike"; do
	[[ -n $value ]] || fail "could not read a version or floor for the notes from the repository"
done

cat >"$out/notes.md" <<EOF
Silo Direct $version: the bundle that carries Silo media over a Direct connection, for Apple and Android apps. It is one Go library (this repository's adapter over [shunpike](https://github.com/darthShadow/shunpike) $shunpike) with a Swift client, \`SiloDirectClient\`, over an XCFramework, and a Kotlin client over an AAR.

It implements [client contract ${contract}](https://github.com/$repository/blob/$tag/contract/${contract}.md). Start there: it lists what an app does, in order, beginning with the platform floors and settings in step 1.

Built from commit $commit. The tag's commit adds one file to it, the root \`Package.swift\`, which names this release's XCFramework zip by URL and checksum.

## Platforms and toolchains

| | Apple | Android |
|---|---|---|
| Minimum OS | iOS $ios, tvOS $tvos, macOS $macos | API $minsdk |
| Architectures | iOS and tvOS arm64 (device and simulator), macOS arm64 and x86_64 | arm64-v8a, armeabi-v7a, x86_64 |
| Built with | ${gobuilt:-$gomod}, ${xcode:-Xcode (not recorded)} | $gomod, gomobile $gomobile, NDK $ndk, Android Gradle plugin $agp, Kotlin $kotlin, compileSdk $compilesdk |
| An app builds with | Xcode 26 or later, since the tvOS and macOS floors are 26.0; the release's checks build an app with ${xcode:-the Xcode above} | the classes are Kotlin $kotlin and Java 17 bytecode; the release's checks build an app with Android Gradle plugin $agp and Kotlin $kotlin |

An app carries one Go library: the bundle brings its own Go runtime, so an app that already ships another Go library cannot add this one (contract step 1).

## Use it in an app

### Apple, with Swift Package Manager

\`\`\`swift
dependencies: [
    .package(url: "$url", exact: "$version"),
],
// in the target:
.product(name: "SiloDirect", package: "silo-direct"),
\`\`\`

With XcodeGen:

\`\`\`yaml
packages:
  SiloDirect:
    url: $url
    exactVersion: $version
\`\`\`

SwiftPM downloads \`SiloDirectC.xcframework.zip\` from this release and checks it against the checksum in the tag's \`Package.swift\`. The XCFramework's module map links the system frameworks the Go runtime needs, so no linker setting is required.

### Android, with Gradle

The release serves the AAR, its POM and its Gradle module file, with no credentials. Gradle reads them as an Ivy repository over this release's downloads, and takes the dependencies (\`kotlinx-coroutines-core\`) from the module file. In \`settings.gradle.kts\`:

\`\`\`kotlin
dependencyResolutionManagement {
    repositories {
        exclusiveContent {
            forRepository {
                ivy {
                    name = "SiloDirect"
                    url = uri("$url/releases/download")
                    patternLayout { artifact("v[revision]/[artifact]-[revision](-[classifier]).[ext]") }
                    metadataSources { gradleMetadata() }
                }
            }
            filter { includeModule("org.siloserver", "direct-android") }
        }
        google()
        mavenCentral()
    }
}
\`\`\`

and depend on \`org.siloserver:direct-android:$version\`. For Gradle's dependency verification, the two files it checks are:

\`\`\`
$artifact.aar     sha256 $aar_sha
$artifact.module  sha256 $module_sha
\`\`\`

The POM needs no entry: with this repository Gradle never reads it, and from a Maven repository it reads the POM only to find the module file and does not verify it.

## Files

\`\`\`
$(cat "$assets/SHA256SUMS")
\`\`\`

## Reproducible builds and embedded paths

- Apple: $apple_repro
- Android: $android_repro

Absolute paths in the binaries under the folders where a build machine keeps users, checkouts, tools and temporary files, cut to four parts, with how often each occurs and what it is:

- Android libraries:
${android_explained:-  - none}
- Apple archives:
${apple_explained:-  - none}

## License

Silo Direct is licensed under BSD-3-Clause (\`LICENSE\`). The binaries link the Go runtime and the Go modules listed in \`THIRD_PARTY_NOTICES.txt\`, so an app that ships the bundle ships their notices too.
EOF

echo "ok release-assemble: $(find "$assets" -type f | wc -l | tr -d ' ') files, Package.swift and notes.md in $out"
