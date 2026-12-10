// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "XQueueGUI",
    platforms: [.macOS(.v14)],
    products: [
        .library(name: "XQCore", targets: ["XQCore"]),
        .executable(name: "XQueueGUI", targets: ["XQueueGUI"]),
    ],
    targets: [
        // Models, CLI invocation and view-model logic. No UI imports, so it is
        // testable against a fake CLI.
        .target(name: "XQCore"),
        .executableTarget(name: "XQueueGUI", dependencies: ["XQCore"]),
        .testTarget(
            name: "XQCoreTests",
            dependencies: ["XQCore"],
            resources: [.copy("Fixtures"), .copy("fake-xq.sh")]
        ),
    ]
)
