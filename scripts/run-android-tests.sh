#!/usr/bin/env bash
# Runs the library's instrumented tests (the shunpike glue on a real Android system) on an emulator.
#
# Usage: scripts/run-android-tests.sh OUT_DIR AAR_DIR API
#   OUT_DIR  receives emulator/, mock/ (the mock server's files and log), the trust fixtures and the test reports
#   AAR_DIR  the OUT_DIR scripts/build-aar.sh was given: its android/ copy has gomobile's output unpacked, and glue-dir.txt
#            names the glue it used
#   API      the emulator's Android API level: 24 or 36
#
# The tests run in AAR_DIR's copy, so the checkout stays as it is. Besides the glue's own checks they run the bundle against the mock
# server's trust lab (examples/mockserver/lab.go): the script starts it on this machine, gives the test app its CA and the
# emulator a user-installed CA that the lab's userca listener presents.
set -euo pipefail

out=${1:?usage: run-android-tests.sh OUT_DIR AAR_DIR API}
aar=${2:?usage: run-android-tests.sh OUT_DIR AAR_DIR API}
api=${3:?usage: run-android-tests.sh OUT_DIR AAR_DIR API}
root=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$out"
out=$(cd "$out" && pwd)
aar=$(cd "$aar" && pwd)
[[ -d $aar/android && -f $aar/glue-dir.txt ]] || {
	echo "FAIL run-android-tests: $aar has no android/ copy or glue-dir.txt: run scripts/build-aar.sh first" >&2
	exit 1
}

mock_pid=
cleanup() {
	"$root/scripts/stop-emulator.sh" "$out/emulator" 2>/dev/null || true
	[[ -z $mock_pid ]] || kill "$mock_pid" 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 143' TERM INT

# A stuck emulator must not hang the run: every adb call below has a time limit (the poll for the result has a shorter one).
ADB=$(command -v adb)
adb() { timeout -k 5 120 "$ADB" "$@"; }

# The trust test's certificates come from the mock server, written into the copy's test resources.
(cd "$root" && go build -o "$out/mockserver" ./examples/mockserver)
tests=$aar/android/library/src/androidTest
rm -rf "$out/fixtures" "$tests/assets" "$tests/res/raw"
"$out/mockserver" -trust-fixtures "$out/fixtures"
mkdir -p "$tests/assets" "$tests/res/raw"
cp "$out/fixtures/good.der" "$out/fixtures/expired.der" "$out/fixtures/otherca.der" "$tests/assets/"
cp "$out/fixtures/ca.pem" "$tests/res/raw/fixture_ca.pem"

echo "-- start the mock server with the trust lab"
mkdir -p "$out/mock"
rm -f "$out/mock/ready.json"
"$out/mockserver" -lab -out "$out/mock" -port 8443 -engine-port 8444 -advertise 10.0.2.2 >"$out/mock/log.txt" 2>&1 &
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
cp "$out/mock/ready.json" "$tests/assets/mock.json"
cp "$out/mock/userca.pem" "$tests/assets/userca.pem"
cp "$out/mock/ca.pem" "$tests/res/raw/mock_ca.pem"

"$root/scripts/start-emulator.sh" "$api" "$out/emulator"

# The lab's userca listener presents a certificate that this CA signed. Install the CA as a user certificate the way Settings
# does, so the check shows that an installed CA is still refused: the user store is a directory of <subject-hash>.0 files that only
# root writes. The emulator images are userdebug builds, so the shell user has `su`. adbd stays the shell user: restarting it as
# root (`adb root`) is what the instrumentation of an earlier run ended under, with "Error while disconnecting UiAutomation"
# (DeadObjectException) on API 24, and an `adb unroot` afterwards was followed by a failed install of the test APK.
echo "-- install a user CA on the emulator"
hash=$(openssl x509 -subject_hash_old -noout -in "$out/mock/userca.pem")
store=/data/misc/user/0/cacerts-added
adb push "$out/mock/userca.pem" /data/local/tmp/userca.pem >/dev/null
adb shell "su 0 sh -c 'mkdir -p $store && chmod 755 $store && cp /data/local/tmp/userca.pem $store/$hash.0 && chmod 644 $store/$hash.0 && chown system:system $store/$hash.0 && { restorecon -R $store || true; }'"
adb shell "su 0 ls -l $store"

# What the system image offers the tests that drive Wi-Fi and battery: printed so a skipped test has its reason beside it.
echo "-- the system image's networks and features (API $api)"
adb shell ip -o link | cut -c1-120
adb shell pm list features | grep -E 'android.hardware.(wifi|telephony)' || echo "(no android.hardware.wifi or android.hardware.telephony feature)"

# A hung run must not hold the host: Gradle gets a limit (GRADLE_LIMIT_S, default 1500 s, a build of a few minutes plus the tests),
# and the summary below still reads the reports of a run whose tests failed.
cd "$aar/android"
gradle_rc=0
timeout -k 30 "${GRADLE_LIMIT_S:-1500}" ./gradlew --console=plain --no-daemon :library:connectedDebugAndroidTest \
	-PsilodirectAar="$aar/gomobile/silodirect.aar" \
	-PshunpikeGlue="$(cat "$aar/glue-dir.txt")" || gradle_rc=$?
if ((gradle_rc == 124 || gradle_rc == 137)); then
	{
		echo "---- Gradle did not finish in ${GRADLE_LIMIT_S:-1500} s; what the emulator shows"
		timeout 20 adb shell ps -A 2>&1 | grep -E 'siloserver|instrument' || true
		timeout 60 adb logcat -d -t 400 2>&1 | cut -c1-220 || true
	} >&2
	echo "FAIL run-android-tests: Gradle did not finish in ${GRADLE_LIMIT_S:-1500} s on API $api" >&2
	exit 1
fi

# Gradle exits 0 when no test ran, so count them from the reports.
reports=$aar/android/library/build/outputs/androidTest-results/connected
mkdir -p "$out/reports"
cp -R "$reports"/. "$out/reports/" 2>/dev/null || true
summary_rc=0
python3 - "$out/reports" "$api" <<'PY' || summary_rc=$?
import glob, sys, xml.etree.ElementTree as ET

# A test that cannot run on a system image says so and is listed here, with the API that cannot drive it. Any other skip fails.
allowed_skips = {
    "24": {"leavingWifiRaisesTheEpochAndChangesTheInterfaces": "the API 24 image has no Wi-Fi: its only network is eth0"},
}.get(sys.argv[2], {})
tests = failures = 0
skipped = {}
for path in glob.glob(sys.argv[1] + "/**/*.xml", recursive=True):
    root = ET.parse(path).getroot()
    for suite in root.iter("testsuite"):
        tests += int(suite.get("tests", 0))
        failures += int(suite.get("failures", 0)) + int(suite.get("errors", 0))
    for case in root.iter("testcase"):
        if case.find("skipped") is not None:
            skipped[case.get("name")] = (case.find("skipped").get("message") or case.find("skipped").text or "").strip()
        for bad in list(case.iter("failure")) + list(case.iter("error")):
            print("FAILED", case.get("classname"), case.get("name"), (bad.get("message") or bad.text or "")[:600])
if tests == 0:
    sys.exit("FAIL no instrumented test ran")
if failures:
    sys.exit(f"FAIL {failures} of {tests} instrumented tests failed")
for name, message in skipped.items():
    if name not in allowed_skips:
        sys.exit(f"FAIL {name} was skipped on API {sys.argv[2]}: {message!r}")
    print(f"SKIPPED {name} on API {sys.argv[2]}: {allowed_skips[name]} (the test says: {message or 'no message in the report'})")
for name in allowed_skips:
    if name not in skipped:
        sys.exit(f"FAIL {name} is listed as skipped on API {sys.argv[2]} but ran: update allowed_skips")
print(f"ok: {tests - len(skipped)} instrumented tests passed, {len(skipped)} skipped for a stated reason")
PY
# The summary names each failed test (the M7-red rows read those lines); Gradle failing with a clean summary is a build or setup failure.
((summary_rc == 0)) || exit "$summary_rc"
((gradle_rc == 0)) || {
	{
		echo "---- the crash log (what ended the instrumentation)"
		adb logcat -d -b crash 2>&1 | tail -n 80 | cut -c1-220 || true
	} >&2
	echo "FAIL run-android-tests: Gradle exited $gradle_rc although every test in the reports passed" >&2
	exit 1
}
