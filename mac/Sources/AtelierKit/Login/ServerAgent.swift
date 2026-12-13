import Client
import Foundation
import MacOS
import Synchronization
import os

/// The `serverAgent` subject: the Atelier server a released app runs from a
/// LaunchAgent it carries, which it asks macOS for whenever it opens. See "On
/// a Mac with Atelier.app" in docs/setup.md. A build that carries none,
/// as a development build does not, or that is not installed, asks for
/// nothing and leaves the server to whatever runs it.
///
/// Everything here asks macOS or launchd and may wait on them, so it runs
/// off the main actor.
public final class ServerAgent: Sendable {
  private struct State {
    /// Why the last request to macOS came to nothing, if it did.
    var failure: String?
    /// Whether this run reloaded the agent for a server of another build,
    /// or is waiting to.
    var reloadedForBuild = false
    /// The version of the server the app is connected to, while it is.
    var running: String?
    /// The wait for the server's jobs before a reload, while there is one.
    var wait: JobWait?
    /// The jobs it waits for; nil while they cannot be known.
    var waitingFor: [String]?
    var overdue = false
    /// Changes with each connection's end, which ends a wait begun before it.
    var generation = 0
    /// Atelier is quitting: no reload from now on.
    var stopped = false
    var follower: Task<Void, Never>?
  }

  /// How a reload waits for the server's jobs.
  package struct Waiting: Sendable {
    /// Between askings.
    package var interval = Duration.seconds(10)
    package var now: @Sendable () -> Date = Date.init
    /// Cancellable: a quit or the connection's end does not wait it out.
    package var sleep: @Sendable (Duration) async -> Void = { try? await Task.sleep(for: $0) }

    package init() {}
  }

  private let mac: any Mac
  /// The server's version this build carries; see `Build.core`.
  private let core: String
  private let jobs: ServerJobs
  private let notices: Notices?
  private let waiting: Waiting
  private let state = Mutex(State())
  private let log = Logger(subsystem: "com.elevenideas.Atelier", category: "server-agent")

  init(
    mac: any Mac, core: String = Build.core, jobs: ServerJobs = ServerJobs { [] },
    notices: Notices? = nil, waiting: Waiting = Waiting()
  ) {
    self.mac = mac
    self.core = core
    self.jobs = jobs
    self.notices = notices
    self.waiting = waiting
  }

  /// For the one running Atelier, as it starts: has launchd load the agent,
  /// unless it has it loaded already or the user switched it off in Login
  /// Items. Homebrew takes it out of launchd on an upgrade, so the new app
  /// finds it registered and not loaded.
  package func begin() async {
    guard mac.isInstalled, let status = mac.serverAgentStatus else { return }
    guard !mac.hasInstalledServerAgent else {
      // launchd runs one agent per label; this one is install's to remove.
      log.notice(
        "Not running the Atelier server while ~/Library/LaunchAgents/\(BundledServer.label, privacy: .public).plist holds its label; atelier server install removes it."
      )
      return
    }
    switch status {
    case .requiresApproval: return
    case .enabled where mac.isServerAgentLoaded: return
    case .enabled, .notRegistered, .notFound: await reload()
    }
  }

  /// The app is connected to a server of `version`: `connected`, in a task
  /// of the agent's own, which the connection's end and `stop` cancel while
  /// it waits, so the connection does not wait on it. From the
  /// connection's `onConnect`, which the link cancels before it reports the
  /// connection's end: so a late call cannot bring back what that end cleared.
  package func follow(version: String) {
    guard let generation = attach(version) else { return }
    let follower = Task { [self] in _ = await connected(version: version, generation: generation) }
    let previous = state.withLock { state -> Task<Void, Never>? in
      // Ended meanwhile: this one is not to run at all.
      guard !state.stopped, state.generation == generation else { return follower }
      defer { state.follower = follower }
      return state.follower
    }
    previous?.cancel()
  }

  /// The app is connected to a server of `version`. When that is not the
  /// build this app carries, as after an update replaced the app with both
  /// running, it reloads the agent, once a run, so the server runs from the
  /// app as it is now: once the server is known to run no job, which a
  /// reload would cut short. An answer it cannot get is no answer, and it
  /// asks again. Past `JobWait.limit` it leaves a notice and waits on. The
  /// connection's end, a quit, or cancellation ends the wait with no reload,
  /// and the next connection decides afresh. Once it has claimed the reload,
  /// nothing cancels it. True when it reloaded.
  package func connected(version: String) async -> Bool {
    guard let generation = attach(version) else { return false }
    return await connected(version: version, generation: generation)
  }

  /// Notes the connection's server, unless Atelier is quitting or the
  /// connection has ended already; its generation.
  private func attach(_ version: String) -> Int? {
    state.withLock { state in
      guard !state.stopped, !Task.isCancelled else { return nil }
      state.running = version
      return state.generation
    }
  }

  private enum Step {
    case abandon, done, reload
    case wait(notify: Bool)
  }

  private func connected(version: String, generation: Int) async -> Bool {
    guard mac.isInstalled, !core.isEmpty, version != core,
      mac.serverAgentStatus == .enabled, !mac.hasInstalledServerAgent
    else { return false }
    /// Still this wait's to decide: the connection it began on, no quit,
    /// not cancelled. Asked under the lock, with every change it guards.
    func live(_ state: State) -> Bool {
      !Task.isCancelled && !state.stopped && state.generation == generation
    }
    let started = state.withLock { state in
      guard live(state), !state.reloadedForBuild else { return false }
      state.reloadedForBuild = true
      state.wait = JobWait(since: waiting.now())
      return true
    }
    guard started else { return false }
    while true {
      let running = await jobs.running()
      let step = state.withLock { state -> Step in
        guard live(state) else { return .abandon }
        // Reloaded by someone else meanwhile, as by atelier service restart.
        if state.running == core {
          clearWait(&state)
          return .done
        }
        if running?.isEmpty == true {
          // Claimed: from here nothing cancels it, nor waits on it.
          clearWait(&state)
          state.follower = nil
          return .reload
        }
        state.waitingFor = running
        let (overdue, notify) = state.wait?.step(at: waiting.now()) ?? (false, false)
        state.overdue = overdue
        return .wait(notify: notify)
      }
      switch step {
      case .abandon:
        abandon(generation)
        return false
      case .done:
        return false
      case .reload:
        log.notice("Reloading the Atelier server, which is \(version, privacy: .public)")
        // Apart from this task: cancelling it must not cut the reload's own
        // pauses between tries short and leave the agent unregistered.
        await Task.detached { [self] in await reload() }.value
        return true
      case .wait(let notify):
        if notify {
          let what =
            running.map { "once its jobs are done: \($0.joined(separator: ", "))" }
            ?? "once it can tell that no job is running"
          notices?.post(
            "The Atelier server is \(version), and this Atelier carries \(core). It is reloaded \(what)."
          )
        }
        await waiting.sleep(waiting.interval)
      }
    }
  }

  private func clearWait(_ state: inout State) {
    state.wait = nil
    state.waitingFor = nil
    state.overdue = false
  }

  /// A wait that ended with no reload, however it ended: the next
  /// connection decides afresh, unless another connection's wait has taken
  /// over since.
  private func abandon(_ generation: Int) {
    state.withLock { state in
      guard state.generation == generation, state.wait != nil else { return }
      state.reloadedForBuild = false
      clearWait(&state)
    }
  }

  /// The connection to the server ended: a wait for its jobs ends with it,
  /// and the next connection decides afresh.
  package func disconnected() {
    let follower = state.withLock { state in
      state.running = nil
      state.generation += 1
      return abandonWait(&state)
    }
    follower?.cancel()
  }

  /// Atelier is quitting: no reload from now on.
  package func stop() {
    let follower = state.withLock { state in
      state.stopped = true
      return abandonWait(&state)
    }
    follower?.cancel()
  }

  /// Ends a wait for the server's jobs, if one is under way, and gives the
  /// task to cancel. A reload already claimed has no wait and no follower,
  /// so it is let finish: the server stopping is what ends the connection
  /// then, and an agent left unregistered would leave no server at all.
  private func abandonWait(_ state: inout State) -> Task<Void, Never>? {
    guard state.wait != nil else { return nil }
    state.reloadedForBuild = false
    clearWait(&state)
    return state.follower.take()
  }

  /// The running server's version against the one this build carries, as
  /// the menu shows it.
  public var versionText: String {
    let running = state.withLock(\.running)
    guard !core.isEmpty else {
      return running.map { "Server \($0) running, none included" } ?? "No server included"
    }
    guard let running else { return "Server \(core) included, not connected" }
    return running == core ? "Server \(core)" : "Server \(running) running, \(core) included"
  }

  /// While a reload for this build waits, what it waits for, for the menu
  /// and doctor.
  public var pendingReload: PendingReload? {
    state.withLock { state in
      state.wait.map { _ in
        PendingReload(jobs: state.waitingFor, isOverdue: state.overdue, core: core)
      }
    }
  }

  private func reload() async {
    let failure = await mac.reloadServerAgent()
    if let failure {
      log.error("macOS did not take Atelier's server: \(failure, privacy: .public)")
    }
    state.withLock { $0.failure = failure.map { "macOS did not take Atelier's server: \($0)" } }
  }

  /// What macOS and launchd say now; nil for a build that carries no server.
  /// Neither sends word of changes, so ask when it matters.
  public func status() -> ServerAgentStatus? {
    guard let status = mac.serverAgentStatus else { return nil }
    // Whatever launchd has under the label then may well be that agent.
    if mac.hasInstalledServerAgent { return ServerAgentStatus(.blockedByInstalledAgent) }
    let loaded = status == .enabled && mac.isServerAgentLoaded
    // A failure is old news once launchd has the agent after all.
    if loaded || status == .requiresApproval { state.withLock { $0.failure = nil } }
    return ServerAgentStatus(status, loaded: loaded, failure: state.withLock(\.failure))
  }
}

/// A reload of the server as the build this app carries, waiting for the
/// server's jobs, which it never cuts short.
public struct PendingReload: Equatable, Sendable {
  /// The jobs it waits for, as "job_id (kind)"; nil while they cannot be known.
  public let jobs: [String]?
  /// True once it has waited past `JobWait.limit`; it waits on all the same.
  public let isOverdue: Bool
  /// The server's version it reloads as, the one this app carries.
  public let core: String

  package init(jobs: [String]?, isOverdue: Bool, core: String) {
    self.jobs = jobs
    self.isOverdue = isOverdue
    self.core = core
  }

  /// What it waits for, as a person reads it.
  public var summary: String {
    let what =
      jobs.map { "once its jobs are done: \($0.joined(separator: ", "))" }
      ?? "once it can tell that no job is running"
    guard isOverdue else { return "The Atelier server is reloaded as \(core) \(what)." }
    return
      "The Atelier server has waited over \(Int(JobWait.limit / 60)) minutes to be reloaded as \(core), and is reloaded \(what). It waits on rather than cut one short."
  }
}

public struct ServerAgentStatus: Equatable, Sendable {
  public enum Kind: String, Sendable {
    case enabled, requiresApproval, notRegistered, notFound
    /// Registered, and launchd has not loaded it, so the server is not running.
    case notLoaded
    /// The agent an earlier `atelier server install` wrote holds the label,
    /// so Atelier registers nothing.
    case blockedByInstalledAgent
  }

  public let kind: Kind
  /// Why the last request to macOS came to nothing, if it did.
  public let failure: String?

  init(_ status: LoginItemStatus, loaded: Bool, failure: String?) {
    kind =
      switch status {
      case .enabled: loaded ? .enabled : .notLoaded
      case .requiresApproval: .requiresApproval
      case .notRegistered: .notRegistered
      case .notFound: .notFound
      }
    self.failure = failure
  }

  init(_ kind: Kind) {
    self.kind = kind
    failure = nil
  }

  /// True when something stands between Atelier and running the server.
  public var needsAttention: Bool { kind != .enabled }

  public var summary: String {
    switch kind {
    case .enabled: "Atelier runs the Atelier server, now and at every login."
    case .requiresApproval: "Atelier runs the Atelier server once you allow it in Login Items."
    case .notRegistered: failure ?? "Atelier does not run the Atelier server."
    case .notFound: failure ?? "macOS cannot find the Atelier server in Atelier."
    case .notLoaded: failure ?? "launchd has not loaded the Atelier server, so it is not running."
    case .blockedByInstalledAgent:
      "An agent from an earlier atelier server install, in ~/Library/LaunchAgents, holds the Atelier server's label, so Atelier does not run its own."
    }
  }

  /// What to do about it; nil when there is nothing to do.
  public var advice: String? {
    switch kind {
    case .enabled: nil
    case .requiresApproval: "Allow Atelier under Login Items & Extensions in System Settings."
    case .notRegistered, .notLoaded: "Run atelier mac restart, which asks macOS for it again."
    case .notFound: "Open Atelier from the Applications folder, then look again."
    case .blockedByInstalledAgent:
      "Run atelier server install, which removes it, then atelier mac restart."
    }
  }
}
