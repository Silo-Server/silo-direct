#!/usr/bin/env bash
# Builds a SwiftPM executable for an iOS simulator and wraps it as a signed .app that can use the Keychain.
#
# Usage: scripts/sim-app.sh PACKAGE_DIR SCHEME BUNDLE_ID UDID OUT_DIR [PLISTBUDDY_COMMAND...]
#   PACKAGE_DIR  the Swift package that holds the executable
#   SCHEME       its scheme (the executable's name)
#   BUNDLE_ID    the app's bundle identifier
#   UDID         the simulator the build targets (it need not be booted)
#   OUT_DIR      receives derived/, app.entitlements and <SCHEME>.app
#   PLISTBUDDY_COMMAND  each one runs against the app's Info.plist, such as 'Add :ExampleToken string abc'
#
# Why not CODE_SIGNING_ALLOWED=NO and a plain `codesign --sign -`: the simulator reads an app's keychain entitlements from a
# __TEXT,__entitlements section of the executable, which Xcode links in when the target has CODE_SIGN_ENTITLEMENTS and is signed.
# An unsigned build has none, and every Keychain call then fails with errSecMissingEntitlement (-34018). Signing again with
# `codesign --entitlements` does not help (the simulator ignores the signature's copy, and a restricted entitlement in an ad hoc
# signature can stop the app launching), so the wrapper signs ad hoc without entitlements, and the script checks that the section
# survived. The .app path is written to OUT_DIR/app.path.
set -euo pipefail

package=${1:?usage: sim-app.sh PACKAGE_DIR SCHEME BUNDLE_ID UDID OUT_DIR [PLISTBUDDY_COMMAND...]}
scheme=${2:?usage: sim-app.sh PACKAGE_DIR SCHEME BUNDLE_ID UDID OUT_DIR [PLISTBUDDY_COMMAND...]}
bundle_id=${3:?usage: sim-app.sh PACKAGE_DIR SCHEME BUNDLE_ID UDID OUT_DIR [PLISTBUDDY_COMMAND...]}
udid=${4:?usage: sim-app.sh PACKAGE_DIR SCHEME BUNDLE_ID UDID OUT_DIR [PLISTBUDDY_COMMAND...]}
out=${5:?usage: sim-app.sh PACKAGE_DIR SCHEME BUNDLE_ID UDID OUT_DIR [PLISTBUDDY_COMMAND...]}
shift 5
mkdir -p "$out"
out=$(cd "$out" && pwd)
package=$(cd "$package" && pwd)

ent=$out/app.entitlements
cat >"$ent" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>application-identifier</key>
	<string>$bundle_id</string>
	<key>keychain-access-groups</key>
	<array>
		<string>$bundle_id</string>
	</array>
</dict>
</plist>
PLIST

echo "-- build $scheme for the simulator"
(
	cd "$package"
	# ARCHS=arm64: the bundle's simulator slices are arm64 only.
	xcodebuild build -scheme "$scheme" -destination "platform=iOS Simulator,id=$udid" -configuration Debug \
		-derivedDataPath "$out/derived" ARCHS=arm64 ONLY_ACTIVE_ARCH=NO \
		CODE_SIGNING_ALLOWED=YES CODE_SIGN_IDENTITY=- CODE_SIGN_ENTITLEMENTS="$ent" -quiet
)
products=$out/derived/Build/Products/Debug-iphonesimulator
[[ -f $products/$scheme ]] || {
	echo "FAIL sim-app: $products/$scheme was not built" >&2
	exit 1
}
xcrun otool -l "$products/$scheme" | grep -q '__entitlements' || {
	echo "FAIL sim-app: the build embedded no simulator entitlements in $scheme (no __entitlements section); the Keychain would refuse every call" >&2
	exit 1
}

echo "-- wrap it as an app"
app=$out/$scheme.app
rm -rf "$app"
mkdir -p "$app"
cp "$products/$scheme" "$app/$scheme"
for resources in "$products"/*.bundle; do
	[[ -e $resources ]] && cp -R "$resources" "$app/"
done
plist=$app/Info.plist
set_plist() { /usr/libexec/PlistBuddy -c "$1" "$plist"; }
set_plist "Add :CFBundleIdentifier string $bundle_id"
set_plist "Add :CFBundleExecutable string $scheme"
set_plist "Add :CFBundleName string $scheme"
set_plist "Add :CFBundlePackageType string APPL"
set_plist "Add :CFBundleVersion string 1"
set_plist "Add :CFBundleShortVersionString string 1"
set_plist "Add :MinimumOSVersion string 18.0"
set_plist "Add :CFBundleSupportedPlatforms array"
set_plist "Add :CFBundleSupportedPlatforms:0 string iPhoneSimulator"
set_plist "Add :UIDeviceFamily array"
set_plist "Add :UIDeviceFamily:0 integer 1"
set_plist "Add :UILaunchScreen dict"
for command in "$@"; do
	set_plist "$command"
done
codesign --force --sign - "$app"
xcrun otool -l "$app/$scheme" | grep -A4 '__entitlements' | head -n 6
echo "$app" >"$out/app.path"
echo "ok sim-app: $app"
