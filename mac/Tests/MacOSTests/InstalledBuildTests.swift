import Foundation
import Testing

@testable import MacOS

/// The app on disk under the running one: read afresh, and its own
/// `atelier-mac restart` run apart from this process. A stand-in script
/// takes the command's place, so nothing real is quit or opened.
@Suite struct InstalledBuildTests {
  private func bundle() throws -> URL {
    let app = FileManager.default.temporaryDirectory.appending(
      path: "atelier-installed-\(UUID().uuidString.prefix(8))/Atelier.app")
    try FileManager.default.createDirectory(
      at: app.appending(path: "Contents/Helpers"), withIntermediateDirectories: true)
    return app
  }

  private func write(_ app: URL, version: String, build: String) throws {
    let plist: [String: Any] = ["CFBundleShortVersionString": version, "CFBundleVersion": build]
    try PropertyListSerialization.data(fromPropertyList: plist, format: .xml, options: 0)
      .write(to: app.appending(path: "Contents/Info.plist"))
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

  @Test func theRestartRunsTheAppsOwnCommandInASessionOfItsOwn() async throws {
    let app = try bundle()
    #expect(InstalledBuild.restart(app)?.hasSuffix("is not there to run") == true)
    let record = app.deletingLastPathComponent().appending(path: "ran")
    let helper = app.appending(path: "Contents/Helpers/atelier-mac")
    // Says what it was asked, its pid, and its process group, which a new
    // session's leader leads.
    try """
    #!/bin/sh
    echo "$1 $$ $(ps -o pgid= -p $$ | tr -d ' ')" > '\(record.path)'
    """.write(to: helper, atomically: true, encoding: .utf8)
    try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: helper.path)
    #expect(InstalledBuild.restart(app) == nil)
    var text = ""
    for _ in 0..<200 {
      text = (try? String(contentsOf: record, encoding: .utf8)) ?? ""
      if text.hasSuffix("\n") { break }
      try await Task.sleep(for: .milliseconds(10))
    }
    let words = text.split(whereSeparator: \.isWhitespace).map(String.init)
    #expect(words.first == "restart")
    try #require(words.count == 3)
    // Its own group, not this process's, so it outlives the app.
    #expect(words[1] == words[2])
    #expect(words[2] != String(getpgrp()))
  }
}
