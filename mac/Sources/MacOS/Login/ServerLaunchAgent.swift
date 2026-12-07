import Client
import Foundation
import ServiceManagement

/// The Atelier server's LaunchAgent that a released app carries, registered
/// with SMAppService; see "On a Mac with Atelier.app" in docs/operations.md.
enum ServerLaunchAgent {
  private static var service: SMAppService { .agent(plistName: "\(BundledServer.label).plist") }

  /// Nil when this build carries no agent, or not the program it runs, as a
  /// development build does not.
  static var status: LoginItemStatus? {
    let bundle = Bundle.main.bundleURL
    guard FileManager.default.fileExists(atPath: bundle.appending(path: BundledServer.agent).path),
      FileManager.default.isExecutableFile(
        atPath: bundle.appending(path: BundledServer.program).path)
    else { return nil }
    return LoginItem.status(of: service)
  }

  /// Unregisters the agent, which stops its server, and registers it again,
  /// which has launchd load it afresh from the app as it is now: registering
  /// what macOS has registered already need not load it. Nil when macOS took
  /// it, and otherwise why not.
  static func reload() async -> String? {
    // This fails when there is nothing to unregister, which is as good.
    try? await service.unregister()
    var failure = ""
    for attempt in 1...3 {
      do {
        try service.register()
        return nil
      } catch {
        failure = error.localizedDescription
      }
      // launchd may still be unloading what was unregistered.
      if attempt < 3 { try? await Task.sleep(for: .milliseconds(500 * attempt)) }
    }
    return failure
  }

  /// Whether launchd has an agent with the server's label loaded, whoever's.
  /// It runs launchctl from its fixed place, never from PATH.
  static var isLoaded: Bool {
    let process = Process()
    process.executableURL = URL(filePath: "/bin/launchctl")
    process.arguments = ["print", "gui/\(getuid())/\(BundledServer.label)"]
    process.standardOutput = FileHandle.nullDevice
    process.standardError = FileHandle.nullDevice
    process.standardInput = FileHandle.nullDevice
    guard (try? process.run()) != nil else { return false }
    process.waitUntilExit()
    return process.terminationStatus == 0
  }

  /// Whether ~/Library/LaunchAgents has the agent `atelier server install`
  /// writes on a Mac without the app, which has the same label.
  static var isInLaunchAgents: Bool {
    FileManager.default.fileExists(
      atPath: FileManager.default.homeDirectoryForCurrentUser
        .appending(path: "Library/LaunchAgents/\(BundledServer.label).plist").path)
  }
}
