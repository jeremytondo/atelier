import Foundation
import Security
import Synchronization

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
  package var description: String { Build.describe(version: version, build: build) }

  /// True when this is an older build than `other`, by version and then by
  /// build number, as far as they can be compared.
  package func isOlder(than other: BundleBuild) -> Bool {
    let mine = version.split(separator: ".").map { Int($0) ?? 0 }
    let theirs = other.version.split(separator: ".").map { Int($0) ?? 0 }
    for index in 0..<max(mine.count, theirs.count) {
      let (a, b) = (index < mine.count ? mine[index] : 0, index < theirs.count ? theirs[index] : 0)
      if a != b { return a < b }
    }
    return (Int(build) ?? 0) < (Int(other.build) ?? 0)
  }
}

/// The app on disk at this app's own path, which an update replaces under the
/// running app: what it is, whether it may be run, and starting its private helper.
package enum InstalledBuild {
  /// Read afresh each time, never from `Bundle.main`, which keeps what it
  /// read at launch. Nil while it cannot be read, as halfway through a copy.
  package static func read(_ app: URL) -> BundleBuild? {
    guard let data = try? Data(contentsOf: app.appending(path: "Contents/Info.plist")),
      let plist = try? PropertyListSerialization.propertyList(from: data, format: nil)
        as? [String: Any],
      let version = plist["CFBundleShortVersionString"] as? String,
      let build = plist["CFBundleVersion"] as? String
    else { return nil }
    return BundleBuild(version: version, build: build)
  }

  /// The command inside the app that `restart` runs.
  static let helper = "Contents/Helpers/atelier-mac"

  /// mise upgrades can leave the previous cask's link behind. Inspect the
  /// link itself, never the target of another link or the rest of PATH.
  package static func retirePublicLink(in bin: URL, app: URL) throws {
    let link = bin.appending(path: "atelier-mac")
    guard let target = try? FileManager.default.destinationOfSymbolicLink(atPath: link.path)
    else { return }
    let expected = app.appending(path: helper)
    let destination = URL(filePath: target, relativeTo: bin).standardizedFileURL
    guard destination.path == expected.standardizedFileURL.path,
      URL(filePath: target, relativeTo: bin).resolvingSymlinksInPath().path
        == expected.resolvingSymlinksInPath().path
    else { return }
    if unlink(link.path) != 0, errno != ENOENT {
      throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
    }
  }

  /// What code must meet to be run as an update: signed by `team`, with
  /// Apple's Developer ID when `developerID`, which a release always is, and
  /// named `identifier`. `team` is the one compiled into this app
  /// (`Build.team`), never read from the app on disk, which an update
  /// replaces.
  static func requirement(identifier: String, team: String, developerID: Bool = true) -> String {
    var text =
      #"anchor apple generic and identifier "\#(identifier)" and certificate leaf[subject.OU] = "\#(team)""#
    if developerID {
      // Apple's Developer ID intermediate, and a Developer ID Application leaf.
      text +=
        " and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists"
    }
    return text
  }

  /// What the app's `atelier-mac` must meet: as `requirement`, named
  /// `identifier.cli`. Checked on disk with the app, and again in the
  /// process `restart` starts, before it runs.
  package static func helperRequirement(
    team: String, identifier: String = "com.elevenideas.Atelier", developerID: Bool = true
  ) -> String {
    requirement(identifier: "\(identifier).cli", team: team, developerID: developerID)
  }

  /// Refusals already found, by the app's path and what it was checked
  /// against, so a refused app is not read in full again until something
  /// in it changes. A pass is never kept, nor a check that could not be
  /// made.
  private static let refusals = Mutex<[String: (Fingerprint, String)]>([:])

  /// Nil when the app at `app` is intact, everything in it included, and it
  /// and its update helper are signed by `team` as `requirement` says, named
  /// `identifier` and `identifier.cli`; otherwise why not, and whether that
  /// is a refusal or a check that could not be made. A copy still being
  /// written fails too, until it is complete: a refusal is kept only when
  /// nothing in the app changed while it was checked, and only when the
  /// code itself is at fault; a check that could not be made, as for want
  /// of memory, a read that failed, or a trust evaluation that did not come
  /// to an answer, is made afresh next time. It reads the whole app, so not
  /// on the cooperative pool.
  package static func signingProblem(
    _ app: URL, team: String, identifier: String = "com.elevenideas.Atelier",
    developerID: Bool = true
  ) -> SigningProblem? {
    guard !team.isEmpty else {
      return SigningProblem(
        text: "this Atelier has no team to check the new one against", isRefusal: true)
    }
    let key = [app.path, team, identifier, developerID ? "developer-id" : "any"]
      .joined(separator: "\u{0}")
    let before = Fingerprint(app)
    if let (seen, problem) = refusals.withLock({ $0[key] }), seen == before {
      return SigningProblem(text: problem, isRefusal: true)
    }
    let problem =
      check(
        app, requirement(identifier: identifier, team: team, developerID: developerID),
        flags: kSecCSCheckAllArchitectures | kSecCSCheckNestedCode | kSecCSStrictValidate)
      ?? check(
        app.appending(path: helper),
        helperRequirement(team: team, identifier: identifier, developerID: developerID),
        flags: kSecCSCheckAllArchitectures | kSecCSStrictValidate
      ).map { SigningProblem(text: "its update helper: \($0.text)", isRefusal: $0.isRefusal) }
    // Written meanwhile, it is another app: nothing is kept for it.
    let after = Fingerprint(app)
    refusals.withLock {
      $0[key] = problem.flatMap { $0.isRefusal && before == after ? (before, $0.text) : nil }
    }
    return problem
  }

  private static func check(_ code: URL, _ text: String, flags: UInt32) -> SigningProblem? {
    var staticCode: SecStaticCode?
    var status = SecStaticCodeCreateWithPath(code as CFURL, [], &staticCode)
    guard status == errSecSuccess, let staticCode else { return SigningProblem(status) }
    var requirement: SecRequirement?
    status = SecRequirementCreateWithString(text as CFString, [], &requirement)
    guard status == errSecSuccess, let requirement else { return SigningProblem(status) }
    status = SecStaticCodeCheckValidity(staticCode, SecCSFlags(rawValue: flags), requirement)
    return status == errSecSuccess ? nil : SigningProblem(status)
  }

  /// Nil when the process `pid`, as the kernel runs it, is valid code that
  /// meets `text`; otherwise why not. The kernel's record of what it
  /// started is checked against the file it came from, so a file replaced
  /// after the check on disk is caught here.
  private static func check(running pid: pid_t, _ text: String) -> String? {
    var code: SecCode?
    var status = SecCodeCopyGuestWithAttributes(
      nil, [kSecGuestAttributePid: pid] as CFDictionary, [], &code)
    guard status == errSecSuccess, let code else { return SigningProblem(status).text }
    var requirement: SecRequirement?
    status = SecRequirementCreateWithString(text as CFString, [], &requirement)
    guard status == errSecSuccess, let requirement else { return SigningProblem(status).text }
    // Strict, as on disk; the other flags there are for code on disk only.
    status = SecCodeCheckValidity(code, SecCSFlags(rawValue: kSecCSStrictValidate), requirement)
    return status == errSecSuccess ? nil : SigningProblem(status).text
  }

  /// What a refusal was found for: every file and folder in the app, by
  /// path, inode, size, and times of change. Anything in it written again
  /// is another app.
  private struct Fingerprint: Equatable {
    var entries: [String: [Int]] = [:]

    init(_ app: URL) {
      func describe(_ path: String) -> [Int]? {
        var info = stat()
        guard lstat(path, &info) == 0 else { return nil }
        return [
          Int(info.st_ino), Int(info.st_size), info.st_ctimespec.tv_sec,
          info.st_ctimespec.tv_nsec, info.st_mtimespec.tv_sec, info.st_mtimespec.tv_nsec,
        ]
      }
      entries[""] = describe(app.path)
      guard let walk = FileManager.default.enumerator(atPath: app.path) else { return }
      while let relative = walk.nextObject() as? String {
        entries[relative] = describe(app.appending(path: relative).path)
      }
    }
  }

  /// Runs the installed helper with `restart` in a session of its own, so
  /// that it outlives this app, which it asks to quit before opening the app
  /// again. It inherits no descriptor but its standard ones, all three
  /// /dev/null: a copy of Atelier's socket would keep it answering after
  /// Atelier quit. `ended` is told how it exited, should that be while this
  /// app still runs. Nil when it started, and otherwise why not.
  ///
  /// The check on disk is of a path, which may be written again before the
  /// program at it starts. So the process is started suspended, and the
  /// code it runs, as the kernel has it, must meet `requirement` before it
  /// is let run; otherwise it is killed before its first instruction, and
  /// `ended` is never told.
  package static func restart(
    _ app: URL, requirement: String, ended: @escaping @Sendable (Int32) -> Void
  ) -> String? {
    let program = app.appending(path: helper).path
    guard FileManager.default.isExecutableFile(atPath: program) else {
      return "\(program) is not there to run"
    }
    var attributes: posix_spawnattr_t?
    posix_spawnattr_init(&attributes)
    defer { posix_spawnattr_destroy(&attributes) }
    // Suspended until checked; a session of its own, no descriptor but
    // those below, every signal handled by default and none blocked,
    // whatever this app had.
    posix_spawnattr_setflags(
      &attributes,
      Int16(
        POSIX_SPAWN_START_SUSPENDED | POSIX_SPAWN_SETSID | POSIX_SPAWN_CLOEXEC_DEFAULT
          | POSIX_SPAWN_SETSIGDEF | POSIX_SPAWN_SETSIGMASK))
    var none = sigset_t()
    sigemptyset(&none)
    posix_spawnattr_setsigmask(&attributes, &none)
    var all = sigset_t()
    sigfillset(&all)
    posix_spawnattr_setsigdefault(&attributes, &all)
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
    let child = pid
    // Not yet reaped, so the pid is this child's and no other's.
    if let problem = check(running: child, requirement) {
      kill(child, SIGKILL)
      _ = reap(child)
      return
        "the update helper it started was not one to run, and was stopped before it ran: \(problem)"
    }
    kill(child, SIGCONT)
    DispatchQueue.global().async {
      guard let status = reap(child) else { return }
      ended(status)
    }
    return nil
  }

  /// Waits for the child `pid` to end; how it ended: its status when it
  /// exited, and 128 and the signal when it was killed, as a shell says.
  /// Nil when it could not be waited for.
  private static func reap(_ pid: pid_t) -> Int32? {
    var result: Int32 = 0
    var waited: pid_t
    repeat { waited = waitpid(pid, &result, 0) } while waited == -1 && errno == EINTR
    guard waited == pid else { return nil }
    let signal = result & 0x7f
    return signal == 0 ? (result >> 8) & 0xff : 128 + signal
  }
}

/// Why the app on disk is not run as an update. A refusal is the code's
/// own fault, and holds until it is written again; otherwise the check
/// could not be made, and is made again.
package struct SigningProblem: Equatable, Sendable {
  package var text: String
  /// False when the check could not be made, which says nothing of the
  /// code: nothing is run meanwhile, and it is checked again.
  package var isRefusal: Bool

  package init(text: String, isRefusal: Bool) {
    self.text = text
    self.isRefusal = isRefusal
  }

  init(_ status: OSStatus) {
    let message = SecCopyErrorMessageString(status, nil) as String? ?? "error \(status)"
    isRefusal = Self.refusals.contains(status)
    text =
      isRefusal
      ? "its signature does not check out (\(message))"
      : "its signature could not be checked (\(message))"
  }

  /// What the code itself is found to be, as against a check that went
  /// wrong: unsigned, signed otherwise than required, or not as signed. Not
  /// `errSecCSSignatureNotVerifiable` or `errSecCSSignatureUntrusted`, which
  /// a trust evaluation that failed for a moment, as when the system's
  /// trust service does not answer, gives as well as a chain that never
  /// checks out: those are checked again, never kept.
  static let refusals: Set<OSStatus> = [
    errSecCSUnsigned, errSecCSSignatureFailed, errSecCSSignatureInvalid,
    errSecCSSignatureUnsupported, errSecCSReqFailed,
    errSecCSBadResource, errSecCSResourcesNotSealed, errSecCSResourcesNotFound,
    errSecCSResourcesInvalid, errSecCSResourceRulesInvalid, errSecCSBadNestedCode,
    errSecCSBadMainExecutable, errSecCSNoMainExecutable, errSecCSBadBundleFormat,
    errSecCSBadObjectFormat, errSecCSInfoPlistFailed, errSecCSStaticCodeNotFound,
    errSecCSUnsealedAppRoot, errSecCSUnsealedFrameworkRoot, errSecCSWeakResourceRules,
    errSecCSWeakResourceEnvelope, errSecCSInvalidSymlink, errSecCSNotAppLike,
    errSecCSInvalidPlatform, errSecCSHostReject, errSecCSRevokedNotarization,
  ]
}
