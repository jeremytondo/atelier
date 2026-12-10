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
    /// Just seen; the first full look is under way.
    case starting
    /// A command is running, which is never cut short.
    case waitingForCommand
    /// The Atelier server is running these ops, as "op_id (kind)".
    case waitingForOps([String])
    /// The installed app's `atelier-mac restart` has started, and will quit
    /// this app and open that one.
    case restarting
    /// That restart did not start, or ended with this app still running,
    /// for this reason.
    case failed(String)
    /// The app on disk is not one to run, for this reason: not intact, or
    /// not signed with Developer ID by Atelier's team. Nothing is run until
    /// that changes.
    case refused(String)
  }

  let build: BundleBuild
  public let phase: Phase
  /// True once this part of the switch has gone on past `OpWait.limit`, or
  /// the restart was tried as often as it is tried by itself.
  public let isOverdue: Bool

  package init(installed build: BundleBuild, phase: Phase, isOverdue: Bool = false) {
    self.build = build
    self.phase = phase
    self.isOverdue = isOverdue
  }

  /// The installed build, as 0.4.0 (130).
  public var installed: String { build.description }

  /// True while it goes on by itself: not overdue, and not refused.
  public var isInProgress: Bool {
    if isOverdue { return false }
    if case .refused = phase { return false }
    return true
  }

  /// Whether choosing Restart Now does anything.
  public var canRestartNow: Bool {
    switch phase {
    case .starting, .waitingForCommand, .waitingForOps, .failed: true
    case .restarting, .refused: false
    }
  }

  /// What it is doing, as a person reads it.
  public var summary: String {
    switch phase {
    case .starting: "Atelier restarts as \(installed) shortly."
    case .waitingForCommand:
      "Atelier restarts as \(installed) once the command in progress is done."
    case .waitingForOps(let ops) where isOverdue:
      "Atelier \(installed) is installed and still waits for the Atelier server's ops: \(ops.joined(separator: ", ")). Restart Now leaves them running, and the new Atelier reloads the server once they are done."
    case .waitingForOps(let ops):
      "Atelier restarts as \(installed) once the Atelier server's ops are done: \(ops.joined(separator: ", "))."
    case .restarting where isOverdue:
      "Atelier has been restarting as \(installed) for too long. Choose Restart Now, or run atelier-mac restart."
    case .restarting: "Atelier is restarting as \(installed)."
    case .failed(let why) where isOverdue:
      "Atelier could not restart as \(installed): \(why). Choose Restart Now, or run atelier-mac restart."
    case .failed(let why): "Atelier could not restart as \(installed): \(why). It tries again."
    case .refused(let why):
      "Atelier \(installed) is installed, and Atelier does not restart as it: \(why)."
    }
  }
}

/// The `updates` subject: finishing an update that replaced the app under
/// it, as mise's does, which leaves the old app running. Every `interval`
/// it reads the app on disk, where this app runs from, and when that is
/// another build it restarts as it, the way `atelier-mac restart` does, by
/// running that app's own: once no command runs, and once the Atelier server
/// runs no op. Past `OpWait.limit` it leaves a notice and keeps waiting
/// rather than cut one short. The new app reloads the server, which waits
/// for ops too; see `ServerAgent`.
///
/// Only a release, signed by `Build.team` and carrying the server, does
/// this, and only what that team signed with Developer ID is run, checked
/// again just before each restart. A development build never restarts by
/// itself. When Homebrew has quit and reopened the app already, the build
/// on disk is this one, and there is nothing to do.
public final class Updates: Sendable {
  /// After starting the restart, before trying again with this app still
  /// running; it doubles with each try.
  static let grace: TimeInterval = 60
  /// Tries made by itself; Restart Now always tries.
  static let tries = 5
  /// Between looks at the app on disk, so a new one is seen within a minute.
  package static let interval = Duration.seconds(30)

  /// The part of the switch it is in, each with its own clock.
  private enum Stage: Equatable {
    case command, ops, restart
  }

  /// Finishing the update to one build; a build seen afresh starts anew.
  private struct Wait {
    let build: BundleBuild
    var status: UpdateStatus
    var stage: Stage?
    var clock: OpWait
    var tries = 0
    /// Not tried again by itself before then.
    var nextTry: Date?
  }

  private struct State {
    var wait: Wait?
    /// A look is under way, and another was asked for meanwhile.
    var checking = false
    var again = false
    /// Restart Now: the server's ops are not waited for, nor the next try.
    var forced = false
    /// Atelier is quitting: nothing more is run.
    var stopped = false
    var watcher: Task<Void, Never>?
  }

  private let mac: any Mac
  private let running: BundleBuild
  private let core: String
  private let team: String
  private let ops: ServerOps
  private let isCommandRunning: @Sendable () async -> Bool
  private let notices: Notices
  private let now: @Sendable () -> Date
  private let interval: Duration
  private let state = Mutex(State())
  private let log = Logger(subsystem: "com.elevenideas.Atelier", category: "updates")

  init(
    mac: any Mac, running: BundleBuild = BundleBuild(version: Build.version, build: Build.number),
    core: String = Build.core, team: String = Build.team, ops: ServerOps,
    isCommandRunning: @escaping @Sendable () async -> Bool, notices: Notices,
    now: @escaping @Sendable () -> Date = Date.init, interval: Duration = Updates.interval
  ) {
    self.mac = mac
    self.running = running
    self.core = core
    self.team = team
    self.ops = ops
    self.isCommandRunning = isCommandRunning
    self.notices = notices
    self.now = now
    self.interval = interval
  }

  /// False for a build that carries no server or no team to check an update
  /// against, as a development build has neither, and for one not run from
  /// an Applications folder.
  public var isEnabled: Bool { mac.isInstalled && !core.isEmpty && !team.isEmpty }

  /// Nil while the app on disk is this build, or this one does not look.
  public var status: UpdateStatus? { state.withLock { $0.wait?.status } }

  /// For the one running Atelier: looks every `interval` until `stop`.
  package func start() {
    guard isEnabled else { return }
    let watcher = Task { [self] in await watch() }
    state.withLock { state in
      if state.stopped { watcher.cancel() } else { state.watcher = watcher }
    }
  }

  /// Looks every `interval`, until cancelled or stopped.
  package func watch() async {
    guard isEnabled else { return }
    while !Task.isCancelled, !state.withLock(\.stopped) {
      await check()
      try? await Task.sleep(for: interval)
    }
  }

  /// Atelier is quitting, by whatever road: no more looks, and no restart
  /// is started from now on, so a quit is never undone by one.
  package func stop() {
    let watcher = state.withLock { state in
      state.stopped = true
      return state.watcher.take()
    }
    watcher?.cancel()
  }

  /// From the menu: restart as the installed build once no command runs,
  /// without waiting for the server's ops, which the new app waits for
  /// before it reloads the server.
  public func restartNow() async {
    state.withLock { $0.forced = true }
    await check()
  }

  /// What can be told without waiting, for `atelier-mac doctor`: reads the
  /// app on disk's Info.plist only, and when that is a build not seen yet,
  /// says the switch is starting and takes a full look in the background.
  package func glance() {
    guard isEnabled, !state.withLock(\.stopped), let disk = mac.buildOnDisk else { return }
    guard disk != running else {
      state.withLock { $0.wait = nil }
      return
    }
    let new = state.withLock { state in
      guard state.wait?.build != disk else { return false }
      state.wait = begin(disk, at: now())
      return true
    }
    if new { Task { [self] in await check() } }
  }

  /// One look, and whatever step it calls for. A look asked for while one
  /// is under way is taken after it, never beside it.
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

  private func begin(_ build: BundleBuild, at: Date) -> Wait {
    log.notice("Atelier \(build.description, privacy: .public) is installed under this one.")
    if build.isOlder(than: running) {
      log.notice(
        "Atelier \(build.description, privacy: .public) is older than this one, and is run all the same."
      )
    }
    return Wait(
      build: build, status: UpdateStatus(installed: build, phase: .starting),
      clock: OpWait(since: at))
  }

  private func look() async {
    guard isEnabled, !state.withLock(\.stopped) else { return }
    // Halfway through a copy there may be nothing to read: as it was.
    guard let disk = mac.buildOnDisk else { return }
    guard disk != running else {
      // As after Homebrew reopened the app, or the update was put back.
      state.withLock { $0.wait = nil }
      return
    }
    let at = now()
    let waiting = state.withLock { state -> Bool in
      if state.wait?.build != disk { state.wait = begin(disk, at: at) }
      // A restart under way is given its time, unless Restart Now.
      guard !state.forced, let next = state.wait?.nextTry else { return false }
      return at < next
    }
    guard !waiting else {
      // Its time still counts: a restart that never comes is overdue.
      if let phase = status?.phase { set(disk, phase, stage: .restart, at: at) }
      return
    }
    // Checked before every restart, never trusted from an earlier look: the
    // app may be written again meanwhile.
    if let problem = await mac.signingProblemOnDisk() {
      set(disk, .refused(problem), stage: nil, at: at)
      return
    }
    // Advisory, for the menu's word: the real guard is the restart's own
    // quit, which Atelier refuses as busy while a command runs.
    if await isCommandRunning() {
      set(disk, .waitingForCommand, stage: .command, at: at)
      return
    }
    if !state.withLock(\.forced), let running = await ops.running(), !running.isEmpty {
      set(disk, .waitingForOps(running), stage: .ops, at: at)
      return
    }
    // Claimed under the lock, so a quit that came meanwhile wins.
    let attempt = state.withLock { state -> Int? in
      guard !state.stopped, var wait = state.wait, wait.build == disk else { return nil }
      guard state.forced || wait.tries < Self.tries else { return nil }
      state.forced = false
      wait.tries += 1
      wait.nextTry = at.addingTimeInterval(Self.grace * pow(2, Double(wait.tries - 1)))
      state.wait = wait
      return wait.tries
    }
    guard let attempt else {
      // Tried as often as it tries by itself: overdue, until Restart Now.
      if !state.withLock(\.stopped), let phase = status?.phase {
        set(disk, phase, stage: .restart, at: at, overdue: true)
      }
      return
    }
    log.notice(
      "Restarting as Atelier \(disk.description, privacy: .public), try \(attempt, privacy: .public)."
    )
    let failure = mac.restartAsAppOnDisk { [self] status in ended(disk, status) }
    if let failure {
      log.error("Could not restart as the installed Atelier: \(failure, privacy: .public)")
      set(disk, .failed(failure), stage: .restart, at: at)
    } else {
      set(disk, .restarting, stage: .restart, at: at)
    }
  }

  /// The restart's `atelier-mac` ended with this app still running.
  private func ended(_ build: BundleBuild, _ status: Int32) {
    guard status != 0 else { return }
    let why = "atelier-mac restart exited with status \(status)"
    log.error("\(why, privacy: .public)")
    set(build, .failed(why), stage: .restart, at: now())
  }

  /// Sets the status for `build`, starting the stage's clock when it is a
  /// new stage, and leaves a notice, once, when the stage becomes overdue.
  private func set(
    _ build: BundleBuild, _ phase: UpdateStatus.Phase, stage: Stage?, at: Date,
    overdue: Bool = false
  ) {
    let notice = state.withLock { state -> String? in
      guard var wait = state.wait, wait.build == build else { return nil }
      if wait.stage != stage {
        wait.stage = stage
        wait.clock = OpWait(since: at)
      }
      let (late, notify) = stage == nil ? (false, false) : wait.clock.step(at: at)
      wait.status = UpdateStatus(installed: build, phase: phase, isOverdue: late || overdue)
      state.wait = wait
      return notify ? wait.status.summary : nil
    }
    if let notice { notices.post(notice) }
  }
}
