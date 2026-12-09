// swift-tools-version: 6.0
import PackageDescription

// A bare player screen and the integration example for Apple apps: it depends on the Swift package the way an app does and
// walks contract v1 in order (Sources/ExamplePlayer/Integration.swift). scripts/build-example-apple.sh builds it for every slice.
let package = Package(
    name: "ExamplePlayer",
    platforms: [.iOS(.v18), .tvOS("26.0"), .macOS("26.0")],
    dependencies: [
        .package(path: "../../apple"),
    ],
    targets: [
        .executableTarget(
            name: "ExamplePlayer",
            dependencies: [.product(name: "SiloDirect", package: "apple")]
        ),
    ],
    swiftLanguageModes: [.v5]
)
