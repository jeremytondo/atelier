import Foundation
import ServiceManagement

/// What launchd has loaded as the Atelier server in this user's session,
/// whoever's agent it is, as `launchctl print` describes it.
package struct LoadedServerAgent: Sendable, Equatable {
  /// The plist launchd loaded it from: one inside an app, as SMAppService
  /// loads them, or the one `atelier server install` writes in
  /// ~/Library/LaunchAgents. Nil when the print does not say.
  package let definition: String?
  /// The server's process, while it runs.
  package let pid: Int32?

  package init(definition: String?, pid: Int32?) {
    self.definition = definition
    self.pid = pid
  }

  /// From `launchctl print`'s output. Only the service's own keys count:
  /// its nested dictionaries, such as its coalitions, have their own.
  package init(print output: String) {
    var definition: String?
    var pid: Int32?
    var depth = 0
    for raw in output.split(separator: "\n") {
      let line = raw.trimmingCharacters(in: .whitespaces)
      if line == "}" {
        depth -= 1
        continue
      }
      if depth == 1, let separator = line.range(of: " = ") {
        let key = String(line[..<separator.lowerBound])
        let value = String(line[separator.upperBound...])
        if key == "path" { definition = value }
        if key == "pid" { pid = Int32(value) }
      }
      if line.hasSuffix("{") { depth += 1 }
    }
    self.init(definition: definition, pid: pid)
  }
}

/// The Atelier server's LaunchAgent that this app carries, at
/// Contents/Library/LaunchAgents/dev.atelier.server.plist, running the app's
/// own Contents/Helpers/atelier. SMAppService registers it for this app, so
/// it runs at every login, shows in Login Items under Atelier, and runs from
/// whichever app is at this place, which is how an upgrade replaces it.
///
/// `atelier server install` writes an agent with the same label on a Mac
/// without the app, and launchd runs one service per label, so what launchd
/// has loaded is asked of launchd, not assumed.
enum ServerLaunchAgent {
  static let label = "dev.atelier.server"
  static let plist = "Contents/Library/LaunchAgents/\(label).plist"

  private static var service: SMAppService { .agent(plistName: "\(label).plist") }

  /// Nil when this build carries no agent, or not the program it runs, as a
  /// development build does not.
  static var status: LoginItemStatus? {
    guard carries(bundle: Bundle.main.bundleURL) else { return nil }
    return LoginItem.status(of: service)
  }

  static func carries(bundle: URL) -> Bool {
    FileManager.default.fileExists(atPath: bundle.appending(path: plist).path)
      && FileManager.default.isExecutableFile(
        atPath: bundle.appending(path: "Contents/Helpers/atelier").path)
  }

  /// With `again`, unregisters it first: registering what macOS has
  /// registered already need not load it, and unregistering first does.
  static func register(again: Bool) -> String? {
    do {
      if again { try service.unregister() }
      try service.register()
      return nil
    } catch {
      return error.localizedDescription
    }
  }

  static func loaded() -> LoadedServerAgent? {
    guard let output = launchctl("print", target), output.status == 0 else { return nil }
    return LoadedServerAgent(print: output.text)
  }

  /// Kills the server and starts it again from its program as it is on disk
  /// now, which after an upgrade in place is the new one.
  static func restart() -> String? {
    guard let output = launchctl("kickstart", "-k", target) else {
      return "launchctl could not be run."
    }
    guard output.status == 0 else {
      let text = output.text.trimmingCharacters(in: .whitespacesAndNewlines)
      return text.isEmpty ? "launchctl kickstart failed with status \(output.status)." : text
    }
    return nil
  }

  /// The agent `atelier server install` writes, when it is there.
  static var handWritten: String? {
    let path = FileManager.default.homeDirectoryForCurrentUser
      .appending(path: "Library/LaunchAgents/\(label).plist").path
    return FileManager.default.fileExists(atPath: path) ? path : nil
  }

  private static var target: String { "gui/\(getuid())/\(label)" }

  /// Runs launchctl from its fixed place, never from PATH. Nil when it
  /// could not be run at all.
  private static func launchctl(_ arguments: String...) -> (status: Int32, text: String)? {
    let process = Process()
    process.executableURL = URL(filePath: "/bin/launchctl")
    process.arguments = arguments
    let pipe = Pipe()
    process.standardOutput = pipe
    process.standardError = pipe
    process.standardInput = FileHandle.nullDevice
    guard (try? process.run()) != nil else { return nil }
    let data = pipe.fileHandleForReading.readDataToEndOfFile()
    process.waitUntilExit()
    return (process.terminationStatus, String(decoding: data, as: UTF8.self))
  }
}
