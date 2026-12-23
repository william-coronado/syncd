// swift-tools-version: 6.0
import PackageDescription

// Builds with the Command Line Tools alone: no Xcode project, no
// dependencies. build-app.sh wraps the executable in Syncd.app.
let package = Package(
    name: "SyncdBar",
    platforms: [.macOS(.v15)],
    targets: [
        .target(name: "SyncdKit"),
        .executableTarget(name: "SyncdBar", dependencies: ["SyncdKit"]),
        .testTarget(name: "SyncdKitTests", dependencies: ["SyncdKit"]),
    ]
)
