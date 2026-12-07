import Client
import Foundation
import MacOS
import Synchronization
import os

/// The `serverAgent` subject: the Atelier server the installed app runs
/// from inside itself. A released app carries a LaunchAgent, labeled
/// dev.atelier.server, that runs its own Contents/Helpers/atelier, and asks
/// macOS for it whenever it opens, so the server starts at every login,
/// shows in Login Items, and is replaced along with the app. A build that
/// carries none, as a development build does not, or that is not installed,
/// asks for nothing and leaves the server to whatever runs it.
///
/// `atelier server install` writes an agent with the same label on a Mac
/// without the app. launchd runs one service per label, so the two never
/// both run, but which one does would be left to chance. Atelier never
/// competes: while that agent is there it asks for nothing, and says how to
/// remove it, here and in `atelier-mac doctor`.
///
/// An upgrade replaces the server with the app. Homebrew takes the agent out
/// of launchd on the way and the new app, once open, has it loaded again;
/// mise replaces the app with both still running, and the new app, once
/// open, finds the server another build and restarts it.
public final class ServerAgent: Sendable {
  private struct State {
    /// Why the last request to macOS came to nothing, if it did.
    var failure: String?
    /// Whether this run restarted a server of another build already.
    var restarted = false
  }

  private let mac: any Mac
  private let state = Mutex(State())
  private let log = Logger(subsystem: "com.elevenideas.Atelier", category: "server-agent")

  init(mac: any Mac) {
    self.mac = mac
  }

  /// For the one running Atelier, as it starts: asks macOS to run the server
  /// from this app, unless macOS was asked before and launchd has it loaded,
  /// or the user switched it off in Login Items.
  package func begin() {
    guard mac.isInstalled, let status = mac.serverAgentStatus, mac.handWrittenServerAgent == nil
    else { return }
    let refusal: String?
    switch status {
    case .requiresApproval:
      // Switched off in Login Items, or awaiting approval: theirs to decide.
      return
    case .enabled:
      // Registered, and launchd has lost it, as when Homebrew took it out of
      // launchd for an upgrade, or the agent that held its label was
      // removed. A server launchd has loaded, from wherever, is left be.
      guard mac.loadedServerAgent() == nil else { return }
      refusal = mac.registerServerAgent(again: true)
    case .notRegistered, .notFound:
      refusal = mac.registerServerAgent(again: false)
    }
    state.withLock {
      $0.failure = refusal.map { "macOS did not take Atelier's server: \($0)" }
    }
  }

  /// The app is connected to a server of `version`. When that is not this
  /// app's build, and launchd runs it from this app, as after mise replaced
  /// the app with both running, it is restarted from the app as it is now.
  /// Only once a run, so a server that stays another build cannot keep
  /// restarting. True when it was asked to restart.
  @discardableResult
  package func connected(version: String) -> Bool {
    guard mac.isInstalled, mac.serverAgentStatus != nil, mac.handWrittenServerAgent == nil,
      !CoreVersion.matches(version, version: Build.version, build: Build.number),
      let loaded = mac.loadedServerAgent(), isThisApp(loaded)
    else { return false }
    let first = state.withLock { state in
      defer { state.restarted = true }
      return !state.restarted
    }
    guard first else { return false }
    if let refusal = mac.restartServerAgent() {
      log.error(
        "Could not restart the Atelier server of \(version, privacy: .public): \(refusal, privacy: .public)"
      )
    }
    return true
  }

  /// What macOS and launchd say now. Neither sends word of changes, so ask
  /// when it matters; this asks launchd.
  public func status() -> ServerAgentStatus {
    guard let status = mac.serverAgentStatus else {
      return ServerAgentStatus(.notCarried, other: nil, failure: nil)
    }
    if let handWritten = mac.handWrittenServerAgent {
      return ServerAgentStatus(.conflict, other: handWritten, failure: nil)
    }
    let loaded = mac.loadedServerAgent()
    // A failure is old news once macOS has the agent after all.
    if status == .requiresApproval || (status == .enabled && loaded != nil) {
      state.withLock { $0.failure = nil }
    }
    let failure = state.withLock(\.failure)
    switch status {
    case .enabled:
      guard let loaded else { return ServerAgentStatus(.notLoaded, other: nil, failure: failure) }
      return isThisApp(loaded)
        ? ServerAgentStatus(.enabled, other: nil, failure: nil)
        : ServerAgentStatus(.elsewhere, other: loaded.definition, failure: nil)
    case .requiresApproval: return ServerAgentStatus(.requiresApproval, other: nil, failure: nil)
    case .notRegistered: return ServerAgentStatus(.notRegistered, other: nil, failure: failure)
    case .notFound: return ServerAgentStatus(.notFound, other: nil, failure: failure)
    }
  }

  /// True when launchd loaded the server from the agent this app carries.
  /// The print not saying where from counts as this app's: the one other
  /// agent with the label, `atelier server install`'s, is checked for apart.
  private func isThisApp(_ loaded: LoadedServerAgent) -> Bool {
    guard let definition = loaded.definition else { return true }
    let carried = URL(filePath: mac.appPath)
      .appending(path: "Contents/Library/LaunchAgents/dev.atelier.server.plist")
    return URL(filePath: definition).resolvingSymlinksInPath().path
      == carried.resolvingSymlinksInPath().path
  }
}

public struct ServerAgentStatus: Equatable, Sendable {
  public enum Kind: String, Sendable {
    /// launchd runs the server from this app's agent.
    case enabled
    case requiresApproval, notRegistered, notFound
    /// Registered, and launchd has not loaded it.
    case notLoaded
    /// The agent `atelier server install` wrote holds the label.
    case conflict
    /// launchd runs the server from another app's agent.
    case elsewhere
    /// This build carries no server.
    case notCarried
  }

  public let kind: Kind
  /// The other agent's plist, for a conflict or a server run from elsewhere.
  public let other: String?
  /// Why the last request to macOS came to nothing, if it did.
  public let failure: String?

  init(_ kind: Kind, other: String?, failure: String?) {
    self.kind = kind
    self.other = other
    self.failure = failure
  }

  /// True when something stands between Atelier and running the server.
  public var needsAttention: Bool {
    kind != .enabled && kind != .notCarried
  }

  public var summary: String {
    let other = other ?? "another agent"
    return switch kind {
    case .enabled: "Atelier runs the Atelier server, now and at every login."
    case .requiresApproval: "Atelier runs the Atelier server once you allow it in Login Items."
    case .notRegistered: failure ?? "Atelier does not run the Atelier server."
    case .notFound: failure ?? "macOS cannot find the Atelier server in Atelier."
    case .notLoaded:
      failure ?? "macOS has Atelier's server, but launchd has not loaded it, so it is not running."
    case .conflict:
      "\(other), from an earlier atelier server install, holds the Atelier server's label, so Atelier does not run its own."
    case .elsewhere: "launchd runs the Atelier server from \(other), not from this Atelier."
    case .notCarried: "This build of Atelier does not carry the Atelier server."
    }
  }

  /// What to do about it; nil when there is nothing to do.
  public var advice: String? {
    switch kind {
    case .enabled, .notCarried: nil
    case .requiresApproval:
      "Allow Atelier under Login Items & Extensions in System Settings."
    case .notRegistered: "Open Atelier from the Applications folder, which asks macOS to run it."
    case .notFound: "Reinstall Atelier, then open it."
    case .notLoaded: "Run atelier-mac restart, which has it loaded again."
    case .conflict:
      "Remove it with atelier server uninstall --no-serve, then run atelier-mac restart."
    case .elsewhere: "Quit and remove the other Atelier, then run atelier-mac restart."
    }
  }
}
