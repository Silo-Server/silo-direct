#!/usr/bin/env bash
# Runs the library's instrumented tests (the shunpike glue on a real Android system) on an emulator.
#
# Usage: scripts/run-android-tests.sh OUT_DIR AAR_DIR API
#   OUT_DIR  receives emulator/, the trust fixtures and the test reports
#   AAR_DIR  the OUT_DIR scripts/build-aar.sh was given: its android/ copy has gomobile's output unpacked, and glue-dir.txt
#            names the glue it used
#   API      the emulator's Android API level: 24 or 36
#
# The tests run in AAR_DIR's copy, so the checkout stays as it is.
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

trap '"$root/scripts/stop-emulator.sh" "$out/emulator" 2>/dev/null || true' EXIT

# The trust test's certificates come from the mock server, written into the copy's test resources.
(cd "$root" && go build -o "$out/mockserver" ./examples/mockserver)
tests=$aar/android/library/src/androidTest
rm -rf "$out/fixtures" "$tests/assets"
"$out/mockserver" -trust-fixtures "$out/fixtures"
mkdir -p "$tests/assets" "$tests/res/raw"
cp "$out/fixtures/good.der" "$out/fixtures/expired.der" "$out/fixtures/otherca.der" "$tests/assets/"
cp "$out/fixtures/ca.pem" "$tests/res/raw/mock_ca.pem"
"$root/scripts/start-emulator.sh" "$api" "$out/emulator"

# What the system image offers the tests that drive Wi-Fi and battery: printed so a skipped test has its reason beside it.
echo "-- the system image's networks and features (API $api)"
adb shell ip -o link | cut -c1-120
adb shell pm list features | grep -E 'android.hardware.(wifi|telephony)' || echo "(no android.hardware.wifi or android.hardware.telephony feature)"

cd "$aar/android"
./gradlew --console=plain --no-daemon :library:connectedDebugAndroidTest \
	-PsilodirectAar="$aar/gomobile/silodirect.aar" \
	-PshunpikeGlue="$(cat "$aar/glue-dir.txt")"

# Gradle exits 0 when no test ran, so count them from the reports.
reports=$aar/android/library/build/outputs/androidTest-results/connected
mkdir -p "$out/reports"
cp -R "$reports"/. "$out/reports/" 2>/dev/null || true
python3 - "$out/reports" "$api" <<'PY'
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
