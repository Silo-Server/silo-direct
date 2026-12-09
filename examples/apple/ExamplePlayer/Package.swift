// swift-tools-version: 6.0
import PackageDescription

// A bare player screen and the integration example for Apple apps: it depends on the Swift package the way an app does and
// walks contract v1 in order (Sources/ExamplePlayer/Integration.swift). scripts/build-example-apple.sh builds it for every slice.
//
// This folder is examples/apple/ExamplePlayer, not examples/apple, on purpose: SwiftPM names a path package by its folder, so
// a package at examples/apple and its dependency at apple/ would both be "apple", and the product lookup would search the wrong one.
let package = Package(
    name: "ExamplePlayer",
    platforms: [.iOS(.v18), .tvOS("26.0"), .macOS("26.0")],
    dependencies: [
        .package(path: "../../../apple"),
    ],
    targets: [
        .executableTarget(
            name: "ExamplePlayer",
            dependencies: [.product(name: "SiloDirect", package: "apple")]
        ),
    ],
    swiftLanguageModes: [.v5]
)
