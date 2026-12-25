#!/usr/bin/env bash
# Runs the package's Keychain checks (apple/Sources/KeyChecks) on an iOS simulator and fails on any check that does not pass.
#
# Usage: scripts/run-apple-checks.sh OUT_DIR
#   OUT_DIR  receives the build, KeyChecks.app and key-checks.txt
#
# Needs apple/SiloDirectC.xcframework (scripts/build-xcframework.sh), macOS with Xcode and Go. See apple/Sources/KeyChecks for why
# these run as an app and not as an XCTest bundle. Some checks run the client against the mock server with its lab
# (examples/mockserver): the script starts it on this Mac, where the simulator reaches it as 127.0.0.1, installs its CA as a trusted
# root in the simulator and passes its address and token to the app through Info.plist (LabBaseURL, LabToken, LabItem).
set -euo pipefail

out=${1:?usage: run-apple-checks.sh OUT_DIR}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)
bundle_id=org.siloserver.keychecks
port=8443
token=example-token
item=example-item

[[ -d $root/apple/SiloDirectC.xcframework ]] || {
	echo "FAIL run-apple-checks: apple/SiloDirectC.xcframework does not exist: run scripts/build-xcframework.sh" >&2
	exit 1
}

mock_pid=
cleanup() {
	# The next script starts its own mock on the same ports, so this one is gone before the script ends.
	[[ -z $mock_pid ]] || { kill "$mock_pid" 2>/dev/null && wait "$mock_pid" 2>/dev/null; } || true
	xcrun simctl shutdown "$udid" 2>/dev/null || true
}
udid=$("$root/scripts/pick-simulator.sh" iPhone iOS)
echo "simulator $udid"
trap cleanup EXIT

echo "-- build and start the mock server with the lab"
(cd "$root" && go build -o "$out/mockserver" ./examples/mockserver)
mkdir -p "$out/mock"
rm -f "$out/mock/ready.json"
"$out/mockserver" -lab -out "$out/mock" -port "$port" -engine-port 8444 -advertise 127.0.0.1 -token "$token" -item "$item" >"$out/mock/log.txt" 2>&1 &
mock_pid=$!
for _ in $(seq 1 100); do
	[[ -f $out/mock/ready.json ]] && break
	kill -0 "$mock_pid" 2>/dev/null || {
		echo "FAIL the mock server exited:" >&2
		cat "$out/mock/log.txt" >&2
		exit 1
	}
	sleep 0.2
done
[[ -f $out/mock/ready.json ]] || {
	echo "FAIL the mock server did not become ready" >&2
	cat "$out/mock/log.txt" >&2
	exit 1
}

"$root/scripts/sim-app.sh" "$root/apple" KeyChecks "$bundle_id" "$udid" "$out/build" \
	"Add :NSAppTransportSecurity dict" \
	"Add :NSAppTransportSecurity:NSAllowsLocalNetworking bool true" \
	"Add :NSLocalNetworkUsageDescription string The checks reach a mock server on this machine." \
	"Add :LabBaseURL string https://127.0.0.1:$port" \
	"Add :LabToken string $token" \
	"Add :LabItem string $item"
app=$(cat "$out/build/app.path")

echo "-- boot the simulator, trust the mock CA and run the checks"
xcrun simctl boot "$udid" 2>/dev/null || true
xcrun simctl bootstatus "$udid" -b >/dev/null
xcrun simctl keychain "$udid" add-root-cert "$out/mock/ca.pem"
xcrun simctl uninstall "$udid" "$bundle_id" 2>/dev/null || true
xcrun simctl install "$udid" "$app"
xcrun simctl launch "$udid" "$bundle_id"
container=$(xcrun simctl get_app_container "$udid" "$bundle_id" data)
result=$container/Documents/key-checks.txt
for _ in $(seq 1 360); do
	[[ -f $result ]] && break
	sleep 1
done
[[ -f $result ]] || {
	echo "FAIL the checks wrote no result in 360 s; the mock's log:" >&2
	cat "$out/mock/log.txt" >&2
	exit 1
}
cp "$result" "$out/key-checks.txt"
cat "$out/key-checks.txt"
if grep -q '^FAIL' "$out/key-checks.txt"; then
	echo "FAIL run-apple-checks: $(grep -c '^FAIL' "$out/key-checks.txt") of $(wc -l <"$out/key-checks.txt" | tr -d ' ') checks failed" >&2
	exit 1
fi
[[ $(grep -c '^ok' "$out/key-checks.txt") -ge 40 ]] || {
	echo "FAIL run-apple-checks: fewer than the 40 checks reported" >&2
	exit 1
}
echo "ok run-apple-checks: every check passed"
