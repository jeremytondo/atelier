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
    build: String = Build.number, hasAccessibility: Bool = true, login: String = "enabled",
    needsAttention: Bool = false, problems: [AppReport.Problem] = []
  ) -> AppReport {
    AppReport(
      version: Build.version, build: build, path: "/Applications/Atelier.app",
      hasAccessibility: hasAccessibility,
      login: AppReport.Login(
        status: login, needsAttention: needsAttention, summary: "Login summary.",
        advice: needsAttention ? "Login advice." : nil),
      configurationFile: "~/.config/atelier/config-next.toml", configurationProblems: problems)
  }

  private func diagnosis(_ app: Diagnosis.App, installed: InstalledApp?) -> Diagnosis {
    Diagnosis(commandPath: "/opt/homebrew/bin/atelier-mac", installed: installed, app: app)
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
    for check in ["Accessibility", "Open at login", "Configuration"] {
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
      let diagnosis = Diagnosis.make(commandPath: "/nowhere/atelier-mac") { _ throws(SocketError) in
        try answer.get()
      }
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

  private let carrying = InstalledApp(
    path: "/Applications/Atelier.app", version: "0.3.0", build: "42")

  /// `atelier server status --json` for a server the app's agent runs.
  private func service(
    conflict: String? = nil, pid: Int? = 4242, answering: Bool = true,
    serve: String = #"{"https_port": "8443", "target": "unix:/s/serve.sock", "configured": true}"#
  ) -> String {
    let agent = "/Applications/Atelier.app/Contents/Library/LaunchAgents/dev.atelier.server.plist"
    var fields = [
      #""platform": "darwin", "installed": true, "state": "running", "app_agent": "\#(agent)""#,
      #""loaded_from": "\#(agent)", "unit_path": "\#(agent)""#,
      answering
        ? #""server_socket": {"path": "/s/server.sock", "answering": true}"#
        : #""server_socket": {"path": "/s/server.sock", "answering": false, "error": "connection refused"}"#,
      #""tailscale_serve": \#(serve)"#,
    ]
    if let conflict { fields.append(#""conflict": "\#(conflict)""#) }
    if let pid { fields.append(#""pid": \#(pid)"#) }
    return "{" + fields.joined(separator: ", ") + "}"
  }

  private func status(_ version: String = "v0.3.0-dev.42", pid: Int = 4242) -> String {
    #"{"atelier_version": "\#(version)", "pid": \#(pid), "api_revision": 3}"#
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

  @Test func aServerOfTheInstalledBuildOnTheTailnetHasNoProblems() {
    let (check, asked) = checked(service: service(), status: status())
    #expect(
      asked == [
        ["server", "status", "--json"], ["status", "--json", "--timeout", "5s", "-H", "local"],
      ])
    #expect(check.problems(for: carrying).isEmpty)
    #expect(check.serverText(for: carrying) == "v0.3.0-dev.42 (pid 4242)")
    #expect(check.serveText == "https :8443 -> unix:/s/serve.sock")
    // A stable app goes with a server named by its version alone.
    let (stable, _) = checked(service: service(), status: status("v0.3.0"))
    #expect(stable.problems(for: carrying).isEmpty)
  }

  @Test func aServerOfAnotherBuildIsAProblem() {
    let (check, _) = checked(service: service(), status: status("v0.2.1"))
    let problems = check.problems(for: carrying)
    #expect(problems.count == 1)
    #expect(
      problems[0].hasPrefix(
        "The running Atelier server is v0.2.1 and the installed app is 0.3.0 (42)."))
    #expect(problems[0].contains("atelier-mac restart"))
    #expect(check.serverText(for: carrying).hasSuffix("not the installed app's build"))
  }

  @Test func aServerThatIsNotAnsweringIsAProblemAndIsNotAskedMore() {
    let (check, asked) = checked(service: service(pid: nil, answering: false), status: status())
    #expect(asked.count == 1)
    let problems = check.problems(for: carrying)
    #expect(problems.count == 1)
    #expect(problems[0].contains("not answering at /s/server.sock (connection refused)"))
    #expect(check.serverText(for: carrying) == "not answering")
  }

  @Test func aCompetingAgentAndAServerLaunchdDoesNotRunAreProblems() {
    let (conflict, _) = checked(
      service: service(conflict: "~/Library/LaunchAgents/dev.atelier.server.plist is also labeled"),
      status: status())
    #expect(conflict.problems(for: carrying) == [
      "Two LaunchAgents can run the Atelier server: ~/Library/LaunchAgents/dev.atelier.server.plist is also labeled."
    ])
    let (byHand, _) = checked(service: service(pid: 4242), status: status(pid: 99))
    #expect(byHand.problems(for: carrying).count == 1)
    #expect(
      byHand.problems(for: carrying)[0].contains(
        "(pid 99) is not the one launchd runs (pid 4242)"))
    let (noLaunchd, _) = checked(service: service(pid: nil), status: status(pid: 99))
    #expect(noLaunchd.problems(for: carrying)[0].contains("is not one launchd runs"))
  }

  @Test func aServerOffTheTailnetIsAProblemOnlyWithTailscale() {
    let (missing, _) = checked(
      service: service(serve: #"{"https_port": "8443", "configured": false}"#), status: status())
    #expect(missing.problems(for: carrying).count == 1)
    #expect(missing.problems(for: carrying)[0].contains("Run atelier server install once"))
    #expect(missing.serveText == "not serving :8443")
    let (taken, _) = checked(
      service: service(
        serve: #"{"https_port": "8443", "target": "http://127.0.0.1:9", "configured": false}"#),
      status: status())
    #expect(taken.problems(for: carrying)[0].contains("points at http://127.0.0.1:9"))
    let (none, _) = checked(
      service: service(
        serve: #"{"https_port": "8443", "configured": false, "error": "tailscale: not found"}"#),
      status: status())
    #expect(none.problems(for: carrying).isEmpty)
    #expect(none.serveText == "unknown: tailscale: not found")
  }

  @Test func anAtelierThatCannotDescribeTheServerIsAProblem() {
    let (failed, _) = checked(service: nil, status: nil)
    #expect(failed.problems(for: carrying) == [
      "The installed app's atelier could not describe the Atelier server (atelier: it failed). Run atelier server status to see more."
    ])
    let (unreadable, _) = checked(service: "not json", status: nil)
    #expect(unreadable.failure == "its answer could not be read")
  }

  @Test func theAppAndTheCheckFromOutsideNeverSayTheSameThingTwice() {
    let (check, _) = checked(
      service: service(conflict: "the agent install wrote competes"), status: status())
    var appReport = report()
    appReport.server = AppReport.ServerAgent(
      status: "conflict", needsAttention: true, summary: "Conflict summary.", advice: nil)
    let installed = InstalledApp(
      path: "/Applications/Atelier.app", version: Build.version, build: Build.number)
    let diagnosis = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: installed, app: .running(appReport),
      server: check)
    #expect(diagnosis.problems.filter { $0.contains("Conflict summary.") }.isEmpty)
    #expect(diagnosis.problems.contains { $0.hasPrefix("Two LaunchAgents") })
    #expect(diagnosis.text.contains("Server agent   Conflict summary."))
    #expect(diagnosis.json.contains("\"server\" :"))
    // Without the check from outside, the app's word is all there is.
    let alone = Diagnosis(
      commandPath: "/opt/homebrew/bin/atelier-mac", installed: installed, app: .running(appReport))
    #expect(alone.problems == ["Conflict summary."])
    #expect(alone.text.contains("Server         not checked; the installed app carries no server"))
  }

  @Test func onlyAnAppThatCarriesTheServerIsAskedAboutIt() throws {
    let folder = FileManager.default.temporaryDirectory.appending(
      path: "atelier-doctor-\(UUID().uuidString.prefix(8))")
    let app = folder.appending(path: "Atelier.app")
    let atelier = app.appending(path: "Contents/Helpers/atelier")
    try FileManager.default.createDirectory(
      at: atelier.deletingLastPathComponent(), withIntermediateDirectories: true)
    try Data().write(to: atelier)
    try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: atelier.path)
    let installed = InstalledApp(path: app.path, version: "0.3.0", build: "42")
    var asked: [String] = []
    let run: ServerCheck.Run = { program, _ in
      asked.append(program)
      return .failure(ServerCheck.RunError(reason: "no"))
    }
    #expect(ServerCheck.make(app: installed, run: run) == nil)
    let agent = app.appending(path: "Contents/Library/LaunchAgents/dev.atelier.server.plist")
    try FileManager.default.createDirectory(
      at: agent.deletingLastPathComponent(), withIntermediateDirectories: true)
    try Data().write(to: agent)
    #expect(ServerCheck.make(app: installed, run: run) != nil)
    #expect(asked == [atelier.path])
  }
}
