#!/usr/bin/env bash
# Writes the third-party notices of the Go code the bundle's binaries link: the license files of every module whose
# packages go into the Apple archive or the Android library, and the Go distribution's own.
#
# Usage: scripts/third-party-notices.sh OUT_FILE
#        scripts/third-party-notices.sh --check FILE
#   OUT_FILE  receives the notices (THIRD_PARTY_NOTICES.txt at the repository root is this script's output)
#   --check   fails unless FILE equals what the script would write now: CI runs it, so a go.mod change that adds, drops or
#             moves a module fails until the file is written again
#
# The module list comes from the package graph, not from go.mod: `go list -deps` of what each binary builds, for each
# GOOS/GOARCH it ships for, with cgo on as in the builds:
#   - Apple, scripts/build-apple.sh: ./cabi for ios/arm64 (device and simulator, tvOS too: Go builds tvOS as GOOS=ios),
#     darwin/arm64 and darwin/amd64.
#   - Android, scripts/build-android.sh: ./silodirect and the two packages gomobile's generated main package imports,
#     golang.org/x/mobile/bind/java and golang.org/x/mobile/bind/seq, for android/arm64, android/arm and android/amd64.
# A module in go.mod that no shipped package imports (a test or tool dependency) is not listed, because no binary carries it.
#
# Per module it copies the license files at the module's root (LICENSE*, LICENCE*, COPYING*, NOTICE*, PATENTS*, any case)
# and any in a folder between the root and a linked package (such as a forked package that keeps its own license), and
# fails when a module has none. A replaced module is listed under its own path with the replacement's license files, since
# the replacement's code is what links. The license name in the index is read from the root file's text; the text is what
# counts.
#
# The output names no path on the machine that ran it, so it is the same wherever the module cache is. Needs Go.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

check=
if [[ ${1:-} == --check ]]; then
	check=${2:?usage: third-party-notices.sh --check FILE}
else
	out=${1:?usage: third-party-notices.sh OUT_FILE}
fi

main=$(go list -m -f '{{.Path}}')

# GOOS/GOARCH PACKAGE...
targets=(
	"ios/arm64 ./cabi"
	"darwin/arm64 ./cabi"
	"darwin/amd64 ./cabi"
	"android/arm64 ./silodirect golang.org/x/mobile/bind/java golang.org/x/mobile/bind/seq"
	"android/arm ./silodirect golang.org/x/mobile/bind/java golang.org/x/mobile/bind/seq"
	"android/amd64 ./silodirect golang.org/x/mobile/bind/java golang.org/x/mobile/bind/seq"
)

# One line per linked package outside the standard library and this module, its fields split by "|" (not a tab: read joins
# adjacent tabs, and the two replacement fields are empty for most modules; no module path, version or folder holds a "|"):
# MODULE|VERSION|REPLACEMENT|REPLACEMENT_VERSION|MODULE_DIR|PACKAGE_DIR
# shellcheck disable=SC2016 # the braces are Go template actions, not shell expansions
format='{{if and .Module (not .Standard)}}{{.Module.Path}}|{{.Module.Version}}|{{with .Module.Replace}}{{.Path}}|{{.Version}}{{else}}|{{end}}|{{.Module.Dir}}|{{.Dir}}{{end}}'
packages=$(
	for target in "${targets[@]}"; do
		read -r platform pkgs <<<"$target"
		# shellcheck disable=SC2086 # pkgs is a list of package patterns
		CGO_ENABLED=1 GOOS=${platform%/*} GOARCH=${platform#*/} go list -deps -f "$format" $pkgs
	done | awk -F'|' -v main="$main" 'NF && $1 != main' | LC_ALL=C sort -u
)
[[ -n $packages ]] || {
	echo "FAIL third-party-notices: go list found no third-party package" >&2
	exit 1
}

# license_files DIR: the license files directly in DIR, one name per line, sorted.
license_files() {
	# A source file such as license_test.go is not one.
	find "$1" -maxdepth 1 -type f | sed 's|.*/||' | grep -iE '^(licen[cs]e|copying|notice|patents)([._-].*)?$' |
		grep -viE '\.(go|s|c|h|cc|py|sh|json|ya?ml|toml)$' | LC_ALL=C sort || true
}

# license_name FILE: the license a root license file holds, by its distinctive wording.
license_name() {
	local text
	text=$(tr -s '[:space:]' ' ' <"$1")
	case $text in
	*"Apache License"*"Version 2.0"*) echo Apache-2.0 ;;
	*"Mozilla Public License"*"2.0"*) echo MPL-2.0 ;;
	*"Permission is hereby granted, free of charge"*) echo MIT ;;
	*"Permission to use, copy, modify, and/or distribute this software for any purpose with or without fee"*) echo ISC ;;
	*"Permission to use, copy, modify, and distribute this software for any purpose with or without fee"*) echo ISC ;;
	*"Redistribution and use in source and binary forms"*"Neither the name"*) echo BSD-3-Clause ;;
	*"Redistribution and use in source and binary forms"*"names of its contributors may"*) echo BSD-3-Clause ;;
	*"Redistribution and use in source and binary forms"*) echo BSD-2-Clause ;;
	*) echo "not recognized, see the text" ;;
	esac
}

goroot=$(go env GOROOT)
goversion=$(go env GOVERSION)
modules=$(cut -d'|' -f1 <<<"$packages" | LC_ALL=C sort -u)

index=$(mktemp)
texts=$(mktemp)
rendered=$(mktemp)
trap 'rm -f "$index" "$texts" "$rendered"' EXIT

missing=()
for module in $modules; do
	rows=$(awk -F'|' -v m="$module" '$1 == m' <<<"$packages")
	IFS='|' read -r _ version replacement replacement_version moddir _ <<<"$(head -n 1 <<<"$rows")"

	# The folders to read: the module's root, then every folder between it and a linked package, each once.
	dirs=(.)
	while IFS= read -r pkgdir; do
		rel=${pkgdir#"$moddir"}
		rel=${rel#/}
		while [[ -n $rel && $rel != . ]]; do
			dirs+=("$rel")
			[[ $rel == */* ]] && rel=${rel%/*} || rel=
		done
	done < <(cut -d'|' -f6 <<<"$rows")
	dirs_sorted=$(printf '%s\n' "${dirs[@]}" | LC_ALL=C sort -u)

	found=()
	while IFS= read -r dir; do
		while IFS= read -r name; do
			[[ -n $name ]] || continue
			if [[ $dir == . ]]; then found+=("$name"); else found+=("$dir/$name"); fi
		done < <(license_files "$moddir/$dir")
	done <<<"$dirs_sorted"
	if ((${#found[@]} == 0)); then
		missing+=("$module")
		continue
	fi

	name="not recognized, see the text"
	for file in "${found[@]}"; do
		if [[ $file != */* ]] && grep -qiE '^(licen[cs]e|copying)' <<<"$file"; then
			name=$(license_name "$moddir/$file")
			break
		fi
	done

	from=$module@$version
	[[ -z $replacement ]] || from="$module@$version, replaced by $replacement@$replacement_version"
	printf -- '- %s: %s (%s)\n' "$from" "$name" "${found[*]}" >>"$index"
	for file in "${found[@]}"; do
		{
			printf '\n================================================================================\n'
			printf '%s: %s\n' "${replacement:-$module}" "$file"
			printf '================================================================================\n\n'
			cat "$moddir/$file"
		} >>"$texts"
	done
done

if ((${#missing[@]} > 0)); then
	echo "FAIL third-party-notices: no license file in: ${missing[*]}" >&2
	exit 1
fi

go_files=()
for file in LICENSE PATENTS; do
	[[ -f $goroot/$file ]] && go_files+=("$file")
done
((${#go_files[@]} > 0)) || {
	echo "FAIL third-party-notices: no LICENSE in GOROOT ($goroot)" >&2
	exit 1
}

render() {
	cat <<EOF
Third-party notices for Silo Direct

Silo Direct's Apple XCFramework and Android AAR each carry a Go library. That library links the Go runtime and
standard library and the Go modules below, so the binaries redistribute them. Silo Direct's own license is in LICENSE.

scripts/third-party-notices.sh writes this file from the package graph of what each binary builds (see the script for
the targets). Do not edit it by hand: run the script again after go.mod changes.

The Swift glue in the Swift package (ShunpikeDevice) and the Kotlin glue in the AAR come from the
github.com/darthShadow/shunpike module listed below, under its license.

Go distribution: $goversion, $(license_name "$goroot/LICENSE") (${go_files[*]})

Modules ($(wc -l <"$index" | tr -d ' ')):

$(cat "$index")
EOF
	for file in "${go_files[@]}"; do
		printf '\n================================================================================\n'
		printf 'Go %s: %s\n' "$goversion" "$file"
		printf '================================================================================\n\n'
		cat "$goroot/$file"
	done
	cat "$texts"
}

render >"$rendered"
if [[ -n $check ]]; then
	if diff -u "$check" "$rendered" >"$texts"; then
		echo "ok third-party-notices: $check is current"
	else
		head -n 60 "$texts" >&2
		echo "FAIL third-party-notices: $check differs from the module graph (diff above, + is current): run scripts/third-party-notices.sh $check" >&2
		exit 1
	fi
else
	cp "$rendered" "$out"
	echo "ok third-party-notices: $(wc -l <"$index" | tr -d ' ') modules and the Go distribution in $out"
fi
