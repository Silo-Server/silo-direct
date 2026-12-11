#!/usr/bin/env bash
# Stops the emulator that scripts/start-emulator.sh started into OUT_DIR, and removes its virtual device. It touches nothing else:
# with no emulator.pid in OUT_DIR it does nothing, so it never stops an emulator or deletes a device that another run or a
# developer owns.
#
# Usage: scripts/stop-emulator.sh OUT_DIR
set -euo pipefail

out=${1:?usage: stop-emulator.sh OUT_DIR}
[[ -f $out/emulator.pid ]] || exit 0

if [[ -f $out/emulator.serial ]]; then
	timeout 20 adb -s "$(cat "$out/emulator.serial")" emu kill >/dev/null 2>&1 || true
fi
pid=$(cat "$out/emulator.pid")
for _ in $(seq 1 30); do
	kill -0 "$pid" 2>/dev/null || break
	sleep 1
done
# The launcher starts the emulator proper as its child: stop both, and make sure with SIGKILL, so no emulator outlives the run.
pkill -P "$pid" 2>/dev/null || true
kill "$pid" 2>/dev/null || true
for _ in $(seq 1 10); do
	kill -0 "$pid" 2>/dev/null || break
	sleep 1
done
if kill -0 "$pid" 2>/dev/null; then
	pkill -9 -P "$pid" 2>/dev/null || true
	kill -9 "$pid" 2>/dev/null || true
fi

# The virtual device is large; remove the one start-emulator.sh made.
if [[ -f $out/emulator.avd ]]; then
	name=$(cat "$out/emulator.avd")
	avd_home=${ANDROID_AVD_HOME:-${ANDROID_USER_HOME:-${TMPDIR:-/tmp}/android-home}/avd}
	rm -rf "${avd_home:?}/$name.avd" "${avd_home:?}/$name.ini"
fi
