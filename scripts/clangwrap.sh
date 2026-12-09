#!/usr/bin/env bash
# The C compiler cgo uses for an Apple target: clang from the SDK named by APPLE_SDK, with that SDK's sysroot and
# the deployment target APPLE_MIN. Go has no tvOS port, so tvOS builds as GOOS=ios, and the SDK and these flags are
# what make the objects tvOS or tvOS-simulator objects.
#
#   APPLE_SDK  macosx | iphoneos | iphonesimulator | appletvos | appletvsimulator
#   APPLE_MIN  the minimum OS version, such as 26.0
#
# Set it as CC: scripts/build-apple.sh does. Needs macOS with Xcode.
set -euo pipefail

sdk=${APPLE_SDK:?APPLE_SDK is not set}
min=${APPLE_MIN:?APPLE_MIN is not set}

case $sdk in
macosx) flag=-mmacosx-version-min=$min ;;
iphoneos) flag=-miphoneos-version-min=$min ;;
iphonesimulator) flag=-mios-simulator-version-min=$min ;;
appletvos) flag=-mtvos-version-min=$min ;;
appletvsimulator) flag=-mtvos-simulator-version-min=$min ;;
*)
	echo "clangwrap: unknown APPLE_SDK $sdk" >&2
	exit 2
	;;
esac

exec xcrun --sdk "$sdk" clang -isysroot "$(xcrun --sdk "$sdk" --show-sdk-path)" "$flag" "$@"
