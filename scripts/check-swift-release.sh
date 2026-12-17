#!/usr/bin/env bash
# Checks the Swift package a release would publish, before it is published: an app resolves it by URL and version and links
# it.
#
# Usage: scripts/check-swift-release.sh OUT_DIR VERSION ZIP
#   OUT_DIR  receives silo-direct/ (the stand-in repository) and the consumer's folders (scripts/check-apple-consumer.sh)
#   VERSION  the release's version, such as 0.1.0; the stand-in is tagged vVERSION
#   ZIP      the SiloDirectC.xcframework.zip the release would publish (scripts/build-xcframework.sh)
#
# The stand-in is a git repository with this checkout's commit plus what the release commit adds: the root Package.swift
# (scripts/release-manifest.sh). Its binary target names the zip, committed beside it, by path, because the release URL does
# not serve it yet; the published manifest differs only in that line, and release.yml checks the published one after it
# publishes. A consumer then depends on file://OUT_DIR/silo-direct at exactly VERSION, links SiloDirect beside a second
# static XCFramework and builds for the iOS simulator. Needs macOS with Xcode and git.
set -euo pipefail

out=${1:?usage: check-swift-release.sh OUT_DIR VERSION ZIP}
version=${2:?usage: check-swift-release.sh OUT_DIR VERSION ZIP}
zip=${3:?usage: check-swift-release.sh OUT_DIR VERSION ZIP}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)
[[ -f $zip ]] || {
	echo "FAIL check-swift-release: $zip does not exist: run scripts/build-xcframework.sh" >&2
	exit 1
}

# Named silo-direct, as the GitHub repository is, so the consumer names the package the way an app does.
stand_in=$out/silo-direct
rm -rf "$stand_in"
git clone --quiet --no-checkout "$root" "$stand_in"
git -C "$stand_in" checkout --quiet --detach "$(git -C "$root" rev-parse HEAD)"
cp "$zip" "$stand_in/SiloDirectC.xcframework.zip"
"$root/scripts/release-manifest.sh" "$stand_in/Package.swift" --zip SiloDirectC.xcframework.zip
git -C "$stand_in" add Package.swift SiloDirectC.xcframework.zip
git -C "$stand_in" -c user.name=check-swift-release -c user.email=check-swift-release@localhost \
	commit --quiet -m "Stand-in for the release commit of $version"
git -C "$stand_in" tag "v$version"

"$root/scripts/check-apple-consumer.sh" "$out" "file://$stand_in" "$version"
echo "ok check-swift-release: the package resolves as file://$stand_in at $version and links"
