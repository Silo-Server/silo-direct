#!/usr/bin/env bash
# Copies shunpike's Swift glue into the Swift package's ShunpikeDevice target, replacing what is there.
#
# Usage: scripts/vendor-glue.sh [SHUNPIKE_DIR]
#   SHUNPIKE_DIR  the shunpike tree to copy from; default: the shunpike version this module builds against (`go list -m`)
#
# A Swift package cannot name a source folder outside its own root, so the package carries a copy. The copy is byte for
# byte: scripts/check-glue.sh fails when it differs from the glue of the version in use.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
dest=$root/apple/Sources/ShunpikeDevice

shunpike_dir() {
	local dir
	dir=$(cd "$root" && go list -m -f '{{.Dir}}' github.com/darthShadow/shunpike 2>/dev/null || true)
	if [[ -z $dir ]]; then
		(cd "$root" && go mod download github.com/darthShadow/shunpike)
		dir=$(cd "$root" && go list -m -f '{{.Dir}}' github.com/darthShadow/shunpike)
	fi
	echo "$dir"
}

src=${1:-$(shunpike_dir)}/device/apple
[[ -d $src ]] || {
	echo "FAIL vendor-glue: $src does not exist: the shunpike version in use has no Apple glue" >&2
	exit 1
}

rm -rf "$dest"
mkdir -p "$dest"
cp -R "$src"/. "$dest"/
rm -f "$dest/README.md"
echo "ok vendor-glue: $(find "$dest" -type f | wc -l | tr -d ' ') files from $src"
