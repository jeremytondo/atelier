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
    /// The Atelier server is running these jobs, as "job_id (kind)"; none
    /// named while it is there and cannot say.
    case waitingForJobs([String])
    /// The installed app's `atelier mac restart` has started, and will quit
    /// this app and open that one.
    case restarting
    /// That restart did not start, or ended with this app still running,
    /// for this reason.
    case failed(String)
    /// The app on disk is not one to run, for this reason: not intact, or
    /// not signed with Developer ID by Atelier's team. Nothing is run until
    /// that changes, which each look checks for.
    case refused(String)
    /// The app on disk's signature could not be checked, for this reason,
    /// which says nothing of the app itself, as when the system's trust
    /// service did not answer. Nothing is run until it is checked, which
    /// each look tries again, as does Restart Now.
    case unchecked(String)
  }

  let build: BundleBuild
  public let phase: Phase
  /// True once this part of the switch has gone on past `JobWait.limit`, or
  /// the restart was tried as often as it is tried by itself, or the
  /// signature has gone unchecked for `JobWait.limit`.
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
    case .starting, .waitingForCommand, .waitingForJobs, .failed, .unchecked: true
    // A restart that never came is offered again, as its summary says.
    case .restarting: isOverdue
    case .refused: false
    }
  }

  private static func name(_ jobs: [String]) -> String {
    jobs.isEmpty ? "it does not say which" : jobs.joined(separator: ", ")
  }

  /// What it is doing, as a person reads it.
  public var summary: String {
    switch phase {
    case .starting: "Atelier restarts as \(installed) shortly."
    case .waitingForCommand:
      "Atelier restarts as \(installed) once the command in progress is done."
    case .waitingForJobs(let jobs) where isOverdue:
      "Atelier \(installed) is installed and still waits for the Atelier server's jobs: \(Self.name(jobs)). Restart Now leaves them running, and the new Atelier reloads the server once they are done."
    case .waitingForJobs(let jobs):
      "Atelier restarts as \(installed) once the Atelier server's jobs are done: \(Self.name(jobs))."
    case .restarting where isOverdue:
      "Atelier has been restarting as \(installed) for too long. Choose Restart Now, or run atelier mac restart."
    case .restarting: "Atelier is restarting as \(installed)."
    case .failed(let why) where isOverdue:
      "Atelier could not restart as \(installed): \(why). Choose Restart Now, or run atelier mac restart."
    case .failed(let why): "Atelier could not restart as \(installed): \(why). It tries again."
    case .refused(let why):
      "Atelier \(installed) is installed, and Atelier does not restart as it: \(why)."
    case .unchecked(let why) where isOverdue:
      "Atelier \(installed) is installed, and has not restarted as it for too long: \(why). It checks again; Restart Now checks at once."
    case .unchecked(let why):
      "Atelier \(installed) is installed, and restarts as it once it is checked: \(why). It checks again shortly."
    }
  }
}

/// The `updates` subject: finishing an update that replaced the app under
/// it, as mise's does, which leaves the old app running. Every `interval`
/// it reads the app on disk, where this app runs from, and when that is
/// another build it restarts as it, the way `atelier mac restart` does, by
/// running that app's own: once no command runs, and once the Atelier server
/// runs no job. Past `JobWait.limit` it leaves a notice and keeps waiting
/// rather than cut one short: jobs known to run are waited for until they
/// end or Restart Now. A server that gives no answer is waited for as for
/// jobs, until it has given none for `JobWait.limit` in a row. The new app
/// reloads the server, which waits for jobs too; see `ServerAgent`.
///
/// Only a release, signed by `Build.team` and carrying the server, does
/// this, and only what that team signed with Developer ID is run, checked
/// again just before each restart, and once more in the process started,
/// before it runs. An app refused, or one whose check could not be made, is
/// checked again at every look, past the tries and the wait between them,
/// so the update never sticks on it; a refusal unchanged is not read in
/// full again. A development build never restarts by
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

  /// The part of the switch it is in. `unanswered` is the server giving no
  /// answer, which counts apart from the jobs it named.
  private enum Stage: Hashable {
    case command, jobs, unanswered, restart
    /// The signature going unchecked, as only an unbroken run of checks
    /// that could not be made counts.
    case check
  }

  /// Finishing the update to one build; a build seen afresh starts anew.
  private struct Wait {
    let build: BundleBuild
    /// Where the switch stands, the signature aside.
    var progress: UpdateStatus
    /// Shown in place of `progress` while the app is not vetted: refused,
    /// or its check could not be made. Nil once it passes.
    var held: UpdateStatus?
    /// Each stage's clock, from the first time the wait entered it, for as
    /// long as the wait lasts: going back and forth does not reset it. But
    /// any answer from the server resets `unanswered`'s, so that it counts
    /// only a silence unbroken.
    var clocks: [Stage: JobWait] = [:]
    var tries = 0
    /// The restart under way, by `State.attempts`; nil once it has ended,
    /// or before the first.
    var attempt: Int?
    /// Not tried again by itself before then.
    var nextTry: Date?
    /// Restarts that did not start or ended with this app still running. A
    /// restart under way in between is no success: the app is still here.
    var failures = 0
    /// Passed the signing check, so the menu's word need not read the app
    /// again; the check just before each restart always does. False again
    /// whenever a check does not pass, so the next look checks again.
    var vetted = false

    init(build: BundleBuild) {
      self.build = build
      progress = UpdateStatus(installed: build, phase: .starting)
    }

    var status: UpdateStatus { held ?? progress }

    /// The signing check came out as `problem`: whether it holds the switch
    /// up, and the notice to leave once a check that cannot be made has
    /// gone on past `JobWait.limit`.
    mutating func vetted(_ problem: SigningProblem?, at: Date) -> String? {
      vetted = problem == nil
      guard let problem, !problem.isRefusal else {
        clocks[.check] = nil
        held = problem.map { UpdateStatus(installed: build, phase: .refused($0.text)) }
        return nil
      }
      var clock = clocks[.check] ?? JobWait(since: at)
      let (late, notify) = clock.step(at: at)
      clocks[.check] = clock
      let status = UpdateStatus(
        installed: build, phase: .unchecked(problem.text), isOverdue: late || progress.isOverdue)
      held = status
      return notify ? status.summary : nil
    }

    /// Moves to `phase` in `stage`, stepping that stage's clock: whether it
    /// is overdue, and the notice to leave when that is news.
    mutating func advance(_ phase: UpdateStatus.Phase, _ stage: Stage?, at: Date) -> (
      overdue: Bool, notice: String?
    ) {
      var (late, notify) = (false, false)
      if let stage {
        var clock = clocks[stage] ?? JobWait(since: at)
        (late, notify) = clock.step(at: at)
        clocks[stage] = clock
      }
      // A second failure in a row is no longer on its way.
      if case .failed = phase, failures >= 2 { late = true }
      progress = UpdateStatus(installed: build, phase: phase, isOverdue: late)
      return (late, notify ? progress.summary : nil)
    }

    /// The restart `attempt` ended: true when it is the one under way, which
    /// it no longer is; false for one replaced since.
    mutating func end(_ attempt: Int) -> Bool {
      guard self.attempt == attempt else { return false }
      self.attempt = nil
      return true
    }
  }

  private struct State {
    var wait: Wait?
    /// A look is under way, and another was asked for meanwhile.
    var checking = false
    var again = false
    /// Restart Now, for the build it was chosen for: the server's jobs are
    /// not waited for, nor the next try. Never for another build, so it is
    /// taken back when another is seen; and taken back by a refusal, as it
    /// is for the app as it was when chosen.
    var forced: BundleBuild?
    /// Restarts started, so that one's end is never taken for another's,
    /// whichever wait it was for.
    var attempts = 0
    /// Atelier is quitting: nothing more is run.
    var stopped = false
    var watcher: Task<Void, Never>?
  }

  private let mac: any Mac
  private let running: BundleBuild
  private let core: String
  private let team: String
  private let jobs: ServerJobs
  private let isCommandRunning: @Sendable () async -> Bool
  private let notices: Notices
  private let now: @Sendable () -> Date
  private let interval: Duration
  private let state = Mutex(State())
  /// Held while the restart is started, and set by `stop`, which takes it
  /// too: once `stop` returns, no restart starts.
  private let spawning = Mutex(false)
  private let log = Logger(subsystem: "com.elevenideas.Atelier", category: "updates")

  init(
    mac: any Mac, running: BundleBuild = BundleBuild(version: Build.version, build: Build.number),
    core: String = Build.core, team: String = Build.team, jobs: ServerJobs,
    isCommandRunning: @escaping @Sendable () async -> Bool, notices: Notices,
    now: @escaping @Sendable () -> Date = Date.init, interval: Duration = Updates.interval
  ) {
    self.mac = mac
    self.running = running
    self.core = core
    self.team = team
    self.jobs = jobs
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
  /// starts once this returns, so a quit is never undone by one. A restart
  /// being started this moment is waited for; it is quick.
  package func stop() {
    let watcher = state.withLock { state in
      state.stopped = true
      return state.watcher.take()
    }
    watcher?.cancel()
    spawning.withLock { $0 = true }
  }

  /// From the menu: restart as the installed build once no command runs,
  /// without waiting for the server's jobs, which the new app waits for
  /// before it reloads the server.
  public func restartNow() async {
    // The build the menu showed; before any look, the one on disk.
    let disk = mac.buildOnDisk
    state.withLock { $0.forced = $0.wait?.build ?? disk }
    await check()
  }

  /// What can be told without waiting, for `atelier doctor`: it reads
  /// the app on disk's Info.plist and nothing more, and starts nothing.
  /// While the watcher runs, a build not seen yet shows as starting, which
  /// it may for up to one `interval`, before its signature has been
  /// checked; the watcher's next look takes it from there.
  package func glance() {
    guard isEnabled, let disk = mac.buildOnDisk else { return }
    let at = now()
    state.withLock { state in
      guard !state.stopped, state.watcher != nil else { return }
      if disk == running {
        state.wait = nil
        state.forced = nil
      } else if state.wait?.build != disk {
        state.wait = begin(disk, at: at)
        if state.forced != disk { state.forced = nil }
      }
    }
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
    return Wait(build: build)
  }

  private func look() async {
    guard isEnabled, !state.withLock(\.stopped) else { return }
    // Halfway through a copy there may be nothing to read: as it was.
    guard let disk = mac.buildOnDisk else { return }
    guard disk != running else {
      // As after Homebrew reopened the app, or the update was put back.
      state.withLock { state in
        state.wait = nil
        state.forced = nil
      }
      return
    }
    let at = now()
    let (later, notice, vetted) = state.withLock { state -> (Bool, String?, Bool) in
      if state.wait?.build != disk {
        state.wait = begin(disk, at: at)
        // Restart Now is for the build it was chosen for, and no other.
        if state.forced != disk { state.forced = nil }
      }
      guard var wait = state.wait else { return (true, nil, false) }
      defer { state.wait = wait }
      guard state.forced != disk else { return (false, nil, wait.vetted) }
      if let next = wait.nextTry, at < next {
        // A restart under way is given its time, which still counts; but
        // not while the app is held up by its signature, which is not the
        // restart's doing.
        guard wait.vetted else { return (true, nil, false) }
        let (_, notice) = wait.advance(wait.progress.phase, .restart, at: at)
        return (true, notice, true)
      }
      if wait.tries >= Self.tries {
        // Tried as often as it tries by itself: overdue until Restart Now,
        // with nothing run meanwhile.
        wait.progress = UpdateStatus(
          installed: disk, phase: wait.progress.phase, isOverdue: true)
        return (true, nil, wait.vetted)
      }
      return (false, nil, wait.vetted)
    }
    if let notice { notices.post(notice) }
    // An app not vetted is checked at every look, whatever holds the restart
    // up, so neither a refusal nor a check that could not be made sticks;
    // a refusal unchanged is not read in full again. Once it passes, it
    // shows where the switch stands: past the tries, overdue, with Restart
    // Now, and nothing started by itself.
    if !vetted {
      guard await vet(disk, at: at), !later else { return }
    } else if later {
      return
    }
    // Advisory, for the menu's word: the real guard is the restart's own
    // quit, which Atelier refuses as busy while a command runs.
    if await isCommandRunning() {
      set(disk, .waitingForCommand, .command, at: at)
      return
    }
    if state.withLock({ $0.forced != disk }) {
      let answer = await jobs.ask()
      if answer != .unknown { heard(disk) }
      switch answer {
      case .running(let running) where !running.isEmpty:
        // Waited for until they end, however long: past the limit only a
        // notice, and Restart Now.
        set(disk, .waitingForJobs(running), .jobs, at: at)
        return
      case .unknown:
        // The server is there and cannot say: waited for as for jobs, until
        // it has said nothing for their limit in a row. The new app's
        // reload waits on regardless.
        guard set(disk, .waitingForJobs([]), .unanswered, at: at, quiet: true) == true else {
          return
        }
      case .running, .notConnected:
        // None, or no server to have any: restarting the app cuts none short.
        break
      }
    }
    // The one check that counts: the app as it is now, just before it runs.
    guard await vet(disk, at: at) else { return }
    let attempt = state.withLock { state -> (Int, Int)? in
      guard !state.stopped, var wait = state.wait, wait.build == disk else { return nil }
      guard state.forced == disk || wait.tries < Self.tries else { return nil }
      state.forced = nil
      state.attempts += 1
      wait.tries += 1
      wait.attempt = state.attempts
      wait.nextTry = at.addingTimeInterval(Self.grace * pow(2, Double(wait.tries - 1)))
      state.wait = wait
      return (state.attempts, wait.tries)
    }
    guard let (attempt, tries) = attempt else { return }
    // Started under the lock `stop` takes: after it, never.
    let outcome = spawning.withLock { stopped -> String?? in
      guard !stopped else { return .none }
      log.notice(
        "Restarting as Atelier \(disk.description, privacy: .public), try \(tries, privacy: .public)."
      )
      return .some(mac.restartAsAppOnDisk { [self] status in ended(disk, attempt, status) })
    }
    guard case .some(let failure) = outcome else { return }
    if let failure {
      log.error("Could not restart as the installed Atelier: \(failure, privacy: .public)")
      set(disk, .failed(failure), .restart, at: at, failed: true) { $0.end(attempt) }
    } else {
      // Unless it has ended already, as one that exits at once may have:
      // then its failure stands.
      set(disk, .restarting, .restart, at: at) { $0.attempt == attempt }
    }
  }

  /// Whether the app on disk is one to run. A refusal takes back Restart
  /// Now: a build written again is waited for as any is. A check that could
  /// not be made says nothing of the app, so Restart Now stands, and the
  /// next look checks again.
  private func vet(_ disk: BundleBuild, at: Date) async -> Bool {
    let problem = await mac.signingProblemOnDisk()
    let notice = state.withLock { state -> String? in
      guard var wait = state.wait, wait.build == disk else { return nil }
      defer { state.wait = wait }
      if problem?.isRefusal == true { state.forced = nil }
      return wait.vetted(problem, at: at)
    }
    if let notice { notices.post(notice) }
    return problem == nil
  }

  /// The server answered, whatever it said: a silence begins anew.
  private func heard(_ build: BundleBuild) {
    state.withLock { state in
      guard state.wait?.build == build else { return }
      state.wait?.clocks[.unanswered] = nil
    }
  }

  /// The restart `attempt`'s helper ended. This app is still here to
  /// be told, so it did not work, whatever it said; unless the app is
  /// quitting. An end that comes after another restart has started is that
  /// one's no longer, and changes nothing.
  private func ended(_ build: BundleBuild, _ attempt: Int, _ status: Int32) {
    guard !state.withLock(\.stopped) else { return }
    let why =
      status == 0
      ? "atelier mac restart ended with this Atelier still running"
      : "atelier mac restart exited with status \(status)"
    guard
      set(build, .failed(why), .restart, at: now(), failed: true, when: { $0.end(attempt) })
        != nil
    else { return }
    log.error("\(why, privacy: .public)")
  }

  /// Moves the wait for `build` on to `phase`, if it is still the wait and
  /// `when` holds of it, as it may change it; and leaves a notice, once,
  /// when its stage becomes overdue, unless `quiet`. Whether the stage is
  /// overdue; nil when nothing was changed.
  @discardableResult
  private func set(
    _ build: BundleBuild, _ phase: UpdateStatus.Phase, _ stage: Stage?, at: Date,
    failed: Bool = false, quiet: Bool = false, when: (inout Wait) -> Bool = { _ in true }
  ) -> Bool? {
    let changed = state.withLock { state -> (overdue: Bool, notice: String?)? in
      guard var wait = state.wait, wait.build == build, when(&wait) else { return nil }
      if failed { wait.failures += 1 }
      let result = wait.advance(phase, stage, at: at)
      state.wait = wait
      return result
    }
    if let notice = changed?.notice, !quiet { notices.post(notice) }
    return changed?.overdue
  }
}
