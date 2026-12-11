// swift-tools-version: 6.0
import PackageDescription

// The Swift package of the bundle. SiloDirectC.xcframework is built by scripts/build-xcframework.sh and is not committed; a
// release replaces its path with the published zip's URL and checksum.
//
// Sources/ShunpikeDevice is a generated copy of shunpike's Swift glue (scripts/vendor-glue.sh), because a Swift package
// cannot name a source folder outside its own root; scripts/check-glue.sh fails when the copy differs from the glue of the
// shunpike version the Go side builds against.
let package = Package(
    name: "SiloDirect",
    platforms: [.iOS(.v18), .tvOS("26.0"), .macOS("26.0")],
    products: [
        .library(name: "SiloDirect", targets: ["SiloDirect"]),
    ],
    targets: [
        .binaryTarget(name: "SiloDirectC", path: "SiloDirectC.xcframework"),
        .target(name: "ShunpikeDevice"),
        .target(
            name: "SiloDirect",
            dependencies: ["SiloDirectC", "ShunpikeDevice"],
            resources: [.process("PrivacyInfo.xcprivacy")]
        ),
        // The Keychain checks, run as an app (scripts/run-apple-checks.sh): a package test bundle has no host app, so it has no
        // keychain entitlement. Not a product, so a package that depends on this one never sees it.
        .executableTarget(name: "KeyChecks", dependencies: ["SiloDirect", "ShunpikeDevice", "SiloDirectC"]),
    ],
    // Swift 5 language mode: the client keeps its mutable state behind one lock, which strict concurrency cannot see.
    swiftLanguageModes: [.v5]
)
