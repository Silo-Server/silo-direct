#!/usr/bin/env bash
# Stops the emulator that scripts/start-emulator.sh started.
#
# Usage: scripts/stop-emulator.sh OUT_DIR
set -euo pipefail

out=${1:?usage: stop-emulator.sh OUT_DIR}
adb emu kill >/dev/null 2>&1 || true
if [[ -f $out/emulator.pid ]]; then
	pid=$(cat "$out/emulator.pid")
	for _ in $(seq 1 30); do
		kill -0 "$pid" 2>/dev/null || break
		sleep 1
	done
	kill "$pid" 2>/dev/null || true
fi

# The virtual devices are large; remove the ones start-emulator.sh made.
avd_home=${ANDROID_AVD_HOME:-${ANDROID_USER_HOME:-${TMPDIR:-/tmp}/android-home}/avd}
rm -rf "$avd_home"/check-*.avd "$avd_home"/check-*.ini
