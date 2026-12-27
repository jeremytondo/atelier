import Client
import Foundation
import Testing

@testable import AtelierSupport

/// What `atelier doctor` makes of what it finds. Nothing here reaches a
/// running Atelier: the app's answer is handed in.
@Suite struct DoctorTests {
  private let matching = InstalledApp(
    path: "/Applications/Atelier.app", version: Build.version, build: Build.number)

  private func report(
    build: String = Build.number, core: String? = nil, hasAccessibility: Bool = true,
    login: String = "enabled", needsAttention: Bool = false, problems: [AppReport.Problem] = []
  ) -> AppReport {
    AppReport(
      version: Build.version, build: build, core: core, path: "/Applications/Atelier.app",
      hasAccessibility: hasAccessibility,
      login: AppReport.Login(
        status: login, needsAttention: needsAttention, summary: "Login summary.",
        advice: needsAttention ? "Login advice." : nil),
      configurationFile: "~/.config/atelier/config-next.toml", configurationProblems: problems)
  }

  private func diagnosis(_ app: Diagnosis.App, installed: InstalledApp?) -> Diagnosis {
    Diagnosis(installed: installed, app: app)
  }

  @Test func privateReportDistinguishesMissingPermissionFromAnUnobservableOne() throws {
    let stopped = SupportReport(
      diagnosis(.notRunning, installed: matching), permission: .accessibility)
    #expect(stopped.versions.state == "not_running")
    #expect(
      stopped.checks.contains {
        $0.name == "Accessibility" && !$0.ok && $0.detail.contains("Unavailable")
      })
    var live = report(
      hasAccessibility: false, needsAttention: true,
      problems: [.init(location: "theme", message: "unknown")])
    live.spaceOrder = .init(rearrangesByUse: true, summary: "Automatic", advice: "Turn it off.")
    let result = SupportReport(
      diagnosis(.running(live), installed: matching), permission: .accessibility)
    for name in ["Accessibility", "Login Items", "Configuration", "Space order"] {
      #expect(result.checks.contains { $0.name == name && !$0.ok })
    }
    #expect(result.checks.contains { $0.name == "Accessibility" && $0.detail.contains("Missing") })
    #expect(!encoded(result.versions).contains("config-next"))
    let stalled = SupportReport(
      diagnosis(.running(switching(inProgress: false)), installed: matching))
    #expect(stalled.versions.update == "stalled")
    #expect(stalled.checks.contains { $0.name == "Update" && !$0.ok })
    let waiting = SupportReport(diagnosis(.running(switching()), installed: matching))
    #expect(waiting.versions.update == "in_progress")
    #expect(waiting.checks.contains { $0.name == "Running app" && $0.ok })
  }

  @Test func onlyAnExplicitFullGrantPassesOnModernSystems() throws {
    let pane = "System & App Protection Override"
    func check(_ app: Diagnosis.App) throws -> SupportReport.Check {
      let result = SupportReport(
        diagnosis(app, installed: matching), permission: .protectionOverride)
      return try #require(result.checks.first { $0.name == pane })
    }

    let unavailable = try check(.notRunning)
    #expect(!unavailable.ok && unavailable.detail.contains("Unavailable"))
    var live = report()
    let legacy = try check(.running(live))
    #expect(!legacy.ok && legacy.detail.contains("cannot verify"))
    live.permission = .protectionOverride
    let full = try check(.running(live))
    #expect(full.ok && full.detail.contains("Granted"))
    live.hasAccessibility = false
    let missing = try check(.running(live))
    #expect(!missing.ok)
    #expect(missing.detail.contains("Privacy & Security → \(pane)"))
    #expect(missing.detail.contains("all apps"))
    #expect(missing.detail.contains("Desktops"))
  }

  private func switching(
    inProgress: Bool = true, version: String? = Build.version, build: String? = Build.number,
    core: String? = nil
  ) -> AppReport {
    var report = report(build: "older", core: core)
    report.update = AppReport.Update(
      version: version, build: build,
      summary:
        "Atelier restarts as \(Build.description) once the Atelier server's jobs are done: job_1 (os.update).",
      inProgress: inProgress)
    return report
  }

  private func asked(
    app answers: [Result<Reply, SocketError>], marker readings: [RestartMarker.Record?]
  ) -> (Diagnosis.App, RestartMarker.Record?, asks: Int) {
    var (answers, readings, asks) = (answers, readings, 0)
    let (app, marker) = Diagnosis.ask(
      { _ throws(SocketError) in
        asks += 1
        return try (answers.count > 1 ? answers.removeFirst() : answers[0]).get()
      },
      restart: { readings.count > 1 ? readings.removeFirst() : readings[0] }, pause: {})
    return (app, marker, asks)
  }

  @Test func theMarkerIsReadJustBeforeAndAfterTheAppIsAsked() throws {
    let json = String(decoding: try JSONEncoder().encode(report()), as: UTF8.self)
    let running = Result<Reply, SocketError>.success(Reply(ok: true, output: json))
    let quitting = RestartMarker.Record(app: matching, phase: .quitting)
    let opening = RestartMarker.Record(app: matching, phase: .opening)
    // Nothing under way: asked once.
    var (app, marker, asks) = asked(app: [.failure(.notRunning)], marker: [nil])
    #expect(app == .notRunning && marker == nil && asks == 1)
    // The old app gone, its restart not yet saying so: asked again until
    // it does.
    (app, marker, asks) = asked(
      app: [.failure(.notRunning)], marker: [quitting, quitting, quitting, opening])
    #expect(app == .notRunning && marker == opening)
    // A restart that finished between the readings: the new app answers
    // when asked again, not "not running".
    (app, marker, asks) = asked(app: [.failure(.notRunning), running], marker: [opening, nil])
    #expect(app == .running(report()) && marker == nil && asks == 2)
    // One that failed: asked again, and then no excuse.
    (app, marker, asks) = asked(app: [.failure(.notRunning)], marker: [opening, nil])
    #expect(app == .notRunning && marker == nil && asks == 2)
    // An old app that stays gone from its socket, or silent, while its
    // restart waits for it to end: asked for a while, and then a problem.
    (app, marker, asks) = asked(app: [.failure(.badReply)], marker: [quitting])
    #expect(marker == quitting && asks == 21)
    if case .unreachable = app {} else { Issue.record("not unreachable: \(app)") }
  }

  @Test func makeSortsWhatTheSocketSaysIntoTheThreeStates() throws {
    let json = String(decoding: try JSONEncoder().encode(report()), as: UTF8.self)
    let cases: [(Result<Reply, SocketError>, Diagnosis.App)] = [
      (.success(Reply(ok: true, output: json)), .running(report())),
      (.success(Reply(ok: false, output: "No such request.")), .unreachable("No such request.")),
      (.success(Reply(ok: true, output: "not json")), .unreachable("not json")),
      (.failure(.notRunning), .notRunning),
      (.failure(.badReply), .unreachable(SocketError.badReply.description)),
    ]
    for (answer, expected) in cases {
      let actual = Diagnosis.App.ask { _ throws(SocketError) in try answer.get() }
      #expect(actual == expected)
    }
  }

  @Test func theInstalledAppIsTheOneTheCommandCameIn() throws {
    let folder = FileManager.default.temporaryDirectory.appending(
      path: "atelier-doctor-\(UUID().uuidString.prefix(8))")
    let app = folder.appending(path: "Atelier.app")
    let helpers = app.appending(path: "Contents/Helpers")
    try FileManager.default.createDirectory(at: helpers, withIntermediateDirectories: true)
    try PropertyListSerialization.data(
      fromPropertyList: ["CFBundleShortVersionString": "1.2.3", "CFBundleVersion": "45"],
      format: .xml, options: 0
    ).write(to: app.appending(path: "Contents/Info.plist"))
    try Data().write(to: helpers.appending(path: "atelier-mac"))
    defer { try? FileManager.default.removeItem(at: folder) }
    let link = folder.appending(path: "atelier-mac")
    try FileManager.default.createSymbolicLink(
      at: link, withDestinationURL: helpers.appending(path: "atelier-mac"))
    let found = try #require(InstalledApp.find(commandPath: link.path))
    #expect(found.version == "1.2.3")
    #expect(found.build == "45")
    #expect(found.path.hasSuffix("/Atelier.app"))
    #expect(found.isAt(link.deletingLastPathComponent().appending(path: "Atelier.app").path))
    #expect(InstalledApp.read(folder) == nil)
    // The Hammerspoon version's app has the name, the identifier, and the
    // place, and not the command inside: it is not this Atelier.
    try FileManager.default.removeItem(at: helpers.appending(path: "atelier-mac"))
    #expect(InstalledApp.read(app) == nil)
  }

  @Test func appReportWithoutCoreDecodesFromOlderApp() throws {
    let legacy = """
      {
        "version": "0.3.0",
        "build": "100",
        "path": "/Applications/Atelier.app",
        "hasAccessibility": true,
        "login": { "status": "enabled", "needsAttention": false, "summary": "Enabled." },
        "configurationProblems": []
      }
      """
    let decoded = try JSONDecoder().decode(AppReport.self, from: Data(legacy.utf8))
    #expect(decoded.version == "0.3.0")
    #expect(decoded.build == "100")
    #expect(decoded.core == nil)
  }

  @Test func versionsAndChecksDistinguishOldAppsAndRestartPhases() {
    let old = report(build: "old", core: "v1")
    var d = diagnosis(.running(old), installed: matching)
    d.core = "v2"
    let pending = SupportReport(d)
    #expect(pending.versions.update == "pending")
    #expect(pending.versions.installed?.core == "v2")
    #expect(pending.versions.running?.core == "v1")
    #expect(pending.checks.contains { $0.detail.contains("atelier mac restart") && !$0.ok })
    d.app = .notRunning
    d.restart = RestartMarker.Record(app: matching, phase: .quitting)
    #expect(SupportReport(d).checks.contains { $0.name == "Running app" && !$0.ok })
    d.restart = RestartMarker.Record(app: matching, phase: .opening)
    #expect(SupportReport(d).checks.contains { $0.name == "Running app" && $0.ok })
    d.installedAgent = "/test/agent.plist"
    d.installedAgentIsForeign = true
    #expect(SupportReport(d).checks.contains { !$0.ok && $0.detail.contains("Move it aside") })
    d.installedAgentIsForeign = false
    #expect(SupportReport(d).checks.contains { !$0.ok && $0.detail.contains("server install") })
  }
}
