import Client
import Foundation
import MacOS
import Synchronization
import os

/// Where finishing an update stands: a build other than this one is
/// installed where this app runs from, and the app is on its way to
/// restarting as it.
public struct UpdateStatus: Equatable, Sendable {
  public enum Phase: Equatable, Sendable {
    /// A command is running, which is never cut short.
    case waitingForCommand
    /// The Atelier server is running these ops, as "op_id (kind)".
    case waitingForOps([String])
    /// The installed app's `atelier-mac restart` has started, and will quit
    /// this app and open that one.
    case restarting
    /// That restart could not start, for this reason; it is tried again.
    case failed(String)
    /// The app on disk is not one to run, for this reason: not intact, or
    /// not signed by Atelier's team. Nothing is run until that changes.
    case refused(String)
  }

  /// The installed build, as 0.4.0 (130).
  public let installed: String
  let build: BundleBuild
  public let phase: Phase
  /// True once it has waited for the server's ops past its time limit.
  public let isOverdue: Bool

  package init(installed build: BundleBuild, phase: Phase, isOverdue: Bool = false) {
    installed = build.description
    self.build = build
    self.phase = phase
    self.isOverdue = isOverdue
  }

  /// True while it goes on by itself: not overdue, and not refused.
  public var isInProgress: Bool {
    if isOverdue { return false }
    if case .refused = phase { return false }
    return true
  }

  /// Whether choosing Restart Now does anything.
  public var canRestartNow: Bool {
    switch phase {
    case .waitingForCommand, .waitingForOps, .failed: true
    case .restarting, .refused: false
    }
  }

  /// What it is doing, as a person reads it.
  public var summary: String {
    switch phase {
    case .waitingForCommand:
      "Atelier restarts as \(installed) once the command in progress is done."
    case .waitingForOps(let ops) where isOverdue:
      "Atelier \(installed) is installed and still waits for the Atelier server's ops: \(ops.joined(separator: ", ")). Restart Now leaves them running, and the new Atelier reloads the server once they are done."
    case .waitingForOps(let ops):
      "Atelier restarts as \(installed) once the Atelier server's ops are done: \(ops.joined(separator: ", "))."
    case .restarting: "Atelier is restarting as \(installed)."
    case .failed(let why): "Atelier could not restart as \(installed): \(why). It tries again."
    case .refused(let why):
      "Atelier \(installed) is installed, and Atelier does not restart as it: \(why)."
    }
  }
}

/// The `updates` subject: finishing an update that replaced the app under
/// it, as mise's does, which leaves the old app running. Every so often it
/// reads the app on disk, where this app runs from, and when that is another
/// build it restarts as it, the way `atelier-mac restart` does, by running
/// that app's own: once no command runs, and once the Atelier server runs no
/// op, or once it has waited `limit` for them, after which it leaves a
/// notice and keeps waiting rather than cut one short. The new app reloads
/// the server, which waits for ops too; see `ServerAgent`.
///
/// Only an installed build that carries the server does this; a development
/// build, which carries none, never restarts by itself. When Homebrew has
/// quit and reopened the app already, the build on disk is this one, and
/// there is nothing to do.
public final class Updates: Sendable {
  /// How often and how long it waits.
  package struct Timing: Sendable {
    /// Between looks at the app on disk, so a new one is seen within a minute.
    package var interval = Duration.seconds(30)
    /// For the server's ops, before the notice.
    package var limit: TimeInterval = 15 * 60
    /// After starting the restart, before trying again with this app still running.
    package var grace: TimeInterval = 60

    package init() {}
  }

  private struct State {
    var status: UpdateStatus?
    /// The build on disk this wait is for.
    var seen: BundleBuild?
    var since = Date.distantPast
    /// Whether `seen` passed the signing check.
    var trusted = false
    var noticed = false
    var restartedAt: Date?
    /// Restart Now: the server's ops are not waited for.
    var forced = false
    var checking = false
    var again = false
  }

  private let mac: any Mac
  private let running: BundleBuild
  private let core: String
  private let ops: ServerOps
  private let isCommandRunning: @Sendable () async -> Bool
  private let notices: Notices
  private let now: @Sendable () -> Date
  private let timing: Timing
  private let state = Mutex(State())
  private let log = Logger(subsystem: "com.elevenideas.Atelier", category: "updates")

  init(
    mac: any Mac, running: BundleBuild = BundleBuild(version: Build.version, build: Build.number),
    core: String = Build.core, ops: ServerOps,
    isCommandRunning: @escaping @Sendable () async -> Bool,
    notices: Notices, now: @escaping @Sendable () -> Date = Date.init, timing: Timing = Timing()
  ) {
    self.mac = mac
    self.running = running
    self.core = core
    self.ops = ops
    self.isCommandRunning = isCommandRunning
    self.notices = notices
    self.now = now
    self.timing = timing
  }

  /// False for a build that carries no server, as a development build does
  /// not, and for one not run from an Applications folder.
  public var isEnabled: Bool { mac.isInstalled && !core.isEmpty }

  /// Nil while the app on disk is this build, or this one does not look.
  public var status: UpdateStatus? { state.withLock(\.status) }

  /// For the one running Atelier: looks every `interval`, for as long as it runs.
  package func watch() async {
    guard isEnabled else { return }
    while !Task.isCancelled {
      await check()
      try? await Task.sleep(for: timing.interval)
    }
  }

  /// From the menu: restart as the installed build once no command runs,
  /// without waiting for the server's ops, which the new app waits for
  /// before it reloads the server.
  public func restartNow() async {
    state.withLock { $0.forced = true }
    await check()
  }

  /// One look, and whatever step it calls for. A look asked for while one
  /// is under way is taken after it.
  package func check() async {
    let first = state.withLock { state in
      if state.checking {
        state.again = true
        return false
      }
      state.checking = true
      return true
    }
    guard first else { return }
    repeat {
      await look()
    } while state.withLock { state in
      if state.again {
        state.again = false
        return true
      }
      state.checking = false
      return false
    }
  }

  private func look() async {
    guard isEnabled else { return }
    // Halfway through a copy there may be nothing to read: as it was.
    guard let disk = mac.buildOnDisk else { return }
    guard disk != running else {
      // As after Homebrew reopened the app, or the update was put back.
      state.withLock { $0 = State(checking: $0.checking, again: $0.again) }
      return
    }
    let at = now()
    let (restarting, trusted) = state.withLock { state in
      if state.seen != disk {
        state = State(seen: disk, since: at, checking: state.checking, again: state.again)
        log.notice("Atelier \(disk.description, privacy: .public) is installed under this one.")
      }
      let restarting = state.restartedAt.map { at.timeIntervalSince($0) < timing.grace } ?? false
      return (restarting, state.trusted)
    }
    guard !restarting else { return }
    if !trusted {
      // Read until it passes: a copy still being written does not, yet.
      if let problem = mac.signingProblemOnDisk() {
        set(disk, .refused(problem))
        return
      }
      state.withLock { $0.trusted = true }
    }
    if await isCommandRunning() {
      set(disk, .waitingForCommand)
      return
    }
    if !state.withLock(\.forced), let running = await ops.running(), !running.isEmpty {
      let (overdue, notice) = state.withLock { state in
        let overdue = at.timeIntervalSince(state.since) >= timing.limit
        defer { if overdue { state.noticed = true } }
        return (overdue, overdue && !state.noticed)
      }
      set(disk, .waitingForOps(running), overdue: overdue)
      if notice, let summary = status?.summary { notices.post(summary) }
      return
    }
    log.notice("Restarting as Atelier \(disk.description, privacy: .public).")
    if let failure = mac.restartAsAppOnDisk() {
      log.error("Could not restart as the installed Atelier: \(failure, privacy: .public)")
      set(disk, .failed(failure))
      return
    }
    state.withLock { $0.restartedAt = at }
    set(disk, .restarting)
  }

  private func set(_ build: BundleBuild, _ phase: UpdateStatus.Phase, overdue: Bool = false) {
    state.withLock {
      $0.status = UpdateStatus(installed: build, phase: phase, isOverdue: overdue)
    }
  }
}
