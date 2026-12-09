#!/usr/bin/env bash
# Runs the Apple example on an iOS simulator against the mock server and checks what it did.
#
# Usage: scripts/run-example-apple.sh OUT_DIR
#   OUT_DIR  needs derived/ from scripts/build-example-apple.sh (the example's simulator executable is built there); receives
#            mock/ (the mock server's CA, ready file and log), the assembled ExamplePlayer.app and result.json
#
# Needs macOS with Xcode and Go. The steps:
#   1. build and start the mock server (loopback, the host engine advertises 127.0.0.1, which is the simulator's name for the Mac);
#   2. boot a simulator and install the mock CA as a trusted root (`simctl keychain add-root-cert`);
#   3. assemble ExamplePlayer.app from the SwiftPM executable: Info.plist with the server, token and item, the package's
#      resource bundle, an ad-hoc signature;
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
item=example-item
products=$out/derived/Build/Products/Debug-iphonesimulator
[[ -f $products/ExamplePlayer ]] || {
	echo "FAIL run-example-apple: $products/ExamplePlayer does not exist: run scripts/build-example-apple.sh first" >&2
	exit 1
}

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
"$out/mockserver" -out "$out/mock" -port "$port" -engine-port 8444 -advertise 127.0.0.1 -token "$token" -item "$item" >"$out/mock/log.txt" 2>&1 &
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

echo "-- boot a simulator and trust the mock CA"
udid=$("$root/scripts/pick-simulator.sh" iPhone iOS)
xcrun simctl boot "$udid" 2>/dev/null || true
xcrun simctl bootstatus "$udid" -b >/dev/null
xcrun simctl keychain "$udid" add-root-cert "$out/mock/ca.pem"

echo "-- assemble ExamplePlayer.app"
app=$out/ExamplePlayer.app
rm -rf "$app"
mkdir -p "$app"
cp "$products/ExamplePlayer" "$app/ExamplePlayer"
for resources in "$products"/*.bundle; do
	[[ -e $resources ]] && cp -R "$resources" "$app/"
done
plist=$app/Info.plist
/usr/libexec/PlistBuddy -c "Clear dict" "$plist" 2>/dev/null || true
set_plist() { /usr/libexec/PlistBuddy -c "$1" "$plist"; }
set_plist "Add :CFBundleIdentifier string $bundle_id"
set_plist "Add :CFBundleExecutable string ExamplePlayer"
set_plist "Add :CFBundleName string ExamplePlayer"
set_plist "Add :CFBundlePackageType string APPL"
set_plist "Add :CFBundleVersion string 1"
set_plist "Add :CFBundleShortVersionString string 1"
set_plist "Add :MinimumOSVersion string 18.0"
set_plist "Add :CFBundleSupportedPlatforms array"
set_plist "Add :CFBundleSupportedPlatforms:0 string iPhoneSimulator"
set_plist "Add :UIDeviceFamily array"
set_plist "Add :UIDeviceFamily:0 integer 1"
set_plist "Add :UILaunchScreen dict"
# Loopback HTTP for the gateway's URLs (contract/v1.md, "Platform Setup"), and the Local Network permission text.
set_plist "Add :NSAppTransportSecurity dict"
set_plist "Add :NSAppTransportSecurity:NSAllowsLocalNetworking bool true"
set_plist "Add :NSLocalNetworkUsageDescription string The example looks for your server on the local network."
set_plist "Add :ExampleBaseURL string https://127.0.0.1:$port"
set_plist "Add :ExampleToken string $token"
set_plist "Add :ExampleItem string $item"
codesign --force --sign - "$app"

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
python3 - "$out/result.json" "$out/mock/log.txt" <<'PY'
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
if not result.get("stream_url", "").startswith("http://127.0.0.1:"):
    sys.exit(f"FAIL stream_url is not a loopback gateway URL: {result.get('stream_url')!r}")
if result.get("played_seconds", 0) < 1:
    sys.exit(f"FAIL played_seconds: {result.get('played_seconds')!r}")
if result.get("external_playback_allowed") is not False:
    sys.exit("FAIL allowsExternalPlayback is true for a gateway plan")
if "via=direct" not in log:
    sys.exit("FAIL the mock server saw no media request over the host engine (via=direct):\n" + log)
print("ok: direct transport, gateway executor, played", result["played_seconds"], "s; media over the host engine;",
      "regular origin negotiated", result.get("regular_origin_protocol") or "(not recorded)")
PY
