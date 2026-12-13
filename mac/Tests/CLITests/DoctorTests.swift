import Client
import Foundation
import Testing

@testable import CLI

/// What `atelier-mac doctor` makes of what it finds. Nothing here reaches a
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
    Diagnosis(commandPath: "/opt/homebrew/bin/atelier-mac", installed: installed, app: app)
  }

  @Test func privateReportDistinguishesMissingPermissionFromAnUnobservableOne() throws {
    let stopped = SupportReport(diagnosis(.notRunning, installed: matching))
    #expect(stopped.versions.state == "not_running")
    #expect(
      stopped.checks.contains {
        $0.name == "Accessibility" && !$0.ok && $0.detail.contains("Unavailable")
      })
    var live = report(
      hasAccessibility: false, needsAttention: true,
      problems: [.init(location: "theme", message: "unknown")])
    live.spaceOrder = .init(rearrangesByUse: true, summary: "Automatic", advice: "Turn it off.")
    let result = SupportReport(diagnosis(.running(live), installed: matching))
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

  @Test func aHealthyInstallationHasNoProblems() {
    let diagnosis = diagnosis(.running(report()), installed: matching)
    #expect(diagnosis.problems.isEmpty)
    #expect(diagnosis.text.hasSuffix("Everything checks out."))
    #expect(diagnosis.text.contains("Accessibility  granted"))
    #expect(diagnosis.json.contains("\"app\" : \"running\""))
  }

  @Test func anAppThatIsNotInstalledIsToldApartFromOneThatIsNotRunning() {
    let absent = diagnosis(.notRunning, installed: nil)
    #expect(absent.problems.count == 2)
    #expect(absent.problems[0].hasPrefix("No Atelier.app was found"))
    #expect(absent.problems[1].hasPrefix("Atelier is not running"))
    #expect(absent.text.contains("Installed app  none found"))
    let closed = diagnosis(.notRunning, installed: matching)
    #expect(closed.problems.count == 1)
    #expect(closed.problems[0].hasPrefix("Atelier is not running"))
  }

  @Test func aHealthyAppRunningWithNoneInstalledIsNotCalledHealthy() {
    // As when only a build from a source checkout is running.
    let diagnosis = diagnosis(.running(report()), installed: nil)
    #expect(diagnosis.problems.count == 1)
    #expect(diagnosis.problems[0].hasPrefix("No Atelier.app was found"))
    #expect(!diagnosis.text.contains("Everything checks out."))
  }

  @Test(arguments: [Diagnosis.App.notRunning, .unreachable("It did not send a complete reply.")])
  func checksOnlyTheAppCanMakeAreNeverReportedAsPassed(app: Diagnosis.App) {
    let diagnosis = diagnosis(app, installed: matching)
    for check in ["Accessibility", "Open at login", "Space order", "Configuration"] {
      #expect(
        diagnosis.text.contains(
          "\(check.padding(toLength: 15, withPad: " ", startingAt: 0))not checked"))
    }
    #expect(!diagnosis.text.contains("granted"))
    #expect(!diagnosis.text.contains("Everything checks out."))
    #expect(!diagnosis.json.contains("\"running\" :"))
  }

  @Test func anAppThatDoesNotAnswerIsToldApartFromOneThatIsNotRunning() {
    let diagnosis = diagnosis(
      .unreachable("Atelier did not send a complete reply."), installed: matching)
    #expect(diagnosis.text.contains("Running app    not answering"))
    #expect(diagnosis.problems.count == 1)
    #expect(diagnosis.problems[0].contains("did not give a report: Atelier did not send"))
    #expect(diagnosis.json.contains("\"app\" : \"unreachable\""))
  }

  @Test func mismatchedBuildsAreNamedOnBothSides() {
    let stale = diagnosis(.running(report(build: "older")), installed: matching)
    #expect(stale.problems.count == 1)
    #expect(stale.problems[0].hasPrefix("The running app is build \(Build.version) (older)"))
    #expect(stale.problems[0].contains("atelier-mac restart"))
    let other = InstalledApp(path: "/Applications/Atelier.app", version: "9.9.9", build: "1")
    let foreign = diagnosis(.running(report()), installed: other)
    #expect(foreign.problems.count == 1)
    #expect(foreign.problems[0].hasPrefix("The installed app is build 9.9.9 (1)"))
  }

  /// The running app's report of an update it is finishing: restarting as
  /// this command's build, unless `version` and `build` say otherwise.
  private func switching(
    inProgress: Bool = true, version: String? = Build.version, build: String? = Build.number,
    core: String? = nil
  ) -> AppReport {
    var report = report(build: "older", core: core)
    report.update = AppReport.Update(
      version: version, build: build,
      summary:
        "Atelier restarts as \(Build.description) once the Atelier server's ops are done: op_1 (os.update).",
      inProgress: inProgress)
    return report
  }

  @Test func anOlderAppRunningWhileItSwitchesToTheInstalledBuildPasses() {
    let diagnosis = diagnosis(.running(switching()), installed: matching)
    #expect(diagnosis.problems.isEmpty)
    // The mismatch is still there to read.
    #expect(diagnosis.text.contains("Running app    \(Build.version) (older)"))
    #expect(diagnosis.text.contains("Update         in progress: Atelier restarts as"))
    #expect(diagnosis.text.hasSuffix("Everything checks out."))
    #expect(diagnosis.json.contains("\"inProgress\" : true"))
  }

  @Test func aSwitchThatStalledOrIsToAnotherBuildIsAProblem() {
    let overdue = diagnosis(.running(switching(inProgress: false)), installed: matching)
    #expect(overdue.problems.count == 1)
    #expect(overdue.problems[0].hasPrefix("The running app is build \(Build.version) (older)"))
    #expect(overdue.text.contains("Update         stalled: "))
    let elsewhere = diagnosis(
      .running(switching(version: "9.9.9", build: "1")), installed: matching)
    #expect(elsewhere.problems.count == 1)
    // Only the server left to reload does not excuse an older app.
    let serverOnly = diagnosis(
      .running(switching(version: nil, build: nil)), installed: matching)
    #expect(serverOnly.problems.count == 1)
  }

  @Test func theServerOfTheBuildBeforePassesWhileTheAppSwitches() {
    let (check, _) = checked(service: service(), status: status("v0.4.1"))
    let during = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching,
      app: .running(switching(core: "v0.4.1")), server: check, core: core)
    #expect(during.problems.isEmpty)
    #expect(during.text.contains("Server         v0.4.1, not this build's \(core)"))
    // A switch to some other build excuses neither the app nor the server.
    let elsewhere = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching,
      app: .running(switching(version: "9.9.9", build: "1", core: "v0.4.1")), server: check,
      core: core)
    #expect(elsewhere.problems.count == 2)
    #expect(elsewhere.problems[1].hasPrefix("The running Atelier server is v0.4.1"))
    // And while the new app waits to reload it.
    var reloading = report(core: core)
    reloading.update = AppReport.Update(
      version: nil, build: nil, summary: "The Atelier server is reloaded…", inProgress: true)
    let waiting = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching,
      app: .running(reloading), server: check, core: core)
    #expect(waiting.problems.isEmpty)
    reloading.update?.inProgress = false
    let stalled = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching,
      app: .running(reloading), server: check, core: core)
    #expect(stalled.problems.count == 1)
    #expect(stalled.problems[0].contains("atelier-mac restart"))
  }

  @Test(arguments: [
    Diagnosis.App.notRunning, .unreachable("Atelier did not send a complete reply."),
  ])
  func midwayThroughARestartAsThisBuildNeitherAppNorServerIsAProblem(app: Diagnosis.App) {
    // Between the old app ending and the new one answering, with the server
    // still the old build's.
    let (check, _) = checked(service: service(), status: status("v0.4.1"))
    let opening = RestartMarker.Record(app: matching, phase: .opening)
    let restarting = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching, app: app, server: check,
      core: core, restart: opening)
    #expect(restarting.problems.isEmpty)
    #expect(
      restarting.text.contains("; Atelier is restarting as \(Build.description), opening it"))
    #expect(restarting.json.contains("\"restartingAs\" : {"))
    #expect(restarting.json.contains("\"restartPhase\" : \"opening\""))
    // While it waits for the old app to end, an old app that is gone from
    // its socket or does not answer may be hanging on its way out: that is
    // no excuse.
    let waiting = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching, app: app, server: check,
      core: core, restart: RestartMarker.Record(app: matching, phase: .quitting))
    #expect(waiting.problems.count == 2)
    #expect(waiting.text.contains("waiting for the running Atelier to quit"))
    // A restart to another build excuses nothing.
    let other = InstalledApp(path: "/Applications/Atelier.app", version: "9.9.9", build: "1")
    let elsewhere = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching, app: app, server: check,
      core: core, restart: RestartMarker.Record(app: other, phase: .opening))
    #expect(elsewhere.problems.count == 2)
    // And with none under way, the app's absence is a problem again.
    let none = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching, app: app, server: check,
      core: core)
    #expect(none.problems.count == 2)
    #expect(!none.json.contains("restartingAs"))
  }

  @Test func theOldAppStillAnsweringAsARestartWaitsForItIsSaidAsSuch() {
    let (check, _) = checked(service: service(), status: status(core))
    let quitting = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching,
      app: .running(report(build: "older")), server: check, core: core,
      restart: RestartMarker.Record(app: matching, phase: .quitting))
    #expect(quitting.problems.count == 1)
    #expect(
      quitting.problems[0].contains("An atelier-mac restart is under way, waiting for it to quit"))
    let row = "under way, as \(Build.description), waiting for the running Atelier to quit"
    #expect(quitting.text.contains("Restart        \(row)"))
  }

  /// `make`'s reading of the app and the restart's marker, as a script of
  /// what each says in turn; the last repeats.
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

  @Test func theSameBuildRunningFromSomewhereElseIsNotTheInstalledApp() {
    // Builds from a source checkout all call themselves the same thing.
    let elsewhere = AppReport(
      version: Build.version, build: Build.number, path: "/Users/someone/dev/Atelier.app",
      hasAccessibility: true,
      login: AppReport.Login(
        status: "enabled", needsAttention: false, summary: "Login summary.", advice: nil),
      configurationFile: nil, configurationProblems: [])
    let diagnosis = diagnosis(.running(elsewhere), installed: matching)
    #expect(diagnosis.problems.count == 1)
    #expect(
      diagnosis.problems[0].hasPrefix("The running app is at /Users/someone/dev/Atelier.app"))
    #expect(diagnosis.problems[0].contains("atelier-mac restart"))
    #expect(!diagnosis.text.contains("Everything checks out."))
  }

  @Test func aMissingPermissionAndConfigurationProblemsAreEachAProblem() {
    let diagnosis = diagnosis(
      .running(
        report(
          hasAccessibility: false,
          problems: [AppReport.Problem(location: "theme", message: "must be a theme")])),
      installed: matching)
    #expect(diagnosis.problems.count == 2)
    #expect(diagnosis.problems[0].contains("Accessibility permission"))
    #expect(diagnosis.problems[1] == "Configuration: theme: must be a theme")
    #expect(diagnosis.text.contains("Accessibility  missing"))
    #expect(diagnosis.text.contains("Configuration  1 in effect"))
  }

  @Test func aLoginItemAwaitingApprovalIsAProblemAndOneTheUserRemovedIsNot() {
    let waiting = diagnosis(
      .running(report(login: "requiresApproval", needsAttention: true)), installed: matching)
    #expect(waiting.problems == ["Login summary. Login advice."])
    let removed = diagnosis(.running(report(login: "notRegistered")), installed: matching)
    #expect(removed.problems.isEmpty)
    #expect(removed.text.contains("Open at login  Login summary."))
  }

  @Test func spacesRearrangedByMacOSAreAProblemSayingHowToTurnItOff() {
    var rearranged = report()
    rearranged.spaceOrder = AppReport.SpaceOrder(
      rearrangesByUse: true, summary: "Spaces move.", advice: "Turn it off.")
    let diagnosis = diagnosis(.running(rearranged), installed: matching)
    #expect(diagnosis.problems == ["Spaces move. Turn it off."])
    #expect(diagnosis.text.contains("Space order    Spaces move."))
    var kept = report()
    kept.spaceOrder = AppReport.SpaceOrder(
      rearrangesByUse: false, summary: "Spaces stay.", advice: nil)
    let fine = self.diagnosis(.running(kept), installed: matching)
    #expect(fine.problems.isEmpty)
    #expect(fine.text.contains("Space order    Spaces stay."))
  }

  @Test func anAppFromBeforeTheSpaceOrderCheckIsNotAProblemForIt() {
    let diagnosis = diagnosis(.running(report()), installed: matching)
    #expect(diagnosis.problems.isEmpty)
    #expect(diagnosis.text.contains("Space order    not reported by the running app"))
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
      // Never the installed app's own atelier.
      let diagnosis = Diagnosis.make(
        commandPath: "/nowhere/atelier-mac",
        send: { _ throws(SocketError) in try answer.get() },
        run: { _, _ in .failure(ServerCheck.RunError(reason: "not run in tests")) },
        restart: { nil })
      #expect(diagnosis.app == expected)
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
    // As Homebrew links it: a symlink elsewhere to the command inside the app.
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

  // MARK: - The server

  private let core = "v0.4.2-dev.8+afc9184"

  /// `atelier server status --json` for the server the app's agent runs.
  private func service(
    answering: Bool = true,
    tailnet: String =
      #"{"on_tailnet": true, "endpoint": "tailnet://:8443", "listening": true, "addresses": ["100.64.0.2:8443"]}"#
  ) -> String {
    let socket =
      answering
      ? #"{"path": "/s/server.sock", "answering": true}"#
      : #"{"path": "/s/server.sock", "answering": false, "error": "connection refused"}"#
    let fields = #""installed": true, "app_runs_server": true, "state": "running""#
    return #"{\#(fields), "server_socket": \#(socket), "tailnet": \#(tailnet)}"#
  }

  private func status(_ version: String = "v0.4.2-dev.8+afc9184") -> String {
    #"{"atelier_version": "\#(version)", "pid": 4242, "api_revision": 3}"#
  }

  /// What the installed app's atelier answers: `service` to server status,
  /// `status` to status; nil fails.
  private func checked(service: String?, status: String?) -> (ServerCheck, [[String]]) {
    var asked: [[String]] = []
    let check = ServerCheck.make(atelier: "/Applications/Atelier.app/Contents/Helpers/atelier") {
      _, arguments in
      asked.append(arguments)
      guard let answer = arguments.first == "server" ? service : status else {
        return .failure(ServerCheck.RunError(reason: "atelier: it failed"))
      }
      return .success(answer)
    }
    return (check, asked)
  }

  @Test func aServerOfThisBuildOnTheTailnetHasNoProblems() {
    let (check, asked) = checked(service: service(), status: status())
    #expect(
      asked == [
        ["server", "status", "--json"], ["status", "--json", "--timeout", "5s"],
      ])
    #expect(check.problems(core: core).isEmpty)
    #expect(check.serverText(core: core) == "v0.4.2-dev.8+afc9184")
    #expect(check.tailnetText == "listening at 100.64.0.2:8443")
    let (stable, _) = checked(service: service(), status: status("v0.4.1"))
    #expect(stable.problems(core: "v0.4.1").isEmpty)
    #expect(stable.serverText(core: "v0.4.1") == "v0.4.1")
    // A build that does not know what it carries does not compare.
    #expect(checked(service: service(), status: status("v0.2.1")).0.problems(core: "").isEmpty)
  }

  @Test func aServerOfAnotherBuildIsAProblem() {
    // Both stable (vX.Y.Z) and dev (vX.Y.Z-dev.<count>+<sha>) bundled cores
    // reject a running server carrying any other version.
    let mismatches: [(bundled: String, running: [String])] = [
      ("v0.4.1", ["v0.4.0", "v0.4.2-dev.8+afc9184"]),
      (core, ["v0.4.1", "v0.4.2-dev.7+1234567", "v0.4.2-dev.8+deadbee"]),
    ]
    for (bundled, versions) in mismatches {
      for version in versions {
        let (check, _) = checked(service: service(), status: status(version))
        let problems = check.problems(core: bundled)
        #expect(problems.count == 1)
        #expect(problems.first?.hasPrefix("The running Atelier server is \(version),") == true)
        #expect(problems.first?.contains(bundled) == true)
        #expect(problems.first?.contains("atelier-mac restart") == true)
        #expect(check.serverText(core: bundled).hasSuffix("not this build's \(bundled)"))
      }
    }
  }

  @Test func diagnosisReportsAppBuildAndBundledCoreSeparately() {
    let (stableCheck, _) = checked(service: service(), status: status("v0.4.1"))
    let stable = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching,
      app: .running(report(core: "v0.4.1")), server: stableCheck, core: "v0.4.1")
    #expect(stable.problems.isEmpty)
    #expect(stable.text.contains("Command        \(Build.description)"))
    #expect(stable.text.contains("Bundled core   v0.4.1"))
    #expect(stable.text.contains("Server         v0.4.1"))
    #expect(stable.json.contains("\"bundledCore\" : \"v0.4.1\""))
    #expect(stable.json.contains("\"core\" : \"v0.4.1\""))

    let (devMismatchCheck, _) = checked(service: service(), status: status("v0.4.1"))
    let devMismatch = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching,
      app: .running(report(core: core)), server: devMismatchCheck, core: core)
    #expect(devMismatch.problems.count == 1)
    #expect(devMismatch.problems[0].contains("v0.4.1"))
    #expect(devMismatch.problems[0].contains(core))
    #expect(devMismatch.text.contains("Bundled core   \(core)"))
    #expect(devMismatch.text.contains("Server         v0.4.1, not this build's \(core)"))
    #expect(devMismatch.json.contains("\"bundledCore\" : \"\(core)\""))

    let unpackaged = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching,
      app: .running(report()), core: "")
    #expect(unpackaged.text.contains("Bundled core   none in this build"))
    #expect(!unpackaged.json.contains("\"bundledCore\" :"))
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

  @Test func aServerThatIsNotAnsweringIsAProblemAndIsNotAskedMore() {
    let (check, asked) = checked(service: service(answering: false), status: status())
    #expect(asked.count == 1)
    let problems = check.problems(core: core)
    #expect(problems.count == 1)
    #expect(
      problems.first?.contains("not answering at /s/server.sock (connection refused)") == true)
    #expect(problems.first?.contains("atelier server start") == true)
    #expect(check.serverText(core: core) == "not answering")
  }

  @Test func aServerThatAnswersAndCannotBeAskedItsStatusIsAProblem() {
    for answer in [nil, "not json"] {
      let (check, _) = checked(service: service(), status: answer)
      let problems = check.problems(core: core)
      #expect(problems.count == 1)
      #expect(problems.first?.contains("but atelier status could not read it") == true)
      #expect(check.serverText(core: core) == "answering; its status could not be read")
    }
  }

  @Test func aServerNotListeningOnTheTailnetIsAProblemOnlyOnIt() {
    let (missing, _) = checked(
      service: service(
        tailnet:
          #"{"on_tailnet": true, "endpoint": "tailnet://:8443", "listening": false, "problem": "the server doesn't answer"}"#
      ), status: status())
    #expect(missing.problems(core: core).count == 1)
    #expect(
      missing.problems(core: core).first?.hasPrefix(
        "The Atelier server is not listening on your tailnet (the server doesn't answer)") == true)
    #expect(missing.tailnetText == "not listening: the server doesn't answer")
    let (partly, _) = checked(
      service: service(
        tailnet:
          #"{"on_tailnet": true, "endpoint": "tailnet://:8443", "listening": false, "addresses": ["100.64.0.2:8443"], "problem": "address already in use"}"#
      ), status: status())
    #expect(partly.problems(core: core).count == 1)
    #expect(partly.tailnetText == "listening at 100.64.0.2:8443 only: address already in use")
    let (off, _) = checked(
      service: service(
        tailnet:
          #"{"on_tailnet": false, "endpoint": "tailnet://:8443", "listening": false, "problem": "this machine isn't on the tailnet"}"#
      ), status: status())
    #expect(off.problems(core: core).isEmpty)
    #expect(off.tailnetText == "off the tailnet")
    let (unread, _) = checked(
      service: service(
        tailnet:
          #"{"on_tailnet": true, "endpoint": "tailnet://:8443", "listening": true, "addresses": ["100.64.0.2:8443"], "warning": "can't read this machine's tailnet addresses: timeout"}"#
      ), status: status())
    #expect(unread.problems(core: core).isEmpty)
    #expect(
      unread.tailnetText
        == "listening at 100.64.0.2:8443 (can't read this machine's tailnet addresses: timeout)")
  }

  @Test func anAtelierThatCannotDescribeTheServerIsAProblem() {
    let (failed, _) = checked(service: nil, status: nil)
    #expect(
      failed.problems(core: core) == [
        "The installed app's atelier could not describe the Atelier server (atelier: it failed). Run atelier server status to see more."
      ])
    let (unreadable, _) = checked(service: "not json", status: nil)
    #expect(unreadable.failure == "its answer could not be read")
  }

  @Test func theAgentAnEarlierInstallWroteIsOneProblemWhateverTheAppSays() {
    let (check, _) = checked(service: service(), status: status(Build.core))
    let agent = "/Users/me/Library/LaunchAgents/dev.atelier.server.plist"
    for (status, summary) in [
      ("notRegistered", "Atelier does not run the Atelier server."),
      ("blockedByInstalledAgent", "An agent from an earlier atelier server install holds it."),
    ] {
      var appReport = report()
      appReport.server = AppReport.ServerAgent(
        status: status, needsAttention: true, summary: summary,
        advice: "Run atelier-mac restart, which asks macOS for it again.")
      let diagnosis = Diagnosis(
        commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching,
        app: .running(appReport), server: check, installedAgent: agent)
      #expect(diagnosis.problems.count == 1)
      #expect(diagnosis.problems.first?.contains("Run atelier server install") == true)
      #expect(diagnosis.problems.first?.contains("atelier-mac restart") == true)
    }
    // One install did not write is for moving aside by hand.
    let foreign = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching, app: .running(report()),
      server: check, installedAgent: agent, installedAgentIsForeign: true)
    #expect(foreign.problems.count == 1)
    #expect(foreign.problems.first?.contains("Move it aside yourself") == true)
  }

  @Test func theAgentAnEarlierInstallWroteIsOneProblem() {
    let (check, _) = checked(service: service(), status: status(Build.core))
    var appReport = report()
    appReport.server = AppReport.ServerAgent(
      status: "enabled", needsAttention: false, summary: "Server summary.", advice: nil)
    let agent = "/Users/me/Library/LaunchAgents/dev.atelier.server.plist"
    let diagnosis = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching, app: .running(appReport),
      server: check, installedAgent: agent)
    #expect(
      diagnosis.problems == [
        "\(agent), from an earlier atelier server install, keeps Atelier from running the Atelier server. Run atelier server install, which removes it, then atelier-mac restart."
      ])
    #expect(diagnosis.text.contains("Server agent   Server summary."))
    #expect(diagnosis.json.contains("\"server\" :"))
    // Without the app's server, it is not looked at.
    let alone = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: matching, app: .running(report()),
      installedAgent: agent)
    #expect(alone.problems.isEmpty)
    #expect(alone.text.contains("Server         not checked; the installed app carries no server"))
  }

  @Test func onlyAnAppWithAtelierInsideIsAskedAboutTheServer() throws {
    let folder = FileManager.default.temporaryDirectory.appending(
      path: "atelier-doctor-\(UUID().uuidString.prefix(8))")
    let app = folder.appending(path: "Atelier.app")
    let atelier = app.appending(path: BundledServer.program)
    let installed = InstalledApp(path: app.path, version: "0.3.0", build: "42")
    var asked: [String] = []
    let run: ServerCheck.Run = { program, _ in
      asked.append(program)
      return .failure(ServerCheck.RunError(reason: "no"))
    }
    #expect(ServerCheck.make(app: installed, run: run) == nil)
    try FileManager.default.createDirectory(
      at: atelier.deletingLastPathComponent(), withIntermediateDirectories: true)
    try Data().write(to: atelier)
    try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: atelier.path)
    #expect(ServerCheck.make(app: installed, run: run) != nil)
    #expect(asked == [atelier.path])
  }

  @Test func theServerIsCheckedWithoutTheShellsServerSelection() {
    let inherited = [
      "ATELIER_SERVER": "mini", "ATELIER_HOST": "studio",
      "PATH": "/usr/bin:/bin", "HOME": "/Users/someone",
    ]
    #expect(
      ServerCheck.environment(from: inherited) == [
        "PATH": "/usr/bin:/bin", "HOME": "/Users/someone",
      ])
  }

  @Test func anEnvironmentWithoutServerSelectionIsKeptAsItIs() {
    let inherited = ["PATH": "/usr/bin:/bin", "HOME": "/Users/someone", "TERM": "xterm"]
    #expect(ServerCheck.environment(from: inherited) == inherited)
  }
}
