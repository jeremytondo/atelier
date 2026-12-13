// swift-tools-version: 6.2
import PackageDescription

// Each layer knows only the one below it: `UI`, then `AtelierKit`, then
// `MacOS`. `DesktopBridge` is the one piece of Objective-C, which only `MacOS`
// uses. `Client` is what the `atelier-mac` command and the app's server agree on,
// so the command never links the app's behavior. `ServerLink` is the app's
// WebSocket to the Atelier server on this Mac, over which `AtelierKit` offers
// `mac.*`. `App/` holds the bundle that links `UI` and `AtelierKit`.
let package = Package(
  name: "Atelier",
  platforms: [.macOS(.v26)],
  products: [
    .library(name: "UI", targets: ["UI"]),
    .library(name: "AtelierKit", targets: ["AtelierKit"]),
    .executable(name: "atelier-mac", targets: ["CLI"]),
  ],
  dependencies: [
    .package(url: "https://github.com/apple/swift-argument-parser", from: "1.6.0"),
    .package(url: "https://github.com/dduan/TOMLDecoder", from: "0.4.5"),
  ],
  targets: [
    .target(name: "UI", dependencies: ["AtelierKit"]),
    .target(
      name: "AtelierKit",
      dependencies: [
        "MacOS", "Client", "ServerLink",
        .product(name: "TOMLDecoder", package: "TOMLDecoder"),
      ],
      // The one copy of mac.*'s registration, which the Go server's tests read too.
      resources: [.copy("Provider/provider-register.json")]),
    .target(name: "MacOS", dependencies: ["DesktopBridge", "Client"]),
    .target(name: "DesktopBridge"),
    .target(name: "Client"),
    .target(name: "ServerLink"),
    .executableTarget(
      name: "CLI",
      dependencies: [
        "Client",
        .product(name: "ArgumentParser", package: "swift-argument-parser"),
      ]),
    .testTarget(name: "AtelierKitTests", dependencies: ["AtelierKit", "ServerLink"]),
    .testTarget(name: "UITests", dependencies: ["UI", "AtelierKit", "Client"]),
    .testTarget(name: "MacOSTests", dependencies: ["MacOS", "Client"]),
    .testTarget(name: "CLITests", dependencies: ["CLI"]),
    .testTarget(name: "ServerLinkTests", dependencies: ["ServerLink"]),
  ],
  swiftLanguageModes: [.v6]
)
