import ArgumentParser
import Client
import Foundation

/// An Atelier.app on disk, as far as the command can tell from outside.
struct InstalledApp: Equatable, Codable {
  var path: String
  var version: String
  var build: String

  var description: String { "\(version) (\(build))" }

  /// The app this command came in, which is where Homebrew links it from, or
  /// else the one in an Applications folder. Nil when there is none.
  static func find(commandPath: String = Diagnosis.commandPath) -> InstalledApp? {
    let command = URL(filePath: commandPath).resolvingSymlinksInPath()
    // Atelier.app/Contents/Helpers/atelier-mac
    let enclosing = command.deletingLastPathComponent().deletingLastPathComponent()
      .deletingLastPathComponent()
    let candidates =
      (enclosing.pathExtension == "app" ? [enclosing] : [])
      + FileManager.default.urls(
        for: .applicationDirectory, in: [.localDomainMask, .userDomainMask]
      ).map { $0.appending(path: "Atelier.app") }
    return candidates.lazy.compactMap(read).first
  }

  /// Nil for anything that is not this Atelier. The command inside is what
  /// tells it from the app of the Hammerspoon version, which has the same
  /// name, the same identifier, and the same place in Applications.
  static func read(_ app: URL) -> InstalledApp? {
    guard
      FileManager.default.fileExists(
        atPath: app.appending(path: "Contents/Helpers/atelier-mac").path),
      let data = try? Data(contentsOf: app.appending(path: "Contents/Info.plist")),
      let plist = try? PropertyListSerialization.propertyList(from: data, format: nil)
        as? [String: Any],
      let version = plist["CFBundleShortVersionString"] as? String,
      let build = plist["CFBundleVersion"] as? String
    else { return nil }
    return InstalledApp(path: app.path, version: version, build: build)
  }

  /// True when `path` is this app, however either is reached.
  func isAt(_ path: String) -> Bool {
    URL(filePath: self.path).resolvingSymlinksInPath().path
      == URL(filePath: path).resolvingSymlinksInPath().path
  }
}

/// The Atelier server on this Mac, as the installed app's own `atelier`
/// describes it from outside: `atelier server status --json`, and, when the
/// server answers, `atelier status --json`. Both only look. This is what the
/// running app cannot say of itself: whether the server answers, which
/// build it is, and whether it listens on the tailnet.
struct ServerCheck: Equatable, Codable {
  /// What doctor reads of `atelier server status --json`.
  struct Service: Equatable, Codable {
    struct Socket: Equatable, Codable {
      var path: String
      var answering: Bool
      var error: String?
    }

    /// Where the server listens on the tailnet, as it says itself: plain
    /// HTTP on :8443 at each of this Mac's tailnet addresses.
    struct Tailnet: Equatable, Codable {
      /// True when Tailscale is running and logged in here.
      var onTailnet: Bool
      var endpoint: String
      /// True when the server listens at every tailnet address this Mac has.
      var listening: Bool
      /// Where it listens, as host:port.
      var addresses: [String]?
      /// Why it is not listening at every tailnet address, or why that
      /// cannot be told.
      var problem: String?
      /// Why the server cannot read this Mac's tailnet addresses now, while
      /// it stays listening where it was. It is not a problem.
      var warning: String?
    }

    var serverSocket: Socket
    var tailnet: Tailnet
  }

  /// What doctor reads of `atelier status --json`, the server's own word.
  struct ServerStatus: Equatable, Codable {
    var atelierVersion: String
  }

  struct RunError: Error, Equatable {
    var reason: String
  }

  /// Runs a program and gives what it printed, or why that failed.
  typealias Run = (_ program: String, _ arguments: [String]) -> Result<String, RunError>

  var service: Service?
  /// Why the service could not be described, when it could not.
  var failure: String?
  /// Nil when no server answered, or it could not be asked.
  var serverStatus: ServerStatus?
  /// Why the server that answers could not be asked its status, when it
  /// could not.
  var statusFailure: String?

  /// Nil when `app` has no bundled `atelier` binary (for example, releases
  /// built before the app bundled the server).
  static func make(app: InstalledApp, run: Run) -> ServerCheck? {
    let atelier = URL(filePath: app.path).appending(path: BundledServer.program).path
    guard FileManager.default.isExecutableFile(atPath: atelier) else { return nil }
    return make(atelier: atelier, run: run)
  }

  static func make(atelier: String, run: Run) -> ServerCheck {
    let decoder = JSONDecoder()
    decoder.keyDecodingStrategy = .convertFromSnakeCase
    var check = ServerCheck()
    switch run(atelier, ["server", "status", "--json"]) {
    case .success(let output):
      check.service = try? decoder.decode(Service.self, from: Data(output.utf8))
      if check.service == nil { check.failure = "its answer could not be read" }
    case .failure(let error):
      check.failure = error.reason
    }
    guard check.service?.serverSocket.answering == true else { return check }
    // This Mac's own server, whatever ATELIER_HOST the shell has.
    switch run(atelier, ["status", "--json", "--timeout", "5s", "-H", "local"]) {
    case .success(let output):
      check.serverStatus = try? decoder.decode(ServerStatus.self, from: Data(output.utf8))
      if check.serverStatus == nil { check.statusFailure = "its answer could not be read" }
    case .failure(let error):
      check.statusFailure = error.reason
    }
    return check
  }

  /// How many seconds `live` lets a program run: a hung tailscaled must not
  /// hang doctor.
  static let timeout = 15

  /// The environment `live` runs a program with: `inherited`, less
  /// ATELIER_HOST.
  static func environment(from inherited: [String: String]) -> [String: String] {
    // Doctor checks this Mac's own server: an ATELIER_HOST the shell exports
    // would make atelier's local-only commands, such as server status, refuse.
    var environment = inherited
    environment["ATELIER_HOST"] = nil
    return environment
  }

  /// Runs `program` for real. Its own error output, when it fails, is why.
  static func live(_ program: String, _ arguments: [String]) -> Result<String, RunError> {
    let process = Process()
    process.executableURL = URL(filePath: program)
    process.arguments = arguments
    process.environment = environment(from: ProcessInfo.processInfo.environment)
    let output = Pipe()
    let errors = Pipe()
    process.standardOutput = output
    process.standardError = errors
    process.standardInput = FileHandle.nullDevice
    let exited = DispatchSemaphore(value: 0)
    process.terminationHandler = { _ in exited.signal() }
    do {
      try process.run()
    } catch {
      return .failure(RunError(reason: error.localizedDescription))
    }
    // Both at once, so neither pipe can fill and stall the program.
    let printed = Drain(output.fileHandleForReading)
    let complaint = Drain(errors.fileHandleForReading)
    guard exited.wait(timeout: .now() + .seconds(timeout)) == .success else {
      process.terminate()
      return .failure(RunError(reason: "it did not finish within \(timeout) seconds"))
    }
    guard process.terminationStatus == 0 else {
      let text = complaint.text.trimmingCharacters(in: .whitespacesAndNewlines)
      return .failure(
        RunError(
          reason: text.isEmpty ? "it exited with status \(process.terminationStatus)" : text))
    }
    return .success(printed.text)
  }

  /// What is wrong, each with what to do about it, when the server should be
  /// `core`, as `Build.core` names it; empty for a build that does not know.
  /// While `switching`, the app is on its way to running that server, so
  /// another is not a problem.
  func problems(core: String = Build.core, switching: Bool = false) -> [String] {
    guard let service else {
      return [
        "The installed app's atelier could not describe the Atelier server (\(failure ?? "no answer")). Run atelier server status to see more."
      ]
    }
    var problems: [String] = []
    if !service.serverSocket.answering {
      let why = service.serverSocket.error.map { " (\($0))" } ?? ""
      problems.append(
        "The Atelier server is not answering at \(service.serverSocket.path)\(why). Run atelier server start, and check that Atelier is allowed under Login Items & Extensions in System Settings; atelier server logs shows why it stopped."
      )
    } else if let statusFailure {
      problems.append(
        "The Atelier server answers at \(service.serverSocket.path), but atelier status could not read it (\(statusFailure)). Run atelier server logs to see why."
      )
    }
    if let running = serverStatus, !core.isEmpty, running.atelierVersion != core, !switching {
      problems.append(
        "The running Atelier server is \(running.atelierVersion), and this build of Atelier carries \(core). Run atelier-mac restart, which reloads it; give it a few seconds before checking again."
      )
    }
    // Off the tailnet there is nothing to listen on, which is not a problem;
    // and a server that does not answer has been reported already.
    let tailnet = service.tailnet
    if service.serverSocket.answering, tailnet.onTailnet, !tailnet.listening {
      let why = tailnet.problem.map { " (\($0))" } ?? ""
      problems.append(
        "The Atelier server is not listening on your tailnet\(why), so your other machines cannot reach it. Run atelier-mac restart, which reloads it; it binds once Tailscale is up."
      )
    }
    return problems
  }

  /// The server row of the report.
  func serverText(core: String = Build.core) -> String {
    guard let service else { return "unknown: \(failure ?? "no answer")" }
    guard service.serverSocket.answering else { return "not answering" }
    guard let running = serverStatus else { return "answering; its status could not be read" }
    let other = core.isEmpty || running.atelierVersion == core ? "" : ", not this build's \(core)"
    return running.atelierVersion + other
  }

  /// The Tailnet row of the report.
  var tailnetText: String {
    guard let tailnet = service?.tailnet else { return "not checked" }
    let warning = tailnet.warning.map { " (\($0))" } ?? ""
    return tailnetState(tailnet) + warning
  }

  private func tailnetState(_ tailnet: Service.Tailnet) -> String {
    let addresses = (tailnet.addresses ?? []).joined(separator: ", ")
    if tailnet.listening { return "listening at \(addresses)" }
    if !tailnet.onTailnet { return "off the tailnet" }
    let why = tailnet.problem.map { ": \($0)" } ?? ""
    if !addresses.isEmpty { return "listening at \(addresses) only\(why)" }
    return "not listening\(why)"
  }
}

/// Reads a pipe to its end on a queue of its own.
private final class Drain: @unchecked Sendable {
  private var data = Data()
  private let done = DispatchGroup()

  init(_ handle: FileHandle) {
    done.enter()
    DispatchQueue.global().async {
      self.data = handle.readDataToEndOfFile()
      self.done.leave()
    }
  }

  /// Waits for the end, which comes once the program has exited.
  var text: String {
    done.wait()
    return String(decoding: data, as: UTF8.self)
  }
}

/// Everything `atelier-mac doctor` found, and what it makes of it. It only looks:
/// nothing here repairs anything, launches anything, or changes anything.
struct Diagnosis: Equatable {
  enum App: Equatable {
    case running(AppReport)
    case notRunning
    /// Something is there and did not give a report; why, as far as is known.
    case unreachable(String)

    /// Asks whatever is at the socket for its report. `restart` asks the same
    /// way to tell when the app has gone and when it is back.
    static func ask(_ send: (Request) throws(SocketError) -> Reply) -> App {
      do {
        let reply = try send(Request(name: "doctor", json: true))
        guard reply.ok,
          let report = try? JSONDecoder().decode(AppReport.self, from: Data(reply.output.utf8))
        else { return .unreachable(reply.output) }
        return .running(report)
      } catch .notRunning {
        return .notRunning
      } catch {
        return .unreachable(error.description)
      }
    }
  }

  var commandPath: String
  var installed: InstalledApp?
  var app: App
  /// Nil when there is no installed app, or it carries no server.
  var server: ServerCheck? = nil
  /// The plist in ~/Library/LaunchAgents with the label of the app's agent,
  /// as `atelier server install` writes on a Mac without the app, when it is
  /// there. The app registers nothing while it is.
  var installedAgent: String? = nil
  /// True when `installedAgent` is not one `atelier server install` wrote,
  /// which install leaves alone.
  var installedAgentIsForeign = false
  /// The bundled Atelier Core version this build carries, as `Build.core`
  /// names it; empty for a build that carries none.
  var core: String = Build.core
  /// The `atelier-mac restart` under way, as its marker says: the app it
  /// opens, and how far it has got. Nil when none is under way.
  var restart: RestartMarker.Record? = nil

  /// Where this command really is. Not its first argument, which is only the
  /// name it was run by when the shell found it on the PATH.
  static var commandPath: String {
    Bundle.main.executableURL?.path ?? CommandLine.arguments[0]
  }

  /// Asks the running app, asks the installed app's `atelier` about the
  /// server with `run`, and reads the rest from disk.
  static func make(
    commandPath: String = Diagnosis.commandPath,
    send: (Request) throws(SocketError) -> Reply = { request throws(SocketError) in
      try request.send()
    },
    run: ServerCheck.Run = ServerCheck.live,
    restart: () -> RestartMarker.Record? = { RestartMarker.underWay() },
    pause: () -> Void = { usleep(50_000) }
  ) -> Diagnosis {
    // Before the server is asked, which is slow: a restart may move on in
    // between, and what the app and the marker say must be of one moment.
    let (app, underWay) = ask(send, restart: restart, pause: pause)
    let installed = InstalledApp.find(commandPath: commandPath)
    let agent = FileManager.default.homeDirectoryForCurrentUser
      .appending(path: "Library/LaunchAgents/\(BundledServer.label).plist")
    // What `atelier server install` writes into each plist, to know it again.
    let contents = try? String(contentsOf: agent, encoding: .utf8)
    let foreign = contents.map { !$0.contains("Installed by `atelier server install`") } ?? false
    return Diagnosis(
      commandPath: commandPath, installed: installed, app: app,
      server: installed.flatMap { ServerCheck.make(app: $0, run: run) },
      installedAgent: FileManager.default.fileExists(atPath: agent.path) ? agent.path : nil,
      installedAgentIsForeign: foreign, restart: underWay)
  }

  /// Asks the app, with the restart's marker read just before and just
  /// after. With no app to ask while a restart was under way, it asks again
  /// shortly, for up to a second and 20 times: the restart may have moved
  /// on meanwhile, as when the old app has just ended and its restart has
  /// not yet said so, or the new one has come up. An app that is there and
  /// answers is taken with the marker as it was after.
  static func ask(
    _ send: (Request) throws(SocketError) -> Reply, restart: () -> RestartMarker.Record?,
    pause: () -> Void
  ) -> (App, RestartMarker.Record?) {
    // By the clock too: an app that does not answer takes the socket's
    // whole timeout each time.
    let deadline = ContinuousClock.now + .seconds(1)
    var before = restart()
    var app = App.ask(send)
    var after = restart()
    for _ in 0..<20 where ContinuousClock.now < deadline {
      if case .running = app { break }
      // Neither app is there to ask: no problem only while one is opened.
      if after?.phase == .opening { break }
      // No restart under way, before or after: the app is simply not there.
      if before == nil && after == nil { break }
      pause()
      before = after
      app = App.ask(send)
      after = restart()
    }
    return (app, after)
  }

  /// What is wrong, each with what to do about it. Empty when all is well.
  var problems: [String] {
    var problems: [String] = []
    if installed == nil {
      problems.append(
        "No Atelier.app was found in an Applications folder. Install it with Homebrew.")
    }
    if let installed, installed.version != Build.version || installed.build != Build.number {
      problems.append(
        "The installed app is build \(installed.description) and this command is \(Build.description). Reinstall Atelier so the two match, and check which atelier-mac your shell finds."
      )
    }
    switch app {
    case .notRunning where isRestartingAsThisBuild, .unreachable where isRestartingAsThisBuild:
      // Between the old app and the new: neither is there to ask.
      break
    case .notRunning:
      problems.append(
        "Atelier is not running, so its checks could not be made. Open Atelier, then run atelier-mac doctor again."
      )
    case .unreachable(let reason):
      problems.append(
        "Atelier seems to be running but did not give a report: \(reason) Quit and reopen Atelier, then run atelier-mac doctor again."
      )
    case .running(let report):
      if report.version != Build.version || report.build != Build.number, !isSwitchingToThisBuild {
        problems.append(
          isRestarting(as: .quitting)
            ? "The running app is build \(report.version) (\(report.build)) and this command is \(Build.description). An atelier-mac restart is under way, waiting for it to quit; run atelier-mac doctor again shortly."
            : "The running app is build \(report.version) (\(report.build)) and this command is \(Build.description). Run atelier-mac restart to run the installed build."
        )
      }
      // The same build from somewhere else is still not the installed app, as
      // with a build run from a source checkout.
      if let installed, !installed.isAt(report.path) {
        problems.append(
          "The running app is at \(report.path), not the installed \(installed.path). Run atelier-mac restart to run the installed one."
        )
      }
      if !report.hasAccessibility {
        problems.append(
          "Atelier does not have the Accessibility permission. Open Setup from Atelier's menu-bar item and switch Atelier on in Accessibility settings."
        )
      }
      if report.login.needsAttention {
        problems.append(
          [report.login.summary, report.login.advice].compactMap(\.self).joined(separator: " "))
      }
      if let order = report.spaceOrder, order.rearrangesByUse {
        problems.append([order.summary, order.advice].compactMap(\.self).joined(separator: " "))
      }
      // The installed plist, below, is the whole story when it is there.
      if let agent = report.server, agent.needsAttention,
        server == nil || installedAgent == nil
      {
        problems.append([agent.summary, agent.advice].compactMap(\.self).joined(separator: " "))
      }
      problems += report.configurationProblems.map {
        "Configuration: \($0.location): \($0.message)"
      }
    }
    if let server {
      if let installedAgent {
        problems.append(
          installedAgentIsForeign
            ? "\(installedAgent) has the Atelier server's label, so Atelier does not run its own, and atelier server install did not write it, so it leaves it alone. Move it aside yourself, then run atelier-mac restart."
            : "\(installedAgent), from an earlier atelier server install, keeps Atelier from running the Atelier server. Run atelier server install, which removes it, then atelier-mac restart."
        )
      }
      problems += server.problems(core: core, switching: isSwitchingToThisBuild)
    }
    return problems
  }

  /// The running app's word that it is finishing an update by itself, to
  /// this command's build, and has not waited past its limit: builds that
  /// differ meanwhile are expected, and pass. The target is the update's
  /// version and build, or, when it names none because only the server is
  /// left to reload, the running app's own.
  var isSwitchingToThisBuild: Bool {
    if isRestartingAsThisBuild { return true }
    guard case .running(let report) = app, let update = report.update, update.inProgress else {
      return false
    }
    let target = (update.version ?? report.version, update.build ?? report.build)
    return target == (Build.version, Build.number)
  }

  /// An `atelier-mac restart` is under way, to this command's build, and
  /// has seen the old app end: it is opening this build, and for a moment
  /// there is no app, which is no problem. Not while it waits for the old
  /// app to end, which may hang, and is checked as it is.
  var isRestartingAsThisBuild: Bool { isRestarting(as: .opening) }

  /// An `atelier-mac restart` to this command's build is under way, at `phase`.
  private func isRestarting(as phase: RestartMarker.Phase) -> Bool {
    guard let restart, restart.phase == phase else { return false }
    return (restart.app.version, restart.app.build) == (Build.version, Build.number)
  }

  var text: String {
    let unavailable = "not checked; only the running app can say"
    var rows: [(String, String)] = [
      ("Command", "\(Build.description)  \(commandPath)"),
      ("Installed app", installed.map { "\($0.description)  \($0.path)" } ?? "none found"),
    ]
    switch app {
    case .running(let report):
      rows += [
        ("Running app", "\(report.version) (\(report.build))  \(report.path)")
      ]
      if let update = report.update {
        rows.append(
          ("Update", (update.inProgress ? "in progress: " : "stalled: ") + update.summary))
      }
      if let restart {
        rows.append(("Restart", "under way, as \(restart.app.description), \(restart.phase.text)"))
      }
      rows += [
        ("Accessibility", report.hasAccessibility ? "granted" : "missing"),
        ("Open at login", report.login.summary),
        ("Space order", report.spaceOrder?.summary ?? "not reported by the running app"),
        ("Server agent", report.server?.summary ?? "none in this build"),
        (
          "Configuration",
          (report.configurationProblems.isEmpty
            ? "no problems" : "\(report.configurationProblems.count) in effect")
            + (report.configurationFile.map { "  \($0)" } ?? "")
        ),
      ]
    case .notRunning, .unreachable:
      let now = app == .notRunning ? "not running" : "not answering"
      rows += [
        (
          "Running app",
          restart.map {
            "\(now); Atelier is restarting as \($0.app.description), \($0.phase.text)"
          } ?? now
        ),
        ("Accessibility", unavailable), ("Open at login", unavailable),
        ("Space order", unavailable), ("Server agent", unavailable),
        ("Configuration", unavailable),
      ]
    }
    rows.append(("Bundled core", core.isEmpty ? "none in this build" : core))
    switch (installed, server) {
    case (_?, let server?):
      rows += [("Server", server.serverText(core: core)), ("Tailnet", server.tailnetText)]
    case (nil, _):
      rows += [("Server", "not checked; no installed app"), ("Tailnet", "not checked")]
    case (_?, nil):
      rows += [
        ("Server", "not checked; the installed app carries no server"),
        ("Tailnet", "not checked"),
      ]
    }
    let lines = rows.map { "\($0.0.padding(toLength: 15, withPad: " ", startingAt: 0))\($0.1)" }
    let verdict =
      problems.isEmpty
      ? ["", "Everything checks out."] : ["", "Problems:"] + problems.map { "  - \($0)" }
    return (lines + verdict).joined(separator: "\n")
  }

  var json: String {
    struct Payload: Encodable {
      struct Command: Encodable {
        var version: String
        var build: String
        var path: String
      }
      var command: Command
      /// The bundled Atelier Core version this build carries, when present.
      var bundledCore: String?
      var installed: InstalledApp?
      /// running, notRunning, or unreachable.
      var app: String
      /// The app an `atelier-mac restart` under way is opening, when one is,
      /// and how far it has got: quitting the running app, or opening.
      var restartingAs: InstalledApp?
      var restartPhase: String?
      /// Present only when the app is running; the rest could not be checked.
      var running: AppReport?
      /// Present only when the installed app carries the server.
      var server: ServerCheck?
      var problems: [String]
    }
    let (state, report): (String, AppReport?) =
      switch app {
      case .running(let report): ("running", report)
      case .notRunning: ("notRunning", nil)
      case .unreachable: ("unreachable", nil)
      }
    return encoded(
      Payload(
        command: Payload.Command(version: Build.version, build: Build.number, path: commandPath),
        bundledCore: core.isEmpty ? nil : core,
        installed: installed, app: state, restartingAs: restart?.app,
        restartPhase: restart?.phase.rawValue, running: report,
        server: server, problems: problems))
  }
}

struct Doctor: ParsableCommand {
  static let configuration = CommandConfiguration(
    abstract:
      "Check the installation: builds, permission, open at login, Space order, the server, and configuration.",
    discussion: """
      Reports the build of this command, of the installed app, and of the running app, the \
      bundled Atelier Core version, and what the running app says of its Accessibility \
      permission, open-at-login state, whether macOS rearranges Spaces by most recent use, the \
      Atelier server's agent, and configuration problems. \
      When the app is not running those are reported as not checked. It also asks the installed \
      app's own atelier about the Atelier server: whether it answers, whether it matches the \
      bundled Atelier Core version, and whether it listens on the tailnet. \
      Doctor only looks. It does not repair, launch, or change anything. It exits with 1 when \
      something is wrong.
      """)

  @Flag(help: "Print JSON.") var json = false

  func run() throws {
    let diagnosis = Diagnosis.make()
    print(json ? diagnosis.json : diagnosis.text)
    if !diagnosis.problems.isEmpty { throw ExitCode(1) }
  }
}
