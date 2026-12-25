#!/usr/bin/env bash
# Runs the Apple example on an iOS simulator against the mock server and checks what it did.
#
# Usage: scripts/run-example-apple.sh OUT_DIR
#   OUT_DIR  needs apple/SiloDirectC.xcframework (scripts/build-xcframework.sh); receives build/ (the example built and
#            wrapped as an app by scripts/sim-app.sh), mock/ (the mock server's CA, ready file and log) and result.json
#
# Needs macOS with Xcode and Go. The steps:
#   1. build and start the mock server (loopback, the host engine advertises 127.0.0.1, which is the simulator's name for the Mac);
#   2. boot a simulator and install the mock CA as a trusted root (`simctl keychain add-root-cert`);
#   3. build ExamplePlayer.app from the SwiftPM executable with scripts/sim-app.sh (simulator keychain entitlements, Info.plist
#      with the server, token, profile and both items);
#   4. install and launch it, wait for Documents/example-result.json;
#   5. check the result and the mock's log: the plan was direct and played through the gateway, and media reached the server
#      over the host engine's HTTP/3 server (via=direct), not the HTTPS origin.
set -euo pipefail

out=${1:?usage: run-example-apple.sh OUT_DIR}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)

bundle_id=org.siloserver.example
port=8443
token=example-token
profile=example-profile
item=example-item
mock_pid=
udid=
cleanup() {
	[[ -z $mock_pid ]] || kill "$mock_pid" 2>/dev/null || true
	[[ -z $udid ]] || xcrun simctl shutdown "$udid" 2>/dev/null || true
}
trap cleanup EXIT

echo "-- build and start the mock server"
(cd "$root" && go build -o "$out/mockserver" ./examples/mockserver)
mkdir -p "$out/mock"
rm -f "$out/mock/ready.json"
"$out/mockserver" -out "$out/mock" -port "$port" -engine-port 8444 -advertise 127.0.0.1 -token "$token" -profile "$profile" -item "$item" >"$out/mock/log.txt" 2>&1 &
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

echo "-- build ExamplePlayer.app"
udid=$("$root/scripts/pick-simulator.sh" iPhone iOS)
"$root/scripts/sim-app.sh" "$root/examples/apple/ExamplePlayer" ExamplePlayer "$bundle_id" "$udid" "$out/build" \
	"Add :NSAppTransportSecurity dict" \
	"Add :NSAppTransportSecurity:NSAllowsLocalNetworking bool true" \
	"Add :NSLocalNetworkUsageDescription string The example looks for your server on the local network." \
	"Add :ExampleBaseURL string https://127.0.0.1:$port" \
	"Add :ExampleToken string $token" \
	"Add :ExampleProfile string $profile" \
	"Add :ExampleItem string $item" \
	"Add :ExampleHLSItem string $item-hls"
app=$(cat "$out/build/app.path")

echo "-- boot a simulator and trust the mock CA"
xcrun simctl boot "$udid" 2>/dev/null || true
xcrun simctl bootstatus "$udid" -b >/dev/null
xcrun simctl keychain "$udid" add-root-cert "$out/mock/ca.pem"

echo "-- install and launch"
xcrun simctl uninstall "$udid" "$bundle_id" 2>/dev/null || true
xcrun simctl install "$udid" "$app"
xcrun simctl launch "$udid" "$bundle_id"
container=$(xcrun simctl get_app_container "$udid" "$bundle_id" data)
result=$container/Documents/example-result.json
for _ in $(seq 1 240); do
	[[ -f $result ]] && break
	sleep 1
done
[[ -f $result ]] || {
	echo "FAIL the example wrote no result in 240 s; the mock's log:" >&2
	cat "$out/mock/log.txt" >&2
	exit 1
}
cp "$result" "$out/result.json"
cat "$out/result.json"
echo

echo "-- check the result"
check_rc=0
python3 - "$out/result.json" "$out/mock/log.txt" <<'PY' || check_rc=$?
import json, sys

result = json.load(open(sys.argv[1]))
log = open(sys.argv[2]).read()
want = {
    "error": "",
    "transport": "direct",
    "executor": "gateway",
}
for key, value in want.items():
    if result.get(key) != value:
        sys.exit(f"FAIL {key}: got {result.get(key)!r}, want {value!r}")
if result.get("stream_is_loopback") is not True:
    sys.exit("FAIL the stream URL is not a loopback gateway URL")
if result.get("played_seconds", 0) < 1:
    sys.exit(f"FAIL played_seconds: {result.get('played_seconds')!r}")
if result.get("external_playback_allowed") is not False:
    sys.exit("FAIL allowsExternalPlayback is true for a gateway plan")
if "via=direct kind=progressive" not in log:
    sys.exit("FAIL the mock server saw no progressive media request over the host engine (via=direct):\n" + log)
if result.get("hls_executor") != "gateway":
    sys.exit(f"FAIL hls_executor: got {result.get('hls_executor')!r}, want 'gateway'")
if result.get("hls_played_seconds", 0) < 1:
    sys.exit(f"FAIL hls_played_seconds: {result.get('hls_played_seconds')!r}")
# The mock answers a media route only with the bearer token, so an HLS request that arrived here carried the bearer. The example
# attaches no header to a loopback URL (no AVURLAssetHTTPHeaderFieldsKey, no resource loader), so the gateway added it: every
# media request that reached the host engine carried the bearer from the MediaAuthorization the example gave openPlan, the HLS
# segments too, which AVFoundation fetches itself.
unauthenticated = [line for line in log.splitlines() if "via=direct" in line and "auth=false" in line]
if unauthenticated:
    sys.exit("FAIL media requests reached the host engine without the bearer:\n" + "\n".join(unauthenticated))
if "via=direct kind=hls" not in log:
    sys.exit("FAIL the mock server saw no HLS request over the host engine (via=direct kind=hls):\n" + log)
print("ok: direct transport, gateway executor, played", result["played_seconds"], "s and the HLS plan", result["hls_played_seconds"], "s; media over the host engine;",
      "regular origin negotiated", result.get("regular_origin_protocol") or "(not recorded)")
PY
# The mock's log shows which media requests reached the host engine, so a failed check has it beside the reason.
if ((check_rc != 0)); then
	echo "-- the mock server's log (last 60 lines), for the failed check" >&2
	tail -n 60 "$out/mock/log.txt" >&2
	exit "$check_rc"
fi
