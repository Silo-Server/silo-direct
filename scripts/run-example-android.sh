#!/usr/bin/env bash
# Builds the Android example from the published bundle, runs it on an emulator against the mock server and checks what it did.
#
# Usage: scripts/run-example-android.sh OUT_DIR REPO_DIR VERSION API [MODE]
#   OUT_DIR   receives mock/ (the mock server's CA, ready file and log), emulator/, example/ (the build) and result.json
#   REPO_DIR  the Maven folder scripts/build-aar.sh wrote (its repo/)
#   VERSION   the version that script published
#   API       the emulator's Android API level: 24 or 36
#   MODE      direct (default): the plan runs on the direct path.
#             local-denied: before the launch, firewall rules on the emulator (iptables and ip6tables run through `su 0`) drop outgoing UDP,
#             except to port 53, to every local-network range: 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, fc00::/7, fe80::/10,
#             fec0::/10 (the emulator's own IPv6 alias of the host) and each address the machine running the mock holds. A send to
#             any of them fails with EPERM, as when the OS denies the local network permission (Android exempts the local DNS
#             server). The mock is reachable only through local addresses, so the run must then report the local_network_denied
#             fact, advise regular, and still play the plan on the regular path.
#             local-timeout: the same ranges, but the rules drop incoming UDP, so every send succeeds and no answer arrives. The run
#             must report no local_network_denied fact (a timeout is not a denial), advise regular, and play on the regular path.
#
# Needs what scripts/build-aar.sh and scripts/start-emulator.sh need, and Go. The steps:
#   1. build and start the mock server (the host engine advertises 10.0.2.2, the emulator's name for this machine);
#   2. boot the emulator;
#   3. build the example app against REPO_DIR, with the mock's CA in its resources and the server, token, profile and item in
#      its build configuration (in a copy under OUT_DIR, so the checkout stays as it is);
#   4. install and launch it, wait for files/example-result.json;
#   5. check the result and the mock's log: the plan was direct and played through the gateway, and media reached the server
#      over the host engine's HTTP/3 server (via=direct), not the HTTPS origin.
set -euo pipefail

out=${1:?usage: run-example-android.sh OUT_DIR REPO_DIR VERSION API}
repo=${2:?usage: run-example-android.sh OUT_DIR REPO_DIR VERSION API}
version=${3:?usage: run-example-android.sh OUT_DIR REPO_DIR VERSION API}
api=${4:?usage: run-example-android.sh OUT_DIR REPO_DIR VERSION API [MODE]}
mode=${5:-direct}
[[ $mode == direct || $mode == local-denied || $mode == local-timeout ]] || {
	echo "FAIL run-example-android: MODE is direct, local-denied or local-timeout, not $mode" >&2
	exit 1
}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)
repo=$(cd "$repo" && pwd)

package=org.siloserver.example
port=8443
token=example-token
profile=example-profile
item=example-item

mock_pid=
cleanup() {
	local rc=$?
	# A failed run shows the emulator's state before the emulator is stopped.
	((rc == 0)) || "$root/scripts/adb-diagnose.sh" "$out/emulator" || true
	"$root/scripts/stop-emulator.sh" "$out/emulator" 2>/dev/null || true
	[[ -z $mock_pid ]] || kill "$mock_pid" 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 143' TERM INT

# A stuck emulator must not hang the run: every adb call below has a time limit (the poll for the result has a shorter one). Each
# call is named on stderr before it runs, so a failure shows which call it was.
ADB=$(command -v adb)
adb() {
	echo "+ adb $*" >&2
	timeout -k 5 120 "$ADB" "$@"
}
# Runs a shell command on the emulator as root without restarting adbd: `adb root` restarts it, and that restart is what an adb
# call made right after it has failed with exit 255 on API 24. The emulator images are userdebug builds, so the shell user has `su`.
# COMMAND must hold no single quote.
su_shell() { adb shell "su 0 sh -c '$1'"; }

echo "-- build and start the mock server"
(cd "$root" && go build -o "$out/mockserver" ./examples/mockserver)
mkdir -p "$out/mock"
rm -f "$out/mock/ready.json"
"$out/mockserver" -out "$out/mock" -port "$port" -engine-port 8444 -advertise 10.0.2.2 -token "$token" -profile "$profile" -item "$item" >"$out/mock/log.txt" 2>&1 &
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

echo "-- boot the emulator (API $api)"
"$root/scripts/start-emulator.sh" "$api" "$out/emulator"

echo "-- build the example app"
rm -rf "$out/example"
cp -R "$root/examples/android" "$out/example"
rm -rf "$out/example/.gradle" "$out/example/.kotlin" "$out/example/build" "$out/example/app/build"
cp -R "$root/android/gradle" "$root/android/gradlew" "$out/example/"
mkdir -p "$out/example/app/src/main/res/raw"
cp "$out/mock/ca.pem" "$out/example/app/src/main/res/raw/mock_ca.pem"
(
	cd "$out/example"
	timeout -k 30 "${GRADLE_LIMIT_S:-900}" ./gradlew --console=plain --no-daemon :app:assembleDebug \
		-PsilodirectRepo="file://$repo" \
		-PsilodirectVersion="$version" \
		-PexampleBaseUrl="https://10.0.2.2:$port" \
		-PexampleToken="$token" \
		-PexampleProfile="$profile" \
		-PexampleItem="$item"
)
apk=$out/example/app/build/outputs/apk/debug/app-debug.apk
[[ -f $apk ]] || {
	echo "FAIL $apk was not built" >&2
	exit 1
}

if [[ $mode != direct ]]; then
	# local-denied drops outgoing packets (the send fails with EPERM); local-timeout drops incoming ones (the send succeeds and no
	# answer arrives).
	# Each keeps the local DNS server working: its port is the destination of a query and the source of an answer.
	if [[ $mode == local-denied ]]; then
		chain=OUTPUT
		peer=-d
		dns=--dport
	else
		chain=INPUT
		peer=-s
		dns=--sport
	fi
	echo "-- drop UDP to or from the host ($chain, $mode)"
	for net in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16; do
		su_shell "iptables -w -I $chain 1 $peer $net -p udp ! $dns 53 -j DROP"
	done
	for net in fc00::/7 fe80::/10 fec0::/10; do
		su_shell "ip6tables -w -I $chain 1 $peer $net -p udp ! $dns 53 -j DROP"
	done
	# The machine that runs the mock is the emulator's LAN neighbor: the addresses its interfaces hold (the host engine announces
	# them as its local endpoints) are reachable from the emulator through its NAT, whatever their range, so each one is dropped too.
	for addr in $(hostname -I 2>/dev/null || true); do
		if [[ $addr == *:* ]]; then
			su_shell "ip6tables -w -I $chain 1 $peer $addr/128 -p udp ! $dns 53 -j DROP"
		else
			su_shell "iptables -w -I $chain 1 $peer $addr/32 -p udp ! $dns 53 -j DROP"
		fi
	done
	su_shell "iptables -w -S $chain" | head -n 12
	su_shell "ip6tables -w -S $chain" | head -n 12
fi

echo "-- install and launch"
# Pushed, not streamed: a streamed install pipes the APK into `cmd package install-write`'s stdin, and on the API 24 emulator that
# stream stops part way now and then, so the install hangs until the limit above.
adb install --no-streaming -r "$apk"
adb logcat -c
adb shell am start -n "$package/.MainActivity"
result=
for _ in $(seq 1 240); do
	# run-as is the way into an app's files on an ordinary device; as root the file is readable by its path.
	if result=$(timeout 15 "$ADB" exec-out run-as "$package" cat files/example-result.json 2>/dev/null) && [[ $result == \{* ]]; then
		break
	fi
	if result=$(timeout 15 "$ADB" exec-out "su 0 sh -c 'cat /data/data/$package/files/example-result.json'" 2>/dev/null) && [[ $result == \{* ]]; then
		break
	fi
	result=
	sleep 1
done
if [[ -z $result ]]; then
	echo "FAIL the example wrote no result in 240 s; the mock's log and the app's crash log:" >&2
	cat "$out/mock/log.txt" >&2
	adb logcat -d -b crash | tail -n 200 >&2
	exit 1
fi
echo "$result" >"$out/result.json"
cat "$out/result.json"
echo

echo "-- check the result"
python3 - "$out/result.json" "$out/mock/log.txt" "$mode" <<'PY'
import json, sys

result = json.load(open(sys.argv[1]))
log = open(sys.argv[2]).read()
mode = sys.argv[3]
facts = result.get("facts_seen", [])
if result.get("error", "") != "":
    sys.exit(f"FAIL error: {result['error']!r}")
if result.get("played_seconds", 0) < 1:
    sys.exit(f"FAIL played_seconds: {result.get('played_seconds')!r}")
if mode == "direct":
    if result.get("stream_is_loopback") is not True:
        sys.exit("FAIL the stream URL is not a loopback gateway URL")
    for key, value in {"transport": "direct", "executor": "gateway"}.items():
        if result.get(key, "") != value:
            sys.exit(f"FAIL {key}: got {result.get(key)!r}, want {value!r}")
    if "via=direct" not in log:
        sys.exit("FAIL the mock server saw no media request over the host engine (via=direct):\n" + log)
    if "local_network_denied" in facts:
        sys.exit("FAIL local_network_denied in a run with no denial")
    print("ok: direct transport, gateway executor, played", result["played_seconds"], "s; media over the host engine")
    sys.exit(0)
# A run with UDP dropped plays on the regular origin: no direct path, no media over the host engine.
if result.get("transport") != "regular":
    sys.exit(f"FAIL transport: got {result.get('transport')!r}, want regular (no direct path)")
if result.get("stream_is_loopback") is not False:
    sys.exit("FAIL the regular plan played through a loopback gateway URL, not the origin's")
if "via=direct" in log:
    sys.exit("FAIL media flowed over the host engine in a run with UDP dropped")
if "via=origin" not in log:
    sys.exit("FAIL the mock server saw no media request on the regular origin:\n" + log)
if mode == "local-denied":
    if "local_network_denied" not in facts:
        sys.exit(f"FAIL no local_network_denied fact; facts seen: {facts!r}")
    print("ok: local_network_denied reported, advice regular, played", result["played_seconds"], "s on the regular path")
else:
    # A timeout is not a denial: the sends succeed and nothing answers, so the fact is never set (facts_seen keeps a fact that
    # later cleared, so its absence there is absence throughout).
    if "local_network_denied" in facts:
        sys.exit(f"FAIL local_network_denied in a run whose sends all succeed; facts seen: {facts!r}")
    print("ok: no local_network_denied after a timeout, advice regular, played", result["played_seconds"], "s on the regular path")
PY

# The rules must have met traffic, or the run proves nothing about the mode: a drop rule that counted no packet means the sends
# left by another address or the rule was never hit.
if [[ $mode != direct ]]; then
	chain=OUTPUT
	[[ $mode == local-timeout ]] && chain=INPUT
	dropped=$({ su_shell "iptables -w -L $chain -v -n -x"; su_shell "ip6tables -w -L $chain -v -n -x"; } | awk '/DROP/ { n += $1 } END { print n + 0 }')
	if ((dropped == 0)); then
		echo "FAIL $mode: the $chain drop rules counted no packet" >&2
		su_shell "iptables -w -S $chain" >&2 || true
		exit 1
	fi
	echo "ok: the $chain drop rules counted $dropped packets"
fi
