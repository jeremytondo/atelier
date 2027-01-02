import Client
import Foundation
import MacOS

/// The local socket is private to diagnostics and lifecycle. Keep the wire
/// format for older signed helpers, but never parse key bindings here.
extension Atelier {
  package func reply(to request: Request) async -> Reply {
    switch (request.name, request.arguments.isEmpty) {
    case ("doctor", true):
      return Reply(ok: true, output: encoded(await report()))
    case ("quit", true):
      do {
        try await runner.close()
        return Reply(
          ok: true, output: request.json ? #"{"outcome": "changed"}"# : "Atelier is quitting.",
          pid: ProcessInfo.processInfo.processIdentifier)
      } catch {
        // Older helpers retry a busy refusal. Newer ones can also tell that
        // the person has already quit and the app should stay closed.
        let busy = error == .busy || error == .quitting
        return Reply(
          ok: false, output: error.message, busy: busy ? true : nil,
          quitting: busy ? error == .quitting : nil)
      }
    default:
      return Reply(ok: false, output: "Unsupported private request. Use atelier mac --help.")
    }
  }

  /// What only the running app can say about itself, for `atelier doctor`.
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
      hasAccessibility: permissions.hasFullAccess, permission: .current,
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
  /// otherwise a reload of the server that waits for its jobs.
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
    // helper let run this moment, hears that Atelier is quitting
    // already, so it never opens Atelier again.
    await runner.workspace.beginClosing()
    // Nothing started now may undo the quit, or cut the server's jobs short.
    updates.stop()
    serverAgent.stop()
    serverLink?.stop()
    await runner.workspace.waitUntilIdle()
    await config.ready()
    await config.store.removeAssignments()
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

/// Executes native shortcut and leader menu bindings.
struct CommandRunner: Sendable {
  let mac: any Mac
  let workspace: Workspace
  let windows: Windows
  let spaces: Spaces
  let desktops: Desktops
  let config: Config
  let notices: Notices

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
    case .desktopsSelect(let number): return try await desktops.select(number: number)
    case .appFocus(let app, _):
      guard let target = NavigationSettings.resolve(app, mac: mac) else {
        throw .failed("Could not find \(app). Check its name or bundle ID.")
      }
      _ = try await workspace.focusApp(target)
      return .changed
    case .setup:
      let result = try await runSetup()
      if !result.problems.isEmpty {
        notices.post(result.problems.map(\.text).joined(separator: "\n"))
      }
      return result.changed ? .changed : .unchanged
    case .configInit: return try await config.initialize()
    case .configReload:
      // From a key there is no reply to read, so problems become a notice.
      let result = try await config.reload()
      if !result.problems.isEmpty {
        notices.post(
          "Reloaded with \(result.problems.count) problem\(result.problems.count == 1 ? "" : "s"); see atelier mac config show."
        )
      }
      return result.outcome
    case .windowsList, .spacesList, .configShow, .configCheck, .configPath, .doctor:
      return .unchanged
    }
  }
}
