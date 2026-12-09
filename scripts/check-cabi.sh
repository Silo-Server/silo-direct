#!/usr/bin/env bash
# Builds the C ABI as a linux/amd64 c-archive, checks that the archive defines exactly the functions the generated header
# declares, and builds and runs a C program that creates, reads and closes a client through that header.
#
# Usage: scripts/check-cabi.sh OUT_DIR
#        scripts/check-cabi.sh --parity HEADER ARCHIVE
#   OUT_DIR  receives libsilodirect.a, libsilodirect.h and the test program
#   --parity checks only the header against the archive and exits 1 on any difference; the build step file runs it once on
#            a header with an invented function, to show the check refuses a bad input.
#
# Needs Go with cgo, gcc and nm (the gocheck image has them).
set -euo pipefail

# parity HEADER ARCHIVE: every silodirect_ function the header declares is defined in the archive, and the archive defines no
# other silodirect_ function (an export that the header does not show would be an ABI nobody can call).
parity() {
	local header=$1 archive=$2 declared defined
	declared=$(awk '/^extern / && match($0, /silodirect_[a-z_]+\(/) { print substr($0, RSTART, RLENGTH - 1) }' "$header" | sort -u)
	defined=$(nm -g --defined-only "$archive" 2>/dev/null | awk '$2 == "T" && $3 ~ /^silodirect_/ { print $3 }' | sort -u)
	[[ -n $declared ]] || {
		echo "FAIL $header declares no silodirect function" >&2
		return 1
	}
	if [[ $declared != "$defined" ]]; then
		echo "FAIL the header and the archive disagree (< header only, > archive only):" >&2
		diff <(echo "$declared") <(echo "$defined") >&2 || true
		return 1
	fi
	echo "ok $archive: $(wc -l <<<"$declared" | tr -d ' ') functions, the header and the archive agree"
}

if [[ ${1:-} == --parity ]]; then
	parity "${2:?usage: check-cabi.sh --parity HEADER ARCHIVE}" "${3:?usage: check-cabi.sh --parity HEADER ARCHIVE}"
	exit
fi

out=${1:?usage: check-cabi.sh OUT_DIR}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)

cd "$root"
CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -trimpath -buildmode=c-archive -o "$out/libsilodirect.a" ./cabi
parity "$out/libsilodirect.h" "$out/libsilodirect.a"
gcc -Wall -Werror -std=c11 -I "$out" "$root/cabi/test/header_test.c" "$out/libsilodirect.a" -pthread -o "$out/header_test"
"$out/header_test"
