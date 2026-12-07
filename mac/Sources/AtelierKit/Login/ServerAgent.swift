import Client
import Foundation
import MacOS
import Synchronization
import os

/// The `serverAgent` subject: the Atelier server a released app runs from a
/// LaunchAgent it carries, which it asks macOS for whenever it opens. See "On
/// a Mac with Atelier.app" in docs/operations.md. A build that carries none,
/// as a development build does not, or that is not installed, asks for
/// nothing and leaves the server to whatever runs it.
///
/// Everything here asks macOS or launchd and may wait on them, so it runs
/// off the main actor.
public final class ServerAgent: Sendable {
  private struct State {
    /// Why the last request to macOS came to nothing, if it did.
    var failure: String?
    /// Whether this run reloaded the agent for a server of another build.
    var reloadedForBuild = false
  }

  private let mac: any Mac
  /// The server's version this build carries; see `Build.core`.
  private let core: String
  private let state = Mutex(State())
  private let log = Logger(subsystem: "com.elevenideas.Atelier", category: "server-agent")

  init(mac: any Mac, core: String = Build.core) {
    self.mac = mac
    self.core = core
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

  /// The app is connected to a server of `version`. When that is not the
  /// build this app carries, as after mise replaced the app with both
  /// running, it reloads the agent, once a run, so the server runs from the
  /// app as it is now. True when it did.
  package func connected(version: String) async -> Bool {
    guard mac.isInstalled, !core.isEmpty, version != core,
      mac.serverAgentStatus == .enabled, !mac.hasInstalledServerAgent
    else { return false }
    let first = state.withLock { state in
      defer { state.reloadedForBuild = true }
      return !state.reloadedForBuild
    }
    guard first else { return false }
    log.notice("Reloading the Atelier server, which is \(version, privacy: .public)")
    await reload()
    return true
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
    case .notRegistered, .notLoaded: "Run atelier-mac restart, which asks macOS for it again."
    case .notFound: "Open Atelier from the Applications folder, then look again."
    case .blockedByInstalledAgent:
      "Run atelier server install, which removes it, then atelier-mac restart."
    }
  }
}
