#!/usr/bin/env bash
# Restarts adbd as root on the emulator that is up and returns once adbd answers as root.
#
# Usage: scripts/adb-root.sh
# `adb root` restarts adbd, and a call made while the emulator has only just finished booting can fail with "unable to connect for
# root: closed" or race the restart. So retry, and take the answer of `id -u` as the proof, not the exit status of `adb root`.
# Every adb call has a time limit, because `adb wait-for-device` has none of its own.
set -euo pipefail

for _ in $(seq 1 10); do
	timeout 30 adb root >/dev/null 2>&1 || true
	timeout 60 adb wait-for-device 2>/dev/null || true
	if [[ $(timeout 10 adb shell id -u 2>/dev/null | tr -d '\r' || true) == 0 ]]; then
		exit 0
	fi
	sleep 3
done
echo "FAIL adb-root: adbd did not come back as root after 10 tries (is the system image a google_apis one, not a user build?)" >&2
exit 1
