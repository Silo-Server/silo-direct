#!/usr/bin/env bash
# Prints the UDID of the newest available simulator device of a platform.
#
# Usage: scripts/pick-simulator.sh NAME_PREFIX RUNTIME
#   NAME_PREFIX  the device name's start: iPhone, or Apple TV
#   RUNTIME      the runtime's platform: iOS, or tvOS
set -euo pipefail

prefix=${1:?usage: pick-simulator.sh NAME_PREFIX RUNTIME}
runtime=${2:?usage: pick-simulator.sh NAME_PREFIX RUNTIME}

xcrun simctl list devices available -j | python3 -c '
import json, sys
prefix, runtime = sys.argv[1:3]
devices = json.load(sys.stdin)["devices"]
for key in sorted((k for k in devices if "SimRuntime." + runtime + "-" in k), reverse=True):
    for device in devices[key]:
        if device.get("isAvailable", True) and device["name"].startswith(prefix):
            print(device["udid"])
            sys.exit(0)
sys.exit("no available " + prefix + " simulator on a " + runtime + " runtime")
' "$prefix" "$runtime"
