import Client
import Foundation
import MacOS

/// Routes each request from outside the app, by its name and arguments, to
/// the same command or query the interface uses, and words the answer, so
/// every client says the same thing.
extension Atelier {
  package func reply(to request: Request) async -> Reply {
    guard let command = Command(name: request.name, arguments: request.arguments) else {
      return Reply(
        ok: false, output: "Atelier has no request \(request.name) that takes those arguments.")
    }
    do {
      let output = try await answer(command, json: request.json)
      // Whoever asked to quit waits for this process to end before opening
      // the app again.
      return Reply(
        ok: true, output: output,
        pid: command == .quit ? ProcessInfo.processInfo.processIdentifier : nil)
    } catch {
      // A quit refused says why, for a restart's `atelier-mac`: an Atelier
      // that goes while quitting already was quit by another road, and one
      // that goes while only busy has ended by itself. Busy either way, as
      // an older `atelier-mac` asks again only then.
      let refusedQuit = command == .quit && (error == .busy || error == .quitting)
      return Reply(
        ok: false, output: error.message, busy: error == .busy || refusedQuit ? true : nil,
        quitting: refusedQuit ? error == .quitting : nil)
    }
  }

  private func answer(_ command: Command, json: Bool) async throws(AtelierError) -> String {
    switch command {
    case .windowsList:
      let list = try await windows.list()
      return json ? list.json : list.text
    case .spacesList:
      let list = try await spaces.list()
      return json ? list.json : list.text
    case .configShow:
      let report = await config.show()
      return json ? report.json : report.text
    case .configCheck:
      let report = await config.check()
      guard report.problems.isEmpty else {
        throw .failed(
          json
            ? report.json
            : (["The configuration has problems:"] + report.problems.map { "  \($0.text)" })
              .joined(separator: "\n"))
      }
      return json ? report.json : "The configuration is valid."
    case .configPath:
      guard let file = config.file else { throw ConfigStore.noFile }
      return json ? encoded(["path": file.path]) : file.path
    case .configInit:
      guard let file = config.file else { throw ConfigStore.noFile }
      let outcome = try await config.initialize()
      if json { return encoded(["outcome": "\(outcome)", "path": file.path]) }
      return outcome == .changed
        ? "Wrote a starter configuration to \(file.path)."
        : "\(file.path) already exists; it was left unchanged."
    case .configReload:
      let result = try await config.reload()
      return json ? result.json : result.text
    case .quickAppsList:
      let list = await quickApps.list()
      return json ? list.json : list.text
    case .doctor:
      // Always JSON: the command reads it, adds what it sees from outside,
      // and words the whole.
      return encoded(await report())
    case .quit:
      // The app ends once this reply is out; see `Atelier.live`.
      try await runner.close()
      return json ? #"{"outcome": "changed"}"# : "Atelier is quitting."
    default:
      let outcome = try await perform(command)
      return json
        ? #"{"outcome": "\#(outcome)"}"# : outcome == .changed ? "Done." : "Nothing to do."
    }
  }

  /// What only the running app can say about itself, for `atelier-mac doctor`.
  func report() async -> AppReport {
    // So a doctor run just after an update need not wait for the next look.
    updates.glance()
    let configuration = await config.show()
    let login = login.status()
    let server = serverAgent.status()
    let order = spaceOrder.status()
    return AppReport(
      version: Build.version, build: Build.number,
      core: Build.core.isEmpty ? nil : Build.core,
      path: runner.mac.appPath,
      hasAccessibility: permissions.hasAccessibility,
      login: AppReport.Login(
        status: login.kind.rawValue, needsAttention: login.needsAttention,
        summary: login.summary, advice: login.advice),
      server: server.map {
        AppReport.ServerAgent(
          status: $0.kind.rawValue, needsAttention: $0.needsAttention, summary: $0.summary,
          advice: $0.advice)
      },
      spaceOrder: AppReport.SpaceOrder(
        rearrangesByUse: order.rearrangesByUse, summary: order.summary, advice: order.advice),
      configurationFile: configuration.filePath,
      configurationProblems: configuration.problems.map {
        AppReport.Problem(location: $0.location, message: $0.message)
      },
      update: updateReport)
  }

  /// The update being finished, if one is: the app's own restart first, and
  /// otherwise a reload of the server that waits for its ops.
  private var updateReport: AppReport.Update? {
    if let status = updates.status {
      return AppReport.Update(
        version: status.build.version, build: status.build.build, summary: status.summary,
        inProgress: status.isInProgress)
    }
    guard let pending = serverAgent.pendingReload else { return nil }
    return AppReport.Update(
      version: nil, build: nil, summary: pending.summary, inProgress: !pending.isOverdue)
  }

  /// For the app, before it ends by any road: the menu's Quit, macOS, or an
  /// update. Returns once no command is running, and none starts after.
  public func prepareToQuit() async {
    // Closed first, at once: a quit asked for from now on, as by a restart's
    // `atelier-mac` let run this moment, hears that Atelier is quitting
    // already, so it never opens Atelier again.
    await runner.workspace.beginClosing()
    // Nothing started now may undo the quit, or cut the server's ops short.
    updates.stop()
    serverAgent.stop()
    serverLink?.stop()
    await runner.workspace.waitUntilIdle()
    await runner.workspace.letQuitAskersHear()
  }

  /// Runs a command for a key. A query has nothing to show a key, so it is
  /// nothing to do.
  package func perform(_ command: Command) async throws(AtelierError) -> Outcome {
    try await runner.perform(command)
  }

  /// Runs a command where there is no reply to read, as from a shortcut or a
  /// menu item: a failure is a notice.
  package func attempt(_ command: Command) async {
    do {
      _ = try await perform(command)
    } catch {
      notices.post(error.message)
    }
  }
}

/// Runs a command for whoever holds one: the router for the terminal, a
/// shortcut, or the leader menu.
struct CommandRunner: Sendable {
  let mac: any Mac
  let workspace: Workspace
  let windows: Windows
  let spaces: Spaces
  let desktops: Desktops
  let config: Config
  let notices: Notices
  let quickApps: QuickApps

  /// Takes the one command at a time for good, so that nothing starts once
  /// Atelier is leaving. Busy, changing nothing, while a command runs.
  func close() async throws(AtelierError) {
    try await workspace.close()
  }

  /// Takes `close` back: whoever asked Atelier to quit never heard that it
  /// would, so it stays, and is as it was; unless it is leaving by another
  /// road meanwhile.
  func reopen() async {
    await workspace.reopen()
  }

  func perform(_ command: Command) async throws(AtelierError) -> Outcome {
    switch command {
    case .quit:
      // From a key or a menu there is no reply to wait for.
      try await close()
      mac.terminate()
      return .changed
    case .windowsSelect(let slot): return try await windows.select(slot)
    case .windowsCycle(let direction): return try await windows.cycle(direction)
    case .windowsMove(let move): return try await windows.move(move)
    case .windowsArrange(let arrangement): return try await windows.arrange(arrangement)
    case .spacesNext: return try await spaces.next()
    case .spacesPrevious: return try await spaces.previous()
    case .spacesSelect(let position): return try await spaces.select(position: position)
    case .spacesMove(let from, let to): return try await spaces.move(from: from, to: to)
    case .spacesMoveBy(let offset): return try await spaces.move(by: offset)
    case .spacesMoveTo(let position): return try await spaces.move(to: position)
    case .desktopsNew: return try await desktops.new()
    case .desktopsSelect(let number): return try await desktops.select(number: number)
    case .desktopsDelete: return try await desktops.delete()
    case .quickAppsToggle(let app): return try await quickApps.toggle(app)
    case .configInit: return try await config.initialize()
    case .configReload:
      // From a key there is no reply to read, so problems become a notice.
      let result = try await config.reload()
      if !result.problems.isEmpty {
        notices.post(
          "Reloaded with \(result.problems.count) problem\(result.problems.count == 1 ? "" : "s"); see atelier-mac config show."
        )
      }
      return result.outcome
    case .windowsList, .spacesList, .quickAppsList, .configShow, .configCheck, .configPath,
      .doctor:
      return .unchanged
    }
  }
}

extension SpaceList {
  var text: String {
    spaces.enumerated().map { index, space in
      "\(space.isCurrent ? "*" : " ") \(index + 1)  \(space.name)  (\(space.id))"
    }.joined(separator: "\n")
  }

  var json: String {
    struct Payload: Encodable {
      struct Item: Encodable {
        var id: UInt64
        var position: Int
        var desktopNumber: Int?
        var name: String
        var current: Bool
      }
      var display: String
      var spaces: [Item]
    }
    return encoded(
      Payload(
        display: display,
        spaces: spaces.enumerated().map { index, space in
          Payload.Item(
            id: space.id, position: index + 1, desktopNumber: space.desktopNumber,
            name: space.name, current: space.isCurrent)
        }))
  }
}

extension WindowList {
  public static let notDesktopMessage =
    "The current Space is a full-screen or Split View Space, not a Desktop."

  var text: String {
    guard case .desktop(let windows, _) = self else { return Self.notDesktopMessage }
    guard !windows.isEmpty else { return "No windows on this Desktop." }
    return windows.map { window in
      let mark = window.isFocused ? "*" : " "
      let title = window.title.isEmpty ? window.app : "\(window.app) — \(window.title)"
      return "\(mark) \(window.id)  \(title)\(window.isVisible ? "" : "  (minimized or hidden)")"
    }.joined(separator: "\n")
  }

  var json: String {
    struct Payload: Encodable {
      struct Item: Encodable {
        var id: UInt32
        var app: String
        var title: String
        var focused: Bool
        var visible: Bool
      }
      var space: String
      var windows: [Item]
    }
    let payload =
      switch self {
      case .desktop(let windows, _):
        Payload(
          space: "desktop",
          windows: windows.map {
            Payload.Item(
              id: $0.id, app: $0.app, title: $0.title, focused: $0.isFocused,
              visible: $0.isVisible)
          })
      case .notDesktop: Payload(space: "notDesktop", windows: [])
      }
    return encoded(payload)
  }
}

extension [QuickAppInfo] {
  var text: String {
    guard !isEmpty else { return "No Quick Apps are configured. Add one under [[quick-apps]]." }
    return map { info in
      var parts = [(info.isShown ? "* " : "  ") + info.app]
      if let name = info.name, name != info.app { parts.append("(\(name))") }
      if let leader = info.leader { parts.append("leader \(leader)") }
      if let shortcut = info.shortcut { parts.append("shortcut \(shortcut)") }
      if let problem = info.problem { parts.append(problem) }
      return parts.joined(separator: "  ")
    }.joined(separator: "\n")
  }

  var json: String {
    encoded(
      map {
        QuickAppItem(
          app: $0.app, name: $0.name, leader: $0.leader, shortcut: $0.shortcut, shown: $0.isShown,
          problem: $0.problem)
      })
  }
}

private struct QuickAppItem: Encodable {
  var app: String
  var name: String?
  var leader: String?
  var shortcut: String?
  var shown: Bool
  var problem: String?
}
