import Foundation
import Security

/// A build of the app as its Info.plist names it: `CFBundleShortVersionString`
/// and `CFBundleVersion`, which a release writes from `Build.version` and
/// `Build.number`.
package struct BundleBuild: Equatable, Sendable {
  package var version: String
  package var build: String

  package init(version: String, build: String) {
    self.version = version
    self.build = build
  }

  /// As shown to a person: 0.3.0 (112).
  package var description: String { "\(version) (\(build))" }
}

/// The app on disk at this app's own path, which an update replaces under the
/// running app: what it is, whether it may be run, and running its
/// `atelier-mac restart`.
enum InstalledBuild {
  /// Read afresh each time, never from `Bundle.main`, which keeps what it
  /// read at launch. Nil while it cannot be read, as halfway through a copy.
  static func read(_ app: URL) -> BundleBuild? {
    guard let data = try? Data(contentsOf: app.appending(path: "Contents/Info.plist")),
      let plist = try? PropertyListSerialization.propertyList(from: data, format: nil)
        as? [String: Any],
      let version = plist["CFBundleShortVersionString"] as? String,
      let build = plist["CFBundleVersion"] as? String
    else { return nil }
    return BundleBuild(version: version, build: build)
  }

  /// Nil when the app at `app` is intact, everything in it included, and
  /// signed with Apple's Developer ID by the team that signed this running
  /// app, with this app's identifier; otherwise why not. A copy still being
  /// written fails too, until it is complete.
  static func signingProblem(_ app: URL) -> String? {
    guard let team = ownTeam() else {
      return "this Atelier is not signed by a team, so it cannot tell who signed the new one"
    }
    let identifier = Bundle.main.bundleIdentifier ?? "com.elevenideas.Atelier"
    var code: SecStaticCode?
    var status = SecStaticCodeCreateWithPath(app as CFURL, [], &code)
    guard status == errSecSuccess, let code else { return describe(status) }
    var requirement: SecRequirement?
    status = SecRequirementCreateWithString(
      """
      anchor apple generic and identifier "\(identifier)" \
      and certificate leaf[subject.OU] = "\(team)"
      """ as CFString, [], &requirement)
    guard status == errSecSuccess, let requirement else { return describe(status) }
    let flags = SecCSFlags(
      rawValue: kSecCSCheckAllArchitectures | kSecCSCheckNestedCode | kSecCSStrictValidate)
    status = SecStaticCodeCheckValidity(code, flags, requirement)
    return status == errSecSuccess ? nil : describe(status)
  }

  /// The team that signed this running app; nil for one signed ad hoc or
  /// with no team.
  private static func ownTeam() -> String? {
    var code: SecCode?
    guard SecCodeCopySelf([], &code) == errSecSuccess, let code else { return nil }
    var staticCode: SecStaticCode?
    guard SecCodeCopyStaticCode(code, [], &staticCode) == errSecSuccess, let staticCode
    else { return nil }
    var info: CFDictionary?
    guard
      SecCodeCopySigningInformation(
        staticCode, SecCSFlags(rawValue: kSecCSSigningInformation), &info) == errSecSuccess,
      let info = info as? [String: Any]
    else { return nil }
    return info[kSecCodeInfoTeamIdentifier as String] as? String
  }

  private static func describe(_ status: OSStatus) -> String {
    let text = SecCopyErrorMessageString(status, nil) as String? ?? "error \(status)"
    return "its signature does not check out (\(text))"
  }

  /// Runs the app's own `atelier-mac restart` in a session of its own, so
  /// that it outlives this app, which it asks to quit before opening the app
  /// again. Its output goes nowhere. Nil when it started, and otherwise why
  /// not.
  static func restart(_ app: URL) -> String? {
    let program = app.appending(path: "Contents/Helpers/atelier-mac").path
    guard FileManager.default.isExecutableFile(atPath: program) else {
      return "\(program) is not there to run"
    }
    var attributes: posix_spawnattr_t?
    posix_spawnattr_init(&attributes)
    defer { posix_spawnattr_destroy(&attributes) }
    posix_spawnattr_setflags(&attributes, Int16(POSIX_SPAWN_SETSID))
    var actions: posix_spawn_file_actions_t?
    posix_spawn_file_actions_init(&actions)
    defer { posix_spawn_file_actions_destroy(&actions) }
    for descriptor: Int32 in [0, 1, 2] {
      posix_spawn_file_actions_addopen(
        &actions, descriptor, "/dev/null", descriptor == 0 ? O_RDONLY : O_WRONLY, 0)
    }
    let arguments = [program, "restart"]
    var argv: [UnsafeMutablePointer<CChar>?] = arguments.map { strdup($0) } + [nil]
    defer { for argument in argv { free(argument) } }
    var pid: pid_t = 0
    let status = posix_spawn(&pid, program, &actions, &attributes, &argv, environ)
    guard status == 0 else {
      return "\(program) did not start: \(String(cString: strerror(status)))"
    }
    // Reaped when it ends, should it end while this app still runs.
    let child = pid
    DispatchQueue.global().async {
      var ended: Int32 = 0
      waitpid(child, &ended, 0)
    }
    return nil
  }
}
