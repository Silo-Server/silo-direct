#!/usr/bin/env bash
# Runs the package's Keychain checks (apple/Sources/KeyChecks) on an iOS simulator and fails on any check that does not pass.
#
# Usage: scripts/run-apple-checks.sh OUT_DIR
#   OUT_DIR  receives the build, KeyChecks.app and key-checks.txt
#
# Needs apple/SiloDirectC.xcframework (scripts/build-xcframework.sh) and macOS with Xcode. See apple/Sources/KeyChecks for why
# these run as an app and not as an XCTest bundle.
set -euo pipefail

out=${1:?usage: run-apple-checks.sh OUT_DIR}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)
bundle_id=org.siloserver.keychecks

[[ -d $root/apple/SiloDirectC.xcframework ]] || {
	echo "FAIL run-apple-checks: apple/SiloDirectC.xcframework does not exist: run scripts/build-xcframework.sh" >&2
	exit 1
}

udid=$("$root/scripts/pick-simulator.sh" iPhone iOS)
echo "simulator $udid"
trap 'xcrun simctl shutdown "$udid" 2>/dev/null || true' EXIT

"$root/scripts/sim-app.sh" "$root/apple" KeyChecks "$bundle_id" "$udid" "$out/build"
app=$(cat "$out/build/app.path")

echo "-- boot the simulator and run the checks"
xcrun simctl boot "$udid" 2>/dev/null || true
xcrun simctl bootstatus "$udid" -b >/dev/null
xcrun simctl uninstall "$udid" "$bundle_id" 2>/dev/null || true
xcrun simctl install "$udid" "$app"
xcrun simctl launch "$udid" "$bundle_id"
container=$(xcrun simctl get_app_container "$udid" "$bundle_id" data)
result=$container/Documents/key-checks.txt
for _ in $(seq 1 120); do
	[[ -f $result ]] && break
	sleep 1
done
[[ -f $result ]] || {
	echo "FAIL the checks wrote no result in 120 s" >&2
	exit 1
}
cp "$result" "$out/key-checks.txt"
cat "$out/key-checks.txt"
if grep -q '^FAIL' "$out/key-checks.txt"; then
	echo "FAIL run-apple-checks: $(grep -c '^FAIL' "$out/key-checks.txt") of $(wc -l <"$out/key-checks.txt" | tr -d ' ') checks failed" >&2
	exit 1
fi
[[ $(grep -c '^ok' "$out/key-checks.txt") -ge 12 ]] || {
	echo "FAIL run-apple-checks: fewer than the 12 checks reported" >&2
	exit 1
}
echo "ok run-apple-checks: every check passed"
