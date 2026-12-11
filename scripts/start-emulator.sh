#!/usr/bin/env bash
# Creates an Android virtual device from the SDK's google_apis x86_64 system image, boots it headless under KVM and waits until
# it is ready for adb.
#
# Usage: scripts/start-emulator.sh API OUT_DIR [BOOT_TIMEOUT_S]
#   API             the Android API level of the system image: 24 or 36 in the androidcheck image
#   OUT_DIR         receives emulator.log, emulator.pid, emulator.serial, emulator.avd and avdmanager.log
#   BOOT_TIMEOUT_S  how long to wait for the boot, default 420; on a miss the script prints what it knows and exits 1
# Stop it with scripts/stop-emulator.sh OUT_DIR.
#
# The virtual device lives under ANDROID_USER_HOME (default $TMPDIR/android-home). Point that at a tmpfs when the caller runs in
# a container whose layer must stay small. Needs the Android SDK on PATH (emulator, adb, avdmanager) and /dev/kvm.
set -euo pipefail

api=${1:?usage: start-emulator.sh API OUT_DIR [BOOT_TIMEOUT_S]}
out=${2:?usage: start-emulator.sh API OUT_DIR [BOOT_TIMEOUT_S]}
limit=${3:-420}
mkdir -p "$out"
out=$(cd "$out" && pwd)

export ANDROID_USER_HOME=${ANDROID_USER_HOME:-${TMPDIR:-/tmp}/android-home}
export ANDROID_AVD_HOME=${ANDROID_AVD_HOME:-$ANDROID_USER_HOME/avd}
mkdir -p "$ANDROID_AVD_HOME"

name=check-$api
# A named console port, so stop-emulator.sh can stop this emulator and no other one on the machine.
console_port=${EMULATOR_PORT:-5554}
image="system-images;android-$api;google_apis;x86_64"

# What a failed boot needs the reader to see, printed to stderr: the host side (KVM, memory, space), the AVD, the emulator's own
# output and what adb sees.
diagnose() {
	{
		echo "---- /dev/kvm"
		ls -l /dev/kvm 2>&1 || true
		echo "---- emulator -accel-check"
		timeout 30 emulator -accel-check 2>&1 || true
		echo "---- memory and space"
		grep -E '^(MemTotal|MemAvailable):' /proc/meminfo || true
		df -h /tmp /root/.cache "$ANDROID_AVD_HOME" 2>&1 || true
		echo "---- the virtual device"
		ls -l "$ANDROID_AVD_HOME" "$ANDROID_AVD_HOME/$name.avd" 2>&1 | head -n 40 || true
		cat "$ANDROID_AVD_HOME/$name.avd/config.ini" 2>&1 | head -n 60 || true
		echo "---- emulator process"
		if [[ -f $out/emulator.pid ]] && kill -0 "$(cat "$out/emulator.pid")" 2>/dev/null; then echo "running, pid $(cat "$out/emulator.pid")"; else echo "not running"; fi
		ps -eo pid,etimes,rss,args 2>&1 | grep -E 'emulator|qemu|adb' | grep -v grep | cut -c1-200 || true
		echo "---- adb devices"
		timeout 10 adb devices -l 2>&1 || true
		echo "---- emulator.log (last 120 lines)"
		tail -n 120 "$out/emulator.log" 2>&1 || true
		echo "---- avdmanager.log"
		cat "$out/avdmanager.log" 2>&1 || true
	} >&2
}

echo "start-emulator: $(emulator -version 2>&1 | head -n 1)"
ls -l /dev/kvm 2>&1 || true

echo no | avdmanager create avd --force --name "$name" --package "$image" --device pixel >"$out/avdmanager.log" 2>&1 || {
	diagnose
	echo "FAIL start-emulator: avdmanager could not create $name from $image" >&2
	exit 1
}

# avdmanager asks for a 10 GB data partition, and the emulator refuses to start unless it finds that plus 2 GB free. The rows need
# well under 1 GB, and a tmpfs holds the virtual device, so size it to the need: DATA_PARTITION (default 2G).
config=$ANDROID_AVD_HOME/$name.avd/config.ini
{ grep -v '^disk.dataPartition.size=' "$config" || true; } >"$config.new"
echo "disk.dataPartition.size=${DATA_PARTITION:-2G}" >>"$config.new"
mv "$config.new" "$config"

adb start-server >/dev/null 2>&1
# -show-kernel puts the guest's kernel and init output in emulator.log, so a slow or stuck boot shows where it is.
emulator -avd "$name" -port "$console_port" -no-window -no-audio -no-boot-anim -no-snapshot -wipe-data -accel on -gpu swiftshader_indirect \
	-memory 2048 -cores 2 -verbose -show-kernel </dev/null >"$out/emulator.log" 2>&1 &
echo $! >"$out/emulator.pid"
echo "emulator-$console_port" >"$out/emulator.serial"
echo "$name" >"$out/emulator.avd"

# Poll with bounded calls: `adb wait-for-device` has no limit of its own and hides a dead emulator.
start=$SECONDS
last_report=0
while ((SECONDS - start < limit)); do
	if ! kill -0 "$(cat "$out/emulator.pid")" 2>/dev/null; then
		diagnose
		echo "FAIL start-emulator: the emulator exited after $((SECONDS - start)) s" >&2
		exit 1
	fi
	state=$(timeout 10 adb get-state 2>/dev/null | tr -d '\r' || true)
	if [[ $state == device ]] &&
		[[ $(timeout 10 adb shell getprop sys.boot_completed 2>/dev/null | tr -d '\r' || true) == 1 ]] &&
		timeout 10 adb shell pm path android >/dev/null 2>&1; then
		echo "ok start-emulator: $name booted in $((SECONDS - start)) s ($(adb shell getprop ro.build.version.release | tr -d '\r'), API $(adb shell getprop ro.build.version.sdk | tr -d '\r'))"
		exit 0
	fi
	if ((SECONDS - start - last_report >= 30)); then
		last_report=$((SECONDS - start))
		echo "start-emulator: ${last_report} s, adb state '${state:-none}'; log tail: $(tail -n 1 "$out/emulator.log" | cut -c1-160)"
	fi
	sleep 3
done
diagnose
echo "FAIL start-emulator: $name did not finish booting in $limit s" >&2
exit 1
