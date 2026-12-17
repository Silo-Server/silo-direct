#!/usr/bin/env bash
# Writes the Package.swift that a release tag's commit carries at the repository root, so SwiftPM resolves the repository by
# URL and version: apple/Package.swift with its two "release:" lines changed.
#
# Usage: scripts/release-manifest.sh OUT_FILE URL CHECKSUM
#        scripts/release-manifest.sh OUT_FILE --zip PATH
#   OUT_FILE  the manifest to write (Package.swift at the root of the release commit)
#   URL       where the release serves SiloDirectC.xcframework.zip; CHECKSUM is its SwiftPM checksum (its SHA-256)
#   --zip     names a zip in the repository by its path from the root instead, for a check before the release is published:
#             SwiftPM takes a local zip as a binary target, so a throwaway repository can stand in for the tag
#
# The sources line points into apple/, so the root manifest builds the same targets from the same files as
# apple/Package.swift does. The script fails unless each marked line occurs exactly once.
set -euo pipefail

out=${1:?usage: release-manifest.sh OUT_FILE URL CHECKSUM | OUT_FILE --zip PATH}
root=$(cd "$(dirname "$0")/.." && pwd)
manifest=$root/apple/Package.swift

if [[ ${2:-} == --zip ]]; then
	zip=${3:?usage: release-manifest.sh OUT_FILE --zip PATH}
	binary="let siloDirectC = Target.binaryTarget(name: \"SiloDirectC\", path: \"$zip\") // release: binary target"
else
	url=${2:?usage: release-manifest.sh OUT_FILE URL CHECKSUM}
	checksum=${3:?usage: release-manifest.sh OUT_FILE URL CHECKSUM}
	[[ $url == https://* ]] || {
		echo "FAIL release-manifest: SwiftPM fetches a binary target only over https, not $url" >&2
		exit 1
	}
	[[ $checksum =~ ^[0-9a-f]{64}$ ]] || {
		echo "FAIL release-manifest: the checksum is not a SHA-256 in hex: $checksum" >&2
		exit 1
	}
	binary="let siloDirectC = Target.binaryTarget(name: \"SiloDirectC\", url: \"$url\", checksum: \"$checksum\") // release: binary target"
fi
[[ $binary != *\\* ]] || {
	echo "FAIL release-manifest: a backslash would end up in a Swift string literal: $binary" >&2
	exit 1
}

for marker in 'release: sources' 'release: binary target'; do
	count=$(grep -c "// $marker\$" "$manifest" || true)
	[[ $count == 1 ]] || {
		echo "FAIL release-manifest: apple/Package.swift has $count lines ending in '// $marker', want 1" >&2
		exit 1
	}
done

# awk, not sed: the URL holds characters sed would read as its own syntax. The generated note goes after the first line,
# which must stay the swift-tools-version comment.
awk -v binary="$binary" '
	NR == 2 { print "// Written by scripts/release-manifest.sh from apple/Package.swift for a release tag; edit that file, not this one." }
	/\/\/ release: sources$/ { print "let sources = \"apple/Sources\" // release: sources"; next }
	/\/\/ release: binary target$/ { print binary; next }
	{ print }
' "$manifest" >"$out"
echo "ok release-manifest: $out"
