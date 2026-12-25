// swift-tools-version: 6.0
import PackageDescription

// The Swift package of the bundle. SiloDirectC.xcframework is built by scripts/build-xcframework.sh and is not committed.
//
// A release tag's commit adds a Package.swift at the repository root, so SwiftPM can resolve the repository by URL and
// version. scripts/release-manifest.sh writes it from this file, changing only the two lines marked "release:": the sources
// are under apple/ there, and the binary target is the release's zip, named by URL and checksum.
//
// Sources/ShunpikeDevice is a generated copy of shunpike's Swift glue (scripts/vendor-glue.sh), because a Swift package
// cannot name a source folder outside its own root; scripts/check-glue.sh fails when the copy differs from the glue of the
// shunpike version the Go side builds against.
let sources = "Sources" // release: sources
let siloDirectC = Target.binaryTarget(name: "SiloDirectC", path: "SiloDirectC.xcframework") // release: binary target

let package = Package(
    name: "SiloDirect",
    platforms: [.iOS(.v18), .tvOS("26.0"), .macOS("26.0")],
    products: [
        .library(name: "SiloDirect", targets: ["SiloDirect"]),
    ],
    targets: [
        siloDirectC,
        .target(name: "ShunpikeDevice", path: "\(sources)/ShunpikeDevice"),
        .target(
            name: "SiloDirect",
            dependencies: ["SiloDirectC", "ShunpikeDevice"],
            path: "\(sources)/SiloDirect",
            // Resources/LICENSE and Resources/THIRD_PARTY_NOTICES.txt are copies of the root files (CI compares them), so they
            // sit at the root of the resource bundle and SiloDirectClient.licenseURL and .thirdPartyNoticesURL name them.
            resources: [
                .process("PrivacyInfo.xcprivacy"),
                .copy("Resources/LICENSE"),
                .copy("Resources/THIRD_PARTY_NOTICES.txt"),
            ]
        ),
        // The Keychain checks, run as an app (scripts/run-apple-checks.sh): a package test bundle has no host app, so it has no
        // keychain entitlement. Not a product, so a package that depends on this one never sees it.
        .executableTarget(
            name: "KeyChecks",
            dependencies: ["SiloDirect", "ShunpikeDevice", "SiloDirectC"],
            path: "\(sources)/KeyChecks"
        ),
    ],
    // Swift 5 language mode: the client keeps its mutable state behind one lock, which strict concurrency cannot see.
    swiftLanguageModes: [.v5]
)
