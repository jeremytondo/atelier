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
/// running app cannot say of itself: which server runs, which build it is,
/// whether another agent competes with the app's, and whether Tailscale
/// Serve puts it on the tailnet.
struct ServerCheck: Equatable, Codable {
  /// What doctor reads of `atelier server status --json`.
  struct Service: Equatable, Codable {
    struct Socket: Equatable, Codable {
      var path: String
      var answering: Bool
      var error: String?
    }

    struct Serve: Equatable, Codable {
      var httpsPort: String
      /// What :8443 proxies to, if anything.
      var target: String?
      /// True when that is this server's serve.sock.
      var configured: Bool
      var error: String?
    }

    var installed: Bool
    /// The app's agent, when the app runs the server.
    var appAgent: String?
    /// Why another agent competes with the app's, and what to do.
    var conflict: String?
    var state: String
    /// The process launchd runs as the server, if any.
    var pid: Int?
    /// The plist launchd loaded the server from.
    var loadedFrom: String?
    var serverSocket: Socket
    var tailscaleServe: Serve
  }

  /// What doctor reads of `atelier status --json`, the server's own word.
  struct ServerStatus: Equatable, Codable {
    var atelierVersion: String
    var pid: Int
  }

  struct RunError: Error, Equatable {
    var reason: String
  }

  /// Runs a program and gives what it printed, or why that failed.
  typealias Run = (_ program: String, _ arguments: [String]) -> Result<String, RunError>

  var service: Service?
  /// Nil when no server answered, or it could not be asked.
  var serverStatus: ServerStatus?
  /// Why the service could not be described, when it could not.
  var failure: String?

  /// Nil when `app` carries no server, as a release from before it did not.
  static func make(app: InstalledApp, run: Run) -> ServerCheck? {
    let bundle = URL(filePath: app.path)
    let atelier = bundle.appending(path: "Contents/Helpers/atelier").path
    let agent =
      bundle.appending(path: "Contents/Library/LaunchAgents/dev.atelier.server.plist").path
    guard FileManager.default.isExecutableFile(atPath: atelier),
      FileManager.default.fileExists(atPath: agent)
    else { return nil }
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
    // This Mac's own server, whatever ATELIER_HOST the shell has.
    if check.service?.serverSocket.answering == true,
      case .success(let output) = run(
        atelier, ["status", "--json", "--timeout", "5s", "-H", "local"])
    {
      check.serverStatus = try? decoder.decode(ServerStatus.self, from: Data(output.utf8))
    }
    return check
  }

  /// Runs `program` for real. Its own error output, when it fails, is why.
  static func live(_ program: String, _ arguments: [String]) -> Result<String, RunError> {
    let process = Process()
    process.executableURL = URL(filePath: program)
    process.arguments = arguments
    let output = Pipe()
    let errors = Pipe()
    process.standardOutput = output
    process.standardError = errors
    process.standardInput = FileHandle.nullDevice
    do {
      try process.run()
    } catch {
      return .failure(RunError(reason: error.localizedDescription))
    }
    let printed = output.fileHandleForReading.readDataToEndOfFile()
    let complaint = errors.fileHandleForReading.readDataToEndOfFile()
    process.waitUntilExit()
    guard process.terminationStatus == 0 else {
      let text = String(decoding: complaint, as: UTF8.self)
        .trimmingCharacters(in: .whitespacesAndNewlines)
      return .failure(
        RunError(
          reason: text.isEmpty ? "it exited with status \(process.terminationStatus)" : text))
    }
    return .success(String(decoding: printed, as: UTF8.self))
  }

  /// What is wrong, each with what to do about it, for the installed `app`.
  func problems(for app: InstalledApp) -> [String] {
    guard let service else {
      return [
        "The installed app's atelier could not describe the Atelier server (\(failure ?? "no answer")). Run atelier server status to see more."
      ]
    }
    var problems: [String] = []
    if let conflict = service.conflict {
      problems.append("Two LaunchAgents can run the Atelier server: \(conflict).")
    } else if let loadedFrom = service.loadedFrom, let agent = service.appAgent,
      !Self.same(loadedFrom, agent)
    {
      problems.append(
        "launchd runs the Atelier server from \(loadedFrom), not from the installed app's agent at \(agent). Quit and remove any other Atelier, then run atelier-mac restart."
      )
    }
    if !service.serverSocket.answering {
      let why = service.serverSocket.error.map { " (\($0))" } ?? ""
      problems.append(
        "The Atelier server is not answering at \(service.serverSocket.path)\(why). Open Atelier, which starts it; atelier server logs shows why it stopped."
      )
    }
    if let running = serverStatus {
      if !CoreVersion.matches(running.atelierVersion, version: app.version, build: app.build) {
        problems.append(
          "The running Atelier server is \(running.atelierVersion) and the installed app is \(app.description). Run atelier-mac restart; Atelier restarts a server of another build when it opens."
        )
      }
      if let pid = service.pid, pid != running.pid {
        problems.append(
          "The Atelier server answering at \(service.serverSocket.path) (pid \(running.pid)) is not the one launchd runs (pid \(pid)), such as one started by hand. Stop it, so launchd's can take its place."
        )
      } else if service.pid == nil {
        problems.append(
          "The Atelier server answering at \(service.serverSocket.path) (pid \(running.pid)) is not one launchd runs, such as one started by hand. Stop it, then run atelier-mac restart so Atelier starts its own."
        )
      }
    }
    // Without Tailscale there is no tailnet to be on, which is not a problem.
    let serve = service.tailscaleServe
    if serve.error == nil, !serve.configured {
      if let target = serve.target {
        problems.append(
          "Tailscale Serve's :\(serve.httpsPort) points at \(target), not this Mac's serve.sock, so your other machines cannot reach this server. Turn it off with tailscale serve --https=\(serve.httpsPort) off, then run atelier server install."
        )
      } else {
        problems.append(
          "Tailscale Serve does not put this Mac's server on your tailnet yet, so your other machines cannot reach it. Run atelier server install once; with Atelier installed that is all it does, and Tailscale may ask you to allow it."
        )
      }
    }
    return problems
  }

  /// The server row of the report.
  func serverText(for app: InstalledApp) -> String {
    guard let service else { return "unknown: \(failure ?? "no answer")" }
    guard service.serverSocket.answering else { return "not answering" }
    guard let running = serverStatus else { return "answering" }
    let build =
      CoreVersion.matches(running.atelierVersion, version: app.version, build: app.build)
      ? "" : ", not the installed app's build"
    return "\(running.atelierVersion) (pid \(running.pid))\(build)"
  }

  /// The Tailscale row of the report.
  var serveText: String {
    guard let serve = service?.tailscaleServe else { return "not checked" }
    if let error = serve.error { return "unknown: \(error)" }
    guard let target = serve.target else { return "not serving :\(serve.httpsPort)" }
    return "https :\(serve.httpsPort) -> \(target)\(serve.configured ? "" : " (not this server)")"
  }

  private static func same(_ one: String, _ other: String) -> Bool {
    URL(filePath: one).resolvingSymlinksInPath().path
      == URL(filePath: other).resolvingSymlinksInPath().path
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
    run: ServerCheck.Run = ServerCheck.live
  ) -> Diagnosis {
    let installed = InstalledApp.find(commandPath: commandPath)
    return Diagnosis(
      commandPath: commandPath, installed: installed, app: App.ask(send),
      server: installed.flatMap { ServerCheck.make(app: $0, run: run) })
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
    case .notRunning:
      problems.append(
        "Atelier is not running, so its checks could not be made. Open Atelier, then run atelier-mac doctor again."
      )
    case .unreachable(let reason):
      problems.append(
        "Atelier seems to be running but did not give a report: \(reason) Quit and reopen Atelier, then run atelier-mac doctor again."
      )
    case .running(let report):
      if report.version != Build.version || report.build != Build.number {
        problems.append(
          "The running app is build \(report.version) (\(report.build)) and this command is \(Build.description). Run atelier-mac restart to run the installed build."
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
      // What the server check says from outside is not said twice.
      let saidOutside: [String] = server?.service != nil ? ["conflict", "elsewhere"] : []
      if let agent = report.server, agent.needsAttention, !saidOutside.contains(agent.status) {
        problems.append([agent.summary, agent.advice].compactMap(\.self).joined(separator: " "))
      }
      problems += report.configurationProblems.map {
        "Configuration: \($0.location): \($0.message)"
      }
    }
    if let installed, let server {
      problems += server.problems(for: installed)
    }
    return problems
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
        ("Running app", "\(report.version) (\(report.build))  \(report.path)"),
        ("Accessibility", report.hasAccessibility ? "granted" : "missing"),
        ("Open at login", report.login.summary),
        ("Server agent", report.server?.summary ?? "not reported by this build"),
        (
          "Configuration",
          (report.configurationProblems.isEmpty
            ? "no problems" : "\(report.configurationProblems.count) in effect")
            + (report.configurationFile.map { "  \($0)" } ?? "")
        ),
      ]
    case .notRunning, .unreachable:
      rows += [
        ("Running app", app == .notRunning ? "not running" : "not answering"),
        ("Accessibility", unavailable), ("Open at login", unavailable),
        ("Server agent", unavailable), ("Configuration", unavailable),
      ]
    }
    switch (installed, server) {
    case (let installed?, let server?):
      rows += [("Server", server.serverText(for: installed)), ("Tailscale", server.serveText)]
    case (nil, _):
      rows += [("Server", "not checked; no installed app"), ("Tailscale", "not checked")]
    case (_?, nil):
      rows += [
        ("Server", "not checked; the installed app carries no server"),
        ("Tailscale", "not checked"),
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
      var installed: InstalledApp?
      /// running, notRunning, or unreachable.
      var app: String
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
        installed: installed, app: state, running: report, server: server, problems: problems))
  }
}

struct Doctor: ParsableCommand {
  static let configuration = CommandConfiguration(
    abstract:
      "Check the installation: builds, permission, open at login, the server, and configuration.",
    discussion: """
      Reports the build of this command, of the installed app, and of the running app, and \
      what the running app says of its Accessibility permission, open-at-login state, the \
      Atelier server's agent, and configuration problems. When the app is not running those \
      are reported as not checked. It also asks the installed app's own atelier about the \
      Atelier server: whether it runs, whether it is the installed app's build, whether \
      another LaunchAgent competes with the app's or another server holds its socket, and \
      whether Tailscale Serve puts it on the tailnet. \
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
