#!/usr/bin/env bash
# Writes the third-party notices of the Go code the bundle's binaries link: the license files of every module whose
# packages go into the Apple archive or the Android library, the Go distribution's own, and the copyright notices in source
# file comments that no license file covers.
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
# and any in a folder between the root and a linked package or a file a package embeds (such as a forked package that keeps
# its own license), and fails when a module has none. A replaced module is listed under its own path with the replacement's
# license files, since the replacement's code is what links. The license name in the index is read from the root file's
# text; the text is what counts.
#
# Some code carries its notice only in comments, such as assembly derived from another project or a function ported from
# another library. So the script reads every comment of every file the binaries compile, the standard library's included,
# and takes the holder from each Copyright line. A holder that no Copyright line of a license file in the output names gets
# the comment that names it, from the first file that does, in the last section.
#
# It runs with the Go that go.mod names (its toolchain line, else its go line; CI and the release build with that version)
# and with GOWORK=off, as CI does, and fails when the Go in use is another. The output names no path on the machine that ran
# it, so it is the same wherever the module cache is.
set -euo pipefail
export LC_ALL=C

usage="usage: third-party-notices.sh OUT_FILE | --check FILE"
check=
if [[ ${1:-} == --check ]]; then
	check=${2:?$usage}
	check=$(cd "$(dirname "$check")" && pwd)/$(basename "$check")
else
	out=${1:?$usage}
	out=$(cd "$(dirname "$out")" && pwd)/$(basename "$out")
fi
root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

# The Go version decides the standard library and the version build tags, so it is the one go.mod names. GOTOOLCHAIN=local,
# as CI sets it, means the Go installed must already be that one.
want=$(sed -n 's/^toolchain //p' go.mod)
[[ -n $want ]] || want=go$(sed -n 's/^go //p' go.mod)
export GOWORK=off
[[ ${GOTOOLCHAIN:-} == local ]] || export GOTOOLCHAIN=$want
goversion=$(go env GOVERSION)
[[ $goversion == "$want" ]] || {
	echo "FAIL third-party-notices: go is $goversion, not the $want go.mod names" >&2
	exit 1
}
goroot=$(go env GOROOT)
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

# One line per linked package, its fields split by "|" (not a tab: read joins adjacent tabs, and the two replacement fields
# are empty for most modules; no module path, version, folder or file name holds a "|"):
# MODULE|VERSION|REPLACEMENT|REPLACEMENT_VERSION|MODULE_DIR|PACKAGE_DIR|SOURCES|OTHER
# MODULE is "std" for the standard library. SOURCES lists, space-separated, every source file the package compiles; OTHER
# the files it embeds and the object files it links, whose folders are searched for license files.
# shellcheck disable=SC2016 # the braces are Go template actions, not shell expansions
format='{{if .Standard}}std|||||{{.Dir}}{{else if .Module}}{{.Module.Path}}|{{.Module.Version}}|{{with .Module.Replace}}{{.Path}}|{{.Version}}{{else}}|{{end}}|{{.Module.Dir}}|{{.Dir}}{{end}}|{{range .GoFiles}} {{.}}{{end}}{{range .CgoFiles}} {{.}}{{end}}{{range .SFiles}} {{.}}{{end}}{{range .CFiles}} {{.}}{{end}}{{range .CXXFiles}} {{.}}{{end}}{{range .MFiles}} {{.}}{{end}}{{range .HFiles}} {{.}}{{end}}|{{range .EmbedFiles}} {{.}}{{end}}{{range .SysoFiles}} {{.}}{{end}}'
graph=$(
	for target in "${targets[@]}"; do
		read -r platform pkgs <<<"$target"
		# shellcheck disable=SC2086 # pkgs is a list of package patterns
		CGO_ENABLED=1 GOOS=${platform%/*} GOARCH=${platform#*/} go list -deps -f "$format" $pkgs || exit 1
	done | awk -F'|' -v main="$main" '$1 != "" && $1 != main' | sort -u
)
packages=$(awk -F'|' '$1 != "std"' <<<"$graph" | sort -u)
[[ -n $packages ]] || {
	echo "FAIL third-party-notices: go list found no third-party package" >&2
	exit 1
}

# license_files DIR: the license files directly in DIR, one name per line, sorted.
license_files() {
	# A source file such as license_test.go is not one.
	find "$1" -maxdepth 1 -type f | sed 's|.*/||' | grep -iE '^(licen[cs]e|copying|notice|patents)([._-].*)?$' |
		grep -viE '\.(go|s|c|h|cc|py|sh|json|ya?ml|toml)$' | sort || true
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

# The awk functions both scans share. A Copyright line is one where "Copyright" is followed by "(c)", "©", a year or "The",
# or an SPDX-FileCopyrightText tag ("retain copyright notices" in a license's conditions is not one). holder() takes the
# holder from it: without the years, "(c)" and "All rights reserved", and the whole line when nothing else is left (a
# holder on the next line).
holder_awk='
function is_copyright(line) {
	return line ~ /Copyright[ \t:]*(\([Cc]\)|©|[0-9]|[Tt]he )/ || line ~ /SPDX-FileCopyrightText:/
}
function holder(line,    h) {
	sub(/\r$/, "", line)
	h = line
	if (h ~ /SPDX-FileCopyrightText:/) sub(/^.*SPDX-FileCopyrightText:[ \t]*/, "", h)
	else sub(/^.*Copyright[ \t:]*/, "", h)
	sub(/\*\/.*$/, "", h)
	gsub(/\([Cc]\)|©/, "", h)
	gsub(/[0-9][0-9][0-9][0-9]([ \t]*[-,][ \t]*([0-9]+|present))*/, "", h)
	gsub(/[Aa]ll [Rr]ights [Rr]eserved\.?/, "", h)
	gsub(/[ \t]+/, " ", h)
	gsub(/\|/, "/", h)
	sub(/^[ ,.:;-]+/, "", h)
	sub(/[ ,.;]+$/, "", h)
	if (h == "") {
		h = line
		sub(/^[ \t\/*#]+/, "", h)
		gsub(/[ \t]+/, " ", h)
		gsub(/\|/, "/", h)
	}
	return h
}
'
# The comments of a source file, as comment_awk reads it: runs of lines that are // comments or inside /* */, a run ending
# at a blank line or code. comment_holders reads MODULE|MODULE_DIR|FILE lines and prints HOLDER|MODULE|MODULE_DIR|FILE|LINE
# for each Copyright line in a comment, LINE being where that comment starts. comment_text FILE LINE prints the comment that
# starts at LINE.
comment_awk='
function comment_line(t) {
	sub(/\r$/, "", t)
	sub(/^[ \t]+/, "", t)
	if (inblock) {
		if (index(t, "*/")) inblock = 0
		return 1
	}
	if (t ~ /^\/\//) return 1
	if (t ~ /^\/\*/) {
		if (!index(substr(t, 3), "*/")) inblock = 1
		return 1
	}
	return 0
}
'
comment_holders() {
	awk -F'|' "$holder_awk$comment_awk"'
		{
			inblock = 0; previous = 0; n = 0; start = 0
			while ((getline line < $3) > 0) {
				n++
				if (n == 1) sub(/^\357\273\277/, "", line)
				if (!comment_line(line)) { previous = 0; continue }
				if (!previous) start = n
				previous = 1
				if (is_copyright(line)) print holder(line) "|" $1 "|" $2 "|" $3 "|" start
			}
			close($3)
		}'
}
comment_text() {
	awk -v want="$2" "$comment_awk"'
		NR == 1 { sub(/^\357\273\277/, "") }
		{
			is = comment_line($0)
			if (is && !previous) start = NR
			previous = is
			if (is && start == want) { sub(/\r$/, ""); print }
			else if (start == want && NR > want) exit
		}' "$1"
}

modules=$(cut -d'|' -f1 <<<"$packages" | sort -u)

index=$(mktemp)
texts=$(mktemp)
licenses=$(mktemp)
notices=$(mktemp)
rendered=$(mktemp)
trap 'rm -f "$index" "$texts" "$licenses" "$notices" "$rendered"' EXIT

missing=()
for module in $modules; do
	rows=$(awk -F'|' -v m="$module" '$1 == m' <<<"$packages")
	IFS='|' read -r _ version replacement replacement_version moddir _ <<<"$(head -n 1 <<<"$rows")"

	# The folders to read: the module's root, then every folder between it and a linked package or a file a package
	# embeds, each once.
	dirs=(.)
	while IFS='|' read -r pkgdir other; do
		starts=("$pkgdir")
		for file in $other; do
			[[ $file == */* ]] && starts+=("$pkgdir/${file%/*}")
		done
		for start in "${starts[@]}"; do
			rel=${start#"$moddir"}
			rel=${rel#/}
			while [[ -n $rel && $rel != . ]]; do
				dirs+=("$rel")
				[[ $rel == */* ]] && rel=${rel%/*} || rel=
			done
		done
	done < <(cut -d'|' -f6,8 <<<"$rows")
	dirs_sorted=$(printf '%s\n' "${dirs[@]}" | sort -u)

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
		echo "$moddir/$file" >>"$licenses"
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
	if [[ -f $goroot/$file ]]; then
		go_files+=("$file")
		echo "$goroot/$file" >>"$licenses"
	fi
done
((${#go_files[@]} > 0)) || {
	echo "FAIL third-party-notices: no LICENSE in GOROOT ($goroot)" >&2
	exit 1
}

# The holders the license files name on their Copyright lines, lowercased: these are covered.
# shellcheck disable=SC2016 # $0 is awk's
covered=$(tr '\n' '\0' <"$licenses" | xargs -0 awk "$holder_awk"'is_copyright($0) { print tolower(holder($0)) }' | sort -u)
# Every source file the binaries compile, as MODULE|MODULE_DIR|FILE ("Go" and GOROOT for the standard library), and the
# holders their comments name, first file first.
sources=$(awk -F'|' -v goroot="$goroot" '{
	module = $1 == "std" ? "Go" : $1
	moddir = $1 == "std" ? goroot : $5
	n = split($7, names, " ")
	for (i = 1; i <= n; i++) print module "|" moddir "|" $6 "/" names[i]
}' <<<"$graph" | sort -u)
holders=$(comment_holders <<<"$sources" | sort -t'|' -k2,2 -k4,4 -k5,5n)
# The first comment for each holder that no license file names, each comment once.
firsts=$(awk -F'|' 'NR == FNR { covered[$0] = 1; next }
	{ key = tolower($1); if (key in covered || key in seen) next; seen[key] = 1; print }' \
	<(echo "$covered") <(echo "$holders") | awk -F'|' '!printed[$4 "|" $5]++')
uncovered=$(awk -F'|' 'NR == FNR { covered[$0] = 1; next } !(tolower($1) in covered) { print tolower($1) }' \
	<(echo "$covered") <(echo "$holders") | sort -u | grep -c . || true)
while IFS='|' read -r _ module moddir file line; do
	[[ -n $file ]] || continue
	rel=${file#"$moddir"/}
	if [[ $module == Go ]]; then label="Go $goversion: $rel"; else label="$module: $rel"; fi
	{
		printf '\n================================================================================\n'
		printf '%s, the comment at line %s\n' "$label" "$line"
		printf '================================================================================\n\n'
		comment_text "$file" "$line"
	} >>"$notices"
done <<<"$firsts"

render() {
	cat <<EOF
Third-party notices for Silo Direct

Silo Direct's Apple XCFramework and Android AAR each carry a Go library. That library links the Go runtime and
standard library and the Go modules below, so the binaries redistribute them. Silo Direct's own license is in LICENSE.

scripts/third-party-notices.sh writes this file from the package graph of what each binary builds (see the script for
the targets). Do not edit it by hand: run the script again after go.mod changes. License and notice files are copied as
their modules ship them, so a module's NOTICE can describe more than these binaries link.

The Swift glue in the Swift package (ShunpikeDevice) and the Kotlin glue in the AAR come from the
github.com/darthShadow/shunpike module listed below, under its license.

Go distribution: $goversion, $(license_name "$goroot/LICENSE") (${go_files[*]})

Modules ($(wc -l <"$index" | tr -d ' ')):

$(cat "$index")

Holders named only in source file comments: $uncovered, their comments in the last section.
EOF
	for file in "${go_files[@]}"; do
		printf '\n================================================================================\n'
		printf 'Go %s: %s\n' "$goversion" "$file"
		printf '================================================================================\n\n'
		cat "$goroot/$file"
	done
	cat "$texts"
	if ((uncovered > 0)); then
		printf '\n================================================================================\n'
		printf 'Notices in source file comments\n'
		printf '================================================================================\n\n'
		printf 'Each comment below names a copyright holder that no license file above names on a Copyright line. It is the\n'
		printf 'first comment naming that holder in the files the binaries compile.\n'
		cat "$notices"
	fi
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
	echo "ok third-party-notices: $(wc -l <"$index" | tr -d ' ') modules, the Go distribution and $uncovered holders named only in source file comments in $out"
fi
