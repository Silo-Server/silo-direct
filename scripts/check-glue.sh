#!/usr/bin/env bash
# Fails unless the Swift package's ShunpikeDevice target equals shunpike's Swift glue, byte for byte.
#
# Usage: scripts/check-glue.sh [SHUNPIKE_DIR [COPY_DIR]]
#   SHUNPIKE_DIR  the shunpike tree to compare with; default: the shunpike version this module builds against (`go list -m`)
#   COPY_DIR      the copy to check; default: apple/Sources/ShunpikeDevice (the build step file passes a changed copy once, to
#                 show that the check refuses it)
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)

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
copy=${2:-$root/apple/Sources/ShunpikeDevice}
[[ -d $src ]] || {
	echo "FAIL check-glue: $src does not exist" >&2
	exit 1
}
[[ -d $copy ]] || {
	echo "FAIL check-glue: $copy does not exist: run scripts/vendor-glue.sh" >&2
	exit 1
}

# The glue's README is for readers of shunpike; the copy leaves it out.
if diff -r -x README.md "$src" "$copy"; then
	echo "ok check-glue: $copy equals $src"
else
	echo "FAIL check-glue: $copy differs from $src (diff above): run scripts/vendor-glue.sh" >&2
	exit 1
fi
