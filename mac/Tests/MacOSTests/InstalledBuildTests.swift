import Foundation
import Security
import Synchronization
import Testing

@testable import Client

/// The app on disk under the running one, for real: its Info.plist read
/// afresh, its signature checked against the team, and its own `atelier-mac
/// restart` run apart from this process. Temporary bundles with stand-in
/// scripts take the app's place, so nothing real is quit, opened or
/// installed. The signing tests use an Apple Development identity from the
/// keychain when there is one, never a Developer ID one.
@Suite final class InstalledBuildTests {
  // Swift Testing creates a fresh suite instance for each test.
  private var roots: [URL] = []

  deinit {
    for root in roots {
      do {
        try FileManager.default.removeItem(at: root)
      } catch {
        Issue.record(error)
      }
    }
  }

  private func bundle() throws -> URL {
    let root = FileManager.default.temporaryDirectory.appending(
      path: "atelier-installed-\(UUID().uuidString)")
    try FileManager.default.createDirectory(at: root, withIntermediateDirectories: false)
    roots.append(root)
    let app = root.appending(path: "Atelier.app")
    try FileManager.default.createDirectory(
      at: app.appending(path: "Contents/Helpers"), withIntermediateDirectories: true)
    try FileManager.default.createDirectory(
      at: app.appending(path: "Contents/MacOS"), withIntermediateDirectories: true)
    return app
  }

  @Test func upgradeRetiresOnlyTheDirectLinkToThePrivateHelper() throws {
    let app = try bundle()
    let bin = app.deletingLastPathComponent().appending(path: "bin", directoryHint: .isDirectory)
    let files = FileManager.default
    try files.createDirectory(at: bin, withIntermediateDirectories: false)
    let link = bin.appending(path: "atelier-mac")
    let helper = app.appending(path: InstalledBuild.helper)
    try Data("helper".utf8).write(to: helper)
    try InstalledBuild.retirePublicLink(in: bin, app: app)
    for target in [helper.path, "../Atelier.app/Contents/Helpers/atelier-mac"] {
      try files.createSymbolicLink(atPath: link.path, withDestinationPath: target)
      try InstalledBuild.retirePublicLink(in: bin, app: app)
      #expect(!files.fileExists(atPath: link.path))
      #expect(try Data(contentsOf: helper) == Data("helper".utf8))
    }
    try files.createSymbolicLink(atPath: link.path, withDestinationPath: "someone-else")
    try InstalledBuild.retirePublicLink(in: bin, app: app)
    #expect(try files.destinationOfSymbolicLink(atPath: link.path) == "someone-else")
    try files.removeItem(at: link)
    try Data("mine".utf8).write(to: link)
    try InstalledBuild.retirePublicLink(in: bin, app: app)
    #expect(try Data(contentsOf: link) == Data("mine".utf8))
  }

  private func write(_ app: URL, version: String, build: String) throws {
    let plist: [String: Any] = [
      "CFBundleIdentifier": "com.elevenideas.Atelier", "CFBundleExecutable": "Atelier",
      "CFBundlePackageType": "APPL", "CFBundleShortVersionString": version,
      "CFBundleVersion": build,
    ]
    try PropertyListSerialization.data(fromPropertyList: plist, format: .xml, options: 0)
      .write(to: app.appending(path: "Contents/Info.plist"))
  }

  private func script(_ url: URL, _ text: String) throws {
    try ("#!/bin/sh\n" + text + "\n").write(to: url, atomically: true, encoding: .utf8)
    try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: url.path)
  }

  /// An app with a main program and an atelier-mac, unsigned.
  private func app() throws -> URL {
    let app = try bundle()
    try write(app, version: "0.4.1", build: "131")
    try script(app.appending(path: "Contents/MacOS/Atelier"), "exit 0")
    try script(app.appending(path: InstalledBuild.helper), "exit 0")
    // A resource the signature seals, which no restart reads.
    let resources = app.appending(path: "Contents/Resources")
    try FileManager.default.createDirectory(at: resources, withIntermediateDirectories: true)
    try "sealed\n".write(to: resources.appending(path: "data.txt"), atomically: true, encoding: .utf8)
    return app
  }

  /// Runs a program to its end, within a minute; its output and status.
  @discardableResult
  private static func run(_ program: String, _ arguments: [String]) -> (String, Int32) {
    let process = Process()
    process.executableURL = URL(filePath: program)
    process.arguments = arguments
    let output = Pipe()
    process.standardOutput = output
    process.standardError = output
    process.standardInput = FileHandle.nullDevice
    let ended = DispatchSemaphore(value: 0)
    process.terminationHandler = { _ in ended.signal() }
    guard (try? process.run()) != nil else { return ("", -1) }
    let data = output.fileHandleForReading.readDataToEndOfFile()
    guard ended.wait(timeout: .now() + 60) == .success else {
      process.terminate()
      return ("timed out", -1)
    }
    return (String(decoding: data, as: UTF8.self), process.terminationStatus)
  }

  /// The SHA-1 of an Apple Development identity in the keychain; nil when
  /// there is none, as in CI.
  private static let developmentIdentity: String? = {
    let (listing, _) = run("/usr/bin/security", ["find-identity", "-v", "-p", "codesigning"])
    return listing.split(separator: "\n").first { $0.contains("\"Apple Development:") }
      .flatMap { line in line.split(separator: " ").first { $0.count == 40 }.map(String.init) }
  }()

  /// Signs the helper, then the app, as packaging does; the team codesign
  /// recorded.
  private func sign(_ app: URL, as identity: String, helperIdentifier: String) throws -> String {
    let helper = app.appending(path: InstalledBuild.helper).path
    let (helperOutput, helperStatus) = Self.run(
      "/usr/bin/codesign",
      ["--force", "--identifier", helperIdentifier, "--sign", identity, helper])
    try #require(helperStatus == 0, "\(helperOutput)")
    let (appOutput, appStatus) = Self.run(
      "/usr/bin/codesign", ["--force", "--sign", identity, app.path])
    try #require(appStatus == 0, "\(appOutput)")
    let (details, _) = Self.run("/usr/bin/codesign", ["-dv", app.path])
    return try #require(
      details.split(separator: "\n").first { $0.hasPrefix("TeamIdentifier=") }
        .map { String($0.dropFirst("TeamIdentifier=".count)) })
  }

  @Test func theBuildIsReadFromDiskEachTime() throws {
    let app = try bundle()
    #expect(InstalledBuild.read(app) == nil)
    try write(app, version: "0.4.0", build: "130")
    #expect(InstalledBuild.read(app) == BundleBuild(version: "0.4.0", build: "130"))
    // Replaced under it, as an update does.
    try write(app, version: "0.4.1", build: "131")
    #expect(InstalledBuild.read(app)?.description == "0.4.1 (131)")
  }

  /// What a stand-in `atelier-mac` is named when it signs itself ad hoc,
  /// and a requirement that such code meets.
  private static let helperIdentifier = "com.elevenideas.Atelier.cli"
  private static let adHoc = #"identifier "com.elevenideas.Atelier.cli""#

  /// Builds a stand-in `atelier-mac` into `app`, signed ad hoc. It writes to
  /// its own path and ".ran" what it was asked, its pid and process group,
  /// and every descriptor it has open past the standard three; then exits
  /// with 3.
  private func probe(_ app: URL) throws {
    let source = app.deletingLastPathComponent().appending(path: "probe.c")
    try """
      #include <fcntl.h>
      #include <stdio.h>
      #include <string.h>
      #include <unistd.h>
      int main(int argc, char **argv) {
        char open_fds[1024] = "";
        for (int fd = 3; fd < 256; fd++) {
          if (fcntl(fd, F_GETFD) != -1) {
            char word[8];
            snprintf(word, sizeof word, " %d", fd);
            strlcat(open_fds, word, sizeof open_fds);
          }
        }
        char path[4096];
        snprintf(path, sizeof path, "%s.ran", argv[0]);
        FILE *record = fopen(path, "w");
        if (!record) return 1;
        fprintf(record, "%s %d %d fds:%s\\n", argc > 1 ? argv[1] : "", getpid(), getpgrp(), open_fds);
        fclose(record);
        return 3;
      }
      """.write(to: source, atomically: true, encoding: .utf8)
    let helper = app.appending(path: InstalledBuild.helper).path
    let (built, status) = Self.run("/usr/bin/cc", ["-o", helper, source.path])
    try #require(status == 0, "\(built)")
    let (signed, signStatus) = Self.run(
      "/usr/bin/codesign", ["--force", "--sign", "-", "--identifier", Self.helperIdentifier, helper])
    try #require(signStatus == 0, "\(signed)")
  }

  /// Where the stand-in writes, once it has run.
  private func record(_ app: URL) -> URL {
    app.appending(path: InstalledBuild.helper + ".ran")
  }

  @Test func theRestartRunsTheAppsOwnCommandAloneWithNothingOfThisProcessOpen() async throws {
    let app = try bundle()
    #expect(
      InstalledBuild.restart(app, requirement: Self.adHoc) { _ in }?.hasSuffix(
        "is not there to run") == true)
    try probe(app)
    // Open here, and not closed on exec: as Atelier's socket was.
    let file = open("/dev/null", O_RDONLY)
    let listener = socket(AF_UNIX, SOCK_STREAM, 0)
    defer {
      close(file)
      close(listener)
    }
    try #require(file > 2 && listener > 2)
    #expect(fcntl(file, F_GETFD) & FD_CLOEXEC == 0)
    let status = Mutex<Int32?>(nil)
    #expect(
      InstalledBuild.restart(app, requirement: Self.adHoc) { ended in
        status.withLock { $0 = ended }
      } == nil)
    for _ in 0..<500 where status.withLock({ $0 }) == nil {
      try await Task.sleep(for: .milliseconds(10))
    }
    #expect(status.withLock { $0 } == 3)
    let words = try String(contentsOf: record(app), encoding: .utf8)
      .split(whereSeparator: \.isWhitespace).map(String.init)
    try #require(words.count == 4, "\(words)")
    #expect(words[0] == "restart")
    // Its own group, not this process's, so it outlives the app.
    #expect(words[1] == words[2])
    #expect(words[2] != String(getpgrp()))
    // Nothing but its standard descriptors.
    #expect(words[3] == "fds:")
  }

  @Test func anAtelierMacThatIsNotTheTeamsIsKilledBeforeItRuns() async throws {
    // As one written over the checked one between the check and the start:
    // signed, but not by the team.
    let app = try bundle()
    try probe(app)
    let ended = Mutex(false)
    let failure = InstalledBuild.restart(
      app, requirement: InstalledBuild.helperRequirement(team: "ABCDE12345")
    ) { _ in ended.withLock { $0 = true } }
    #expect(failure?.contains("was stopped before it ran") == true)
    #expect(failure?.contains("does not check out") == true)
    // An unsigned script, whatever its interpreter is signed as.
    try script(
      app.appending(path: InstalledBuild.helper),
      "echo ran > '\(record(app).path)'")
    let scripted = InstalledBuild.restart(app, requirement: Self.adHoc) { _ in
      ended.withLock { $0 = true }
    }
    #expect(scripted?.contains("was stopped before it ran") == true)
    try await Task.sleep(for: .milliseconds(200))
    // Neither ran a line, and neither is reported as a restart that ended.
    #expect(!FileManager.default.fileExists(atPath: record(app).path))
    #expect(!ended.withLock { $0 })
  }

  @Test(.enabled(if: developmentIdentity != nil, "needs an Apple Development identity"))
  func anAtelierMacSignedByTheTeamIsLetRun() async throws {
    // The requirement as the app holds an update to it, less Developer ID.
    let identity = try #require(Self.developmentIdentity)
    let app = try bundle()
    try probe(app)
    let (signed, status) = Self.run(
      "/usr/bin/codesign",
      [
        "--force", "--identifier", Self.helperIdentifier, "--sign", identity,
        app.appending(path: InstalledBuild.helper).path,
      ])
    try #require(status == 0, "\(signed)")
    let (details, _) = Self.run(
      "/usr/bin/codesign", ["-dv", app.appending(path: InstalledBuild.helper).path])
    let team = try #require(
      details.split(separator: "\n").first { $0.hasPrefix("TeamIdentifier=") }
        .map { String($0.dropFirst("TeamIdentifier=".count)) })
    let ended = Mutex<Int32?>(nil)
    #expect(
      InstalledBuild.restart(
        app, requirement: InstalledBuild.helperRequirement(team: team, developerID: false)
      ) { status in ended.withLock { $0 = status } } == nil)
    for _ in 0..<500 where ended.withLock({ $0 }) == nil {
      try await Task.sleep(for: .milliseconds(10))
    }
    #expect(ended.withLock { $0 } == 3)
    #expect(FileManager.default.fileExists(atPath: record(app).path))
  }

  @Test func onlyWhatTheCodeIsFoundToBeIsKeptAsARefusal() {
    #expect(SigningProblem(errSecCSReqFailed).isRefusal)
    #expect(SigningProblem(errSecCSUnsigned).isRefusal)
    #expect(SigningProblem(errSecCSSignatureFailed).isRefusal)
    #expect(SigningProblem(errSecCSBadResource).isRefusal)
    // A check that went wrong is made again next time, as is a trust
    // evaluation that may only have failed for a moment.
    for status in [
      errSecCSInternalError, errSecAllocate, errSecIO, errSecCSDBAccess,
      errSecCSSignatureNotVerifiable, errSecCSSignatureUntrusted,
    ] {
      let problem = SigningProblem(status)
      #expect(!problem.isRefusal)
      #expect(problem.text.hasPrefix("its signature could not be checked"))
    }
  }

  @Test func anAppThatIsUnsignedOrSignedAdHocIsRefused() throws {
    let app = try app()
    let unsigned = InstalledBuild.signingProblem(app, team: "ABCDE12345")
    #expect(unsigned?.text.contains("signature does not check out") == true)
    #expect(unsigned?.isRefusal == true)
    Self.run(
      "/usr/bin/codesign",
      [
        "--force", "--identifier", "com.elevenideas.Atelier.cli",
        "--sign", "-", app.appending(path: InstalledBuild.helper).path,
      ])
    let (output, status) = Self.run("/usr/bin/codesign", ["--force", "--sign", "-", app.path])
    try #require(status == 0, "\(output)")
    #expect(InstalledBuild.signingProblem(app, team: "ABCDE12345", developerID: false) != nil)
    // And with no team to check against, nothing is.
    #expect(InstalledBuild.signingProblem(app, team: "")?.text.contains("no team") == true)
  }

  @Test(.enabled(if: developmentIdentity != nil, "needs an Apple Development identity"))
  func onlyTheTeamsSignatureWithDeveloperIDAndBothIdentifiersPass() throws {
    let identity = try #require(Self.developmentIdentity)
    let app = try app()
    let team = try sign(app, as: identity, helperIdentifier: "com.elevenideas.Atelier.cli")
    // A release must be Developer ID: an Apple Development signature is
    // not, and it is the requirement that says so, asked first and afresh.
    let notDeveloperID = InstalledBuild.signingProblem(app, team: team)
    #expect(notDeveloperID?.text.contains("requirement") == true)
    #expect(notDeveloperID?.isRefusal == true)
    // Another team, by the requirement less Developer ID.
    let otherTeam = InstalledBuild.signingProblem(app, team: "ZZZZZ99999", developerID: false)
    #expect(otherTeam?.text.contains("requirement") == true)
    // Neither refusal is taken for the team's own, on the same app.
    #expect(InstalledBuild.signingProblem(app, team: team, developerID: false) == nil)
    #expect(InstalledBuild.signingProblem(app, team: team) == notDeveloperID)
    // An atelier-mac that is not Atelier's, though the team's.
    let other = try self.app()
    _ = try sign(other, as: identity, helperIdentifier: "com.example.other")
    let problem = InstalledBuild.signingProblem(other, team: team, developerID: false)
    #expect(problem?.text.hasPrefix("its update helper:") == true)
  }

  @Test(.enabled(if: developmentIdentity != nil, "needs an Apple Development identity"))
  func aRefusalIsNotKeptOnceAnythingInTheAppIsWrittenAgain() throws {
    let identity = try #require(Self.developmentIdentity)
    let app = try app()
    let team = try sign(app, as: identity, helperIdentifier: "com.elevenideas.Atelier.cli")
    // A sealed resource changed, as halfway through a copy: refused.
    let resource = app.appending(path: "Contents/Resources/data.txt")
    try "half\n".write(to: resource, atomically: true, encoding: .utf8)
    #expect(InstalledBuild.signingProblem(app, team: team, developerID: false) != nil)
    // The copy finished: as signed again, and nothing is stuck.
    try "sealed\n".write(to: resource, atomically: true, encoding: .utf8)
    #expect(InstalledBuild.signingProblem(app, team: team, developerID: false) == nil)
    // So too for the main program, signed again.
    try script(app.appending(path: "Contents/MacOS/Atelier"), "exit 1")
    #expect(InstalledBuild.signingProblem(app, team: team, developerID: false) != nil)
    _ = try sign(app, as: identity, helperIdentifier: "com.elevenideas.Atelier.cli")
    #expect(InstalledBuild.signingProblem(app, team: team, developerID: false) == nil)
  }

  @Test func theRequirementAsksForDeveloperIDByDefault() {
    let text = InstalledBuild.requirement(identifier: "com.elevenideas.Atelier", team: "ABCDE12345")
    #expect(
      text
        == #"anchor apple generic and identifier "com.elevenideas.Atelier" and certificate leaf[subject.OU] = "ABCDE12345" and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists"#
    )
  }
}
