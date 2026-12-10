#!/usr/bin/env bash
# Builds the Android example from the published bundle, runs it on an emulator against the mock server and checks what it did.
#
# Usage: scripts/run-example-android.sh OUT_DIR REPO_DIR VERSION API [MODE]
#   OUT_DIR   receives mock/ (the mock server's CA, ready file and log), emulator/, example/ (the build) and result.json
#   REPO_DIR  the Maven folder scripts/build-aar.sh wrote (its repo/)
#   VERSION   the version that script published
#   API       the emulator's Android API level: 24 or 36
#   MODE      direct (default): the plan runs on the direct path. local-denied: before the launch, firewall rules on the
#             emulator (adb root, iptables and ip6tables) drop UDP, except to port 53, to every local-network range: 10.0.0.0/8,
#             172.16.0.0/12, 192.168.0.0/16, fc00::/7, fe80::/10, fec0::/10 (the emulator's own IPv6 alias of the host) and each address
#             the machine running the mock holds.
#             A send to any of them fails with EPERM, as when the OS denies the local network permission (Android exempts the
#             local DNS server). The mock is reachable only through local addresses, so the run must then report the
#             local_network_denied fact, advise regular, and still play the plan on the regular path. The app runs with its
#             Go debug log on, which the script prints when a check fails.
#
# Needs what scripts/build-aar.sh and scripts/start-emulator.sh need, and Go. The steps:
#   1. build and start the mock server (the host engine advertises 10.0.2.2, the emulator's name for this machine);
#   2. boot the emulator;
#   3. build the example app against REPO_DIR, with the mock's CA in its resources and the server, token and item in its
#      build configuration (in a copy under OUT_DIR, so the checkout stays as it is);
#   4. install and launch it, wait for files/example-result.json;
#   5. check the result and the mock's log: the plan was direct and played through the gateway, and media reached the server
#      over the host engine's HTTP/3 server (via=direct), not the HTTPS origin.
set -euo pipefail

out=${1:?usage: run-example-android.sh OUT_DIR REPO_DIR VERSION API}
repo=${2:?usage: run-example-android.sh OUT_DIR REPO_DIR VERSION API}
version=${3:?usage: run-example-android.sh OUT_DIR REPO_DIR VERSION API}
api=${4:?usage: run-example-android.sh OUT_DIR REPO_DIR VERSION API [MODE]}
mode=${5:-direct}
[[ $mode == direct || $mode == local-denied ]] || {
	echo "FAIL run-example-android: MODE is direct or local-denied, not $mode" >&2
	exit 1
}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)
repo=$(cd "$repo" && pwd)

package=org.siloserver.example
port=8443
token=example-token
item=example-item

mock_pid=
cleanup() {
	"$root/scripts/stop-emulator.sh" "$out/emulator" 2>/dev/null || true
	[[ -z $mock_pid ]] || kill "$mock_pid" 2>/dev/null || true
}
trap cleanup EXIT

echo "-- build and start the mock server"
(cd "$root" && go build -o "$out/mockserver" ./examples/mockserver)
mkdir -p "$out/mock"
rm -f "$out/mock/ready.json"
mock_flags=()
# A denied run's evidence includes the host engine's own view of the discovery (who pinged whom, from which address).
[[ $mode == local-denied ]] && mock_flags+=(-engine-log)
"$out/mockserver" -out "$out/mock" -port "$port" -engine-port 8444 -advertise 10.0.2.2 -token "$token" -item "$item" "${mock_flags[@]}" >"$out/mock/log.txt" 2>&1 &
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
	./gradlew --console=plain --no-daemon :app:assembleDebug \
		-PsilodirectRepo="file://$repo" \
		-PsilodirectVersion="$version" \
		-PexampleBaseUrl="https://10.0.2.2:$port" \
		-PexampleToken="$token" \
		-PexampleItem="$item" \
		-PexampleDebug="$([[ $mode == local-denied ]] && echo true || echo false)"
)
apk=$out/example/app/build/outputs/apk/debug/app-debug.apk
[[ -f $apk ]] || {
	echo "FAIL $apk was not built" >&2
	exit 1
}

if [[ $mode == local-denied ]]; then
	echo "-- drop UDP to the host (EPERM on the send)"
	adb root >/dev/null
	adb wait-for-device
	for net in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16; do
		adb shell "iptables -I OUTPUT 1 -d $net -p udp ! --dport 53 -j DROP"
	done
	for net in fc00::/7 fe80::/10 fec0::/10; do
		adb shell "ip6tables -I OUTPUT 1 -d $net -p udp ! --dport 53 -j DROP"
	done
	# The machine that runs the mock is the emulator's LAN neighbor: the addresses its interfaces hold (the host engine announces
	# them as its local endpoints, run 16: 10.1.0.5 and an IPv6 address) are reachable from the emulator through its NAT, whatever
	# their range, so each one is denied too.
	for addr in $(hostname -I 2>/dev/null || true); do
		if [[ $addr == *:* ]]; then
			adb shell "ip6tables -I OUTPUT 1 -d $addr/128 -p udp ! --dport 53 -j DROP"
		else
			adb shell "iptables -I OUTPUT 1 -d $addr/32 -p udp ! --dport 53 -j DROP"
		fi
	done
	adb shell iptables -S OUTPUT | head -n 12
	adb shell ip6tables -S OUTPUT | head -n 12
	# For the reader of a failed run: what a UDP send from the shell to the host does under the rule (EPERM is the aim).
	echo "-- a UDP send from the shell under the rule (printed, not checked)"
	adb shell 'echo x | nc -u -w 1 10.0.2.2 9; echo "nc exit $?"' 2>&1 || true
fi

echo "-- install and launch"
adb install -r "$apk"
adb logcat -c
launch_time=$(adb shell date +%T.%N | tr -d '\r')
adb shell am start -n "$package/.MainActivity"
result=
for _ in $(seq 1 240); do
	# run-as is the way into an app's files on an ordinary device; after `adb root` the file is readable by its path.
	if result=$(adb exec-out run-as "$package" cat files/example-result.json 2>/dev/null) && [[ $result == \{* ]]; then
		break
	fi
	if result=$(adb exec-out cat "/data/data/$package/files/example-result.json" 2>/dev/null) && [[ $result == \{* ]]; then
		break
	fi
	result=
	# For the reader of a failed denied run: the packet count of the drop rule each second. A count that stops rising while the
	# app still runs means its sends no longer meet the rule (the rule is gone, or they leave by another address).
	if [[ $mode == local-denied ]]; then
		echo "$(date +%T) v4 $(adb shell iptables -L OUTPUT -v -n -x 2>/dev/null | awk '/DROP/ {printf "%s ", $1}') | v6 $(adb shell ip6tables -L OUTPUT -v -n -x 2>/dev/null | awk '/DROP/ {printf "%s ", $1}')" >>"$out/drop-rule-counts.txt" || true
	fi
	sleep 1
done
if [[ -z $result ]]; then
	echo "FAIL the example wrote no result in 240 s; the mock's log and the app's log:" >&2
	cat "$out/mock/log.txt" >&2
	adb logcat -d | tail -n 200 >&2
	exit 1
fi
echo "$result" >"$out/result.json"
cat "$out/result.json"
echo

echo "-- check the result"
status=0
python3 - "$out/result.json" "$out/mock/log.txt" "$mode" <<'PY' || status=$?
import json, sys

result = json.load(open(sys.argv[1]))
log = open(sys.argv[2]).read()
mode = sys.argv[3]
if result.get("error", "") != "":
    sys.exit(f"FAIL error: {result['error']!r}")
if result.get("played_seconds", 0) < 1:
    sys.exit(f"FAIL played_seconds: {result.get('played_seconds')!r}")
if mode == "direct":
    for key, value in {"transport": "direct", "executor": "gateway"}.items():
        if result.get(key, "") != value:
            sys.exit(f"FAIL {key}: got {result.get(key)!r}, want {value!r}")
    if not result.get("stream_url", "").startswith("http://127.0.0.1:"):
        sys.exit(f"FAIL stream_url is not a loopback gateway URL: {result.get('stream_url')!r}")
    if "via=direct" not in log:
        sys.exit("FAIL the mock server saw no media request over the host engine (via=direct):\n" + log)
    if "local_network_denied" in result.get("facts_seen", []):
        sys.exit("FAIL local_network_denied in a run with no denial")
    print("ok: direct transport, gateway executor, played", result["played_seconds"], "s; media over the host engine")
else:
    if "local_network_denied" not in result.get("facts_seen", []):
        sys.exit(f"FAIL no local_network_denied fact; facts seen: {result.get('facts_seen')!r}")
    if result.get("transport") != "regular":
        sys.exit(f"FAIL transport: got {result.get('transport')!r}, want regular (the denial leaves no direct path)")
    if "via=direct" in log:
        sys.exit("FAIL media flowed over the host engine in a run with UDP dropped")
    if "via=origin" not in log:
        sys.exit("FAIL the mock server saw no media request on the regular origin:\n" + log)
    print("ok: local_network_denied reported, advice regular, played", result["played_seconds"], "s on the regular path")
PY
# A denied run prints its evidence whether or not a check failed: the checks read facts_seen, which keeps a fact that later cleared,
# so a pass does not say the fact held. The status timeline above has times from the app's start; launch_time is the device clock
# at that start, and the log lines below carry device clock times.
if [[ $mode == local-denied ]]; then
	{
		echo "-- the app was launched at device time $launch_time"
		echo "-- the host engine's view of the device (the mock's log: its debug log, registered endpoints, path class and endpoint)"
		cat "$out/mock/log.txt"
		echo "-- the drop rules' packet counts, once a second while the app ran (v4 rules, then v6), and the rules now"
		cat "$out/drop-rule-counts.txt" || true
		adb shell iptables -S OUTPUT || true
		adb shell ip6tables -S OUTPUT || true
		echo "-- the device's addresses and routes"
		adb shell 'ip -o addr; ip route show table all | head -n 20' || true
		echo "-- the device engine's debug log (GoLog, the Go side of the app), whole"
		adb logcat -d | grep -E 'GoLog|magicsock|shunpike|silodirect' | grep -v s_gl | tail -n 3000 || true
	} >&2
fi
if ((status)); then
	if [[ $mode != local-denied ]]; then
		echo "-- the app's log lines from the Go side (magicsock, the engine)" >&2
		adb logcat -d | grep -i -E 'magicsock|GoLog|shunpike|silodirect' | grep -v s_gl | tail -n 400 >&2 || true
	fi
	exit "$status"
fi
