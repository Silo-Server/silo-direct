#!/usr/bin/env bash
# Fails unless every LOAD segment of every named ELF file is aligned to 0x4000 (16 KB), as Android 15+ devices
# with 16 KB pages need.
#
# Usage: scripts/check-elf-align.sh FILE...
#
# Reads the segments with the NDK's llvm-readelf: $LLVM_READELF, else the one under $ANDROID_NDK_HOME.
set -euo pipefail

want=0x4000
readelf=${LLVM_READELF:-${ANDROID_NDK_HOME:+$ANDROID_NDK_HOME/toolchains/llvm/prebuilt/linux-x86_64/bin/llvm-readelf}}
[[ -n $readelf && -x $readelf ]] || {
	echo "check-elf-align: no llvm-readelf: set LLVM_READELF or ANDROID_NDK_HOME" >&2
	exit 2
}
(($# > 0)) || {
	echo "usage: check-elf-align.sh FILE..." >&2
	exit 2
}

fail=0
for f in "$@"; do
	segments=$("$readelf" -lW "$f") || {
		echo "FAIL $f: llvm-readelf failed" >&2
		fail=1
		continue
	}
	# A LOAD row ends with its alignment.
	loads=$(awk '$1 == "LOAD" { print }' <<<"$segments")
	if [[ -z $loads ]]; then
		echo "FAIL $f: no LOAD segment" >&2
		fail=1
		continue
	fi
	bad=$(awk -v want="$want" '$NF != want { print "  " $0 }' <<<"$loads")
	if [[ -n $bad ]]; then
		echo "FAIL $f: LOAD segments not aligned to $want:" >&2
		echo "$bad" >&2
		fail=1
		continue
	fi
	echo "ok $f: $(wc -l <<<"$loads" | tr -d ' ') LOAD segments, all aligned to $want"
done
exit "$fail"
