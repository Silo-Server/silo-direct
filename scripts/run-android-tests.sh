#!/usr/bin/env bash
# Runs the library's instrumented tests (the shunpike glue on a real Android system) on an emulator.
#
# Usage: scripts/run-android-tests.sh OUT_DIR AAR_DIR API
#   OUT_DIR  receives emulator/, mock/ (the mock server's files and log), the trust fixtures and reports/instrument.txt (the
#            test runner's output)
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
	local rc=$?
	# A failed run shows the emulator's state before the emulator is stopped.
	((rc == 0)) || "$root/scripts/adb-diagnose.sh" "$out/emulator" || true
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

# The test APK is built by Gradle and installed and run here, not by Gradle's connectedDebugAndroidTest. That task installs through
# ddmlib, which streams the APK into `cmd package install-write` over adbd's stdin, and on the API 24 emulator the stream stops
# part way now and then: the install hangs, ddmlib gives up with "Failed to install-write all apks" and no test runs.
# `adb install --no-streaming` pushes the file first and installs from it. A hung build must not hold the host: Gradle gets a limit
# (GRADLE_LIMIT_S, default 1500 s, a build of a few minutes).
cd "$aar/android"
build_rc=0
timeout -k 30 "${GRADLE_LIMIT_S:-1500}" ./gradlew --console=plain --no-daemon :library:assembleDebugAndroidTest \
	-PsilodirectAar="$aar/gomobile/silodirect.aar" \
	-PshunpikeGlue="$(cat "$aar/glue-dir.txt")" || build_rc=$?
((build_rc == 0)) || {
	echo "FAIL run-android-tests: building the test APK exited $build_rc on API $api (124 or 137: it did not finish in ${GRADLE_LIMIT_S:-1500} s)" >&2
	exit 1
}
test_apk=$(find "$aar/android/library/build/outputs/apk/androidTest" -name '*.apk')
[[ -n $test_apk && $test_apk != *$'\n'* ]] || {
	echo "FAIL run-android-tests: expected one test APK under $aar/android/library/build/outputs/apk/androidTest, found: ${test_apk:-none}" >&2
	exit 1
}

# The test app is the library's test APK, which instruments itself: its package is the library's namespace plus .test, and its runner
# is testInstrumentationRunner (android/library/build.gradle.kts). -t: it is a test-only APK. -g: as the Android plugin installs
# it, with every runtime permission granted.
package=org.siloserver.direct.test
runner=androidx.test.runner.AndroidJUnitRunner
echo "-- install the test APK without streaming and run the tests (API $api)"
adb install --no-streaming -t -r -g "$test_apk"
mkdir -p "$out/reports"
report=$out/reports/instrument.txt
instrument_rc=0
timeout -k 30 "${INSTRUMENT_LIMIT_S:-900}" "$ADB" shell am instrument -w -r "$package/$runner" </dev/null >"$report" 2>&1 || instrument_rc=$?
if ((instrument_rc == 124 || instrument_rc == 137)); then
	echo "FAIL run-android-tests: the instrumentation did not finish in ${INSTRUMENT_LIMIT_S:-900} s on API $api; the end of its output:" >&2
	tail -n 40 "$report" >&2
	exit 1
fi

# `am instrument` exits 0 whether or not a test failed, so the verdict comes from its output: one status block per test, and a
# result that says whether the runner finished. The summary counts the tests that ended, so a run that ran none fails.
summary_rc=0
python3 - "$report" "$api" <<'PY' || summary_rc=$?
import re, sys

# A test that cannot run on a system image says so and is listed here, with the API that cannot drive it. Any other skip fails.
allowed_skips = {
    "24": {
        "leavingWifiRaisesTheEpochAndChangesTheInterfaces": "the API 24 image has no Wi-Fi: its only network is eth0",
        "aSlowStreamOnAnUnmeteredNetworkSendsASpeedCheck": "the API 24 image's only network is mobile data, which Android reports metered",
    },
}.get(sys.argv[2], {})
# The runner reports each test twice: code 1 when it starts, then one of these codes when it ends. An assumption that fails
# (Assume.assumeTrue) and an @Ignore are skips; any other code is a failure.
PASS, IGNORED, ASSUMPTION_FAILED = 0, -3, -4

tests = []  # (class, method, code, stack) of the tests that ended, in order
result = {}  # the INSTRUMENTATION_RESULT fields, with "code" for INSTRUMENTATION_CODE
fields = {}  # the INSTRUMENTATION_STATUS fields of the block being read
announced = 0  # the number of tests the runner says it will run
last_started = None
continued = None  # where the next line belongs when it has no INSTRUMENTATION_ prefix: a field's value runs over several lines
lines = open(sys.argv[1], errors="replace").read().splitlines()
for line in lines:
    line = line.rstrip("\r")
    if m := re.match(r"INSTRUMENTATION_(STATUS|RESULT): (\w+)=(.*)", line):
        target = fields if m[1] == "STATUS" else result
        target[m[2]] = m[3]
        continued = (target, m[2])
    elif m := re.match(r"INSTRUMENTATION_STATUS_CODE: (-?\d+)", line):
        code = int(m[1])
        announced = max(announced, int(fields.get("numtests") or 0))
        if "test" in fields:
            name = f"{fields.get('class', '?')}#{fields['test']}"
            if code == 1:
                last_started = name
            else:
                tests.append((fields.get("class", "?"), fields["test"], code, fields.get("stack", "")))
        fields, continued = {}, None
    elif m := re.match(r"INSTRUMENTATION_CODE: (-?\d+)", line):
        result["code"] = int(m[1])
        continued = None
    elif line.startswith("INSTRUMENTATION_"):
        result.setdefault("other", []).append(line)
        continued = None
    elif continued:
        target, key = continued
        target[key] += "\n" + line

failures = 0
skipped = {}
for cls, name, code, stack in tests:
    first_line = (stack.strip().splitlines() or [""])[0]
    if code == PASS:
        print("PASS", f"{cls}#{name}")
    elif code in (IGNORED, ASSUMPTION_FAILED):
        # The skip message is the exception's: "org.junit.AssumptionViolatedException: <message>".
        skipped[name] = re.sub(r"^[\w.$]+: ", "", first_line)
        print("SKIP", f"{cls}#{name}")
    else:
        failures += 1
        print("FAIL", f"{cls}#{name}")
        print("FAILED", cls, name, stack.strip()[:600])
total = len(tests)
if result.get("code") != -1 or "shortMsg" in result or result.get("other"):
    # The end of the raw output is the evidence: it holds the runner's own error (an instrumentation that is not installed, a crash).
    tail = "\n".join(line[:300] for line in lines[-20:])
    sys.exit(f"FAIL the instrumentation did not finish: {total} of {announced} tests ended, the last to start was {last_started}; the end of its output:\n{tail}")
if total == 0:
    sys.exit("FAIL no instrumented test ran")
if failures:
    sys.exit(f"FAIL {failures} of {total} instrumented tests failed")
if total != announced:
    sys.exit(f"FAIL the runner announced {announced} tests and {total} ended")
for name, message in skipped.items():
    if name not in allowed_skips:
        sys.exit(f"FAIL {name} was skipped on API {sys.argv[2]}: {message!r}")
    print(f"SKIPPED {name} on API {sys.argv[2]}: {allowed_skips[name]} (the test says: {message or 'no message in the output'})")
for name in allowed_skips:
    if name not in skipped:
        sys.exit(f"FAIL {name} is listed as skipped on API {sys.argv[2]} but ran: update allowed_skips")
print(f"ok: {total - len(skipped)} instrumented tests passed, {len(skipped)} skipped for a stated reason")
PY
# The summary names each failed test; a failing run with a clean summary is a setup failure.
((summary_rc == 0)) || exit "$summary_rc"
((instrument_rc == 0)) || {
	echo "FAIL run-android-tests: am instrument exited $instrument_rc although every test in its output passed" >&2
	exit 1
}
