import Foundation

/// What only the running app can say about itself, for `atelier doctor`. The
/// command adds what it can see from outside, and words the whole.
public struct AppReport: Codable, Equatable, Sendable {
  public struct Problem: Codable, Equatable, Sendable {
    public var location: String
    public var message: String

    public init(location: String, message: String) {
      self.location = location
      self.message = message
    }
  }

  public struct Login: Codable, Equatable, Sendable {
    /// One of enabled, requiresApproval, notRegistered, notFound.
    public var status: String
    /// True when something stands in the way; an item the user removed does not.
    public var needsAttention: Bool
    public var summary: String
    public var advice: String?

    public init(status: String, needsAttention: Bool, summary: String, advice: String?) {
      self.status = status
      self.needsAttention = needsAttention
      self.summary = summary
      self.advice = advice
    }
  }

  /// The Atelier server's LaunchAgent that the app carries, as macOS has it.
  public struct ServerAgent: Codable, Equatable, Sendable {
    /// One of enabled, requiresApproval, notRegistered, notFound, notLoaded,
    /// or blockedByInstalledAgent.
    public var status: String
    /// True when something stands between the app and running the server.
    public var needsAttention: Bool
    public var summary: String
    public var advice: String?

    public init(status: String, needsAttention: Bool, summary: String, advice: String?) {
      self.status = status
      self.needsAttention = needsAttention
      self.summary = summary
      self.advice = advice
    }
  }

  /// Whether macOS keeps the Spaces in the order Atelier goes by.
  public struct SpaceOrder: Codable, Equatable, Sendable {
    /// True while "Automatically rearrange Spaces based on most recent use"
    /// is on, which Atelier requires off.
    public var rearrangesByUse: Bool
    public var summary: String
    public var advice: String?

    public init(rearrangesByUse: Bool, summary: String, advice: String?) {
      self.rearrangesByUse = rearrangesByUse
      self.summary = summary
      self.advice = advice
    }
  }

  /// Finishing an update: the app restarting as the build installed under
  /// it, or the server waiting to be reloaded as the app's build.
  public struct Update: Codable, Equatable, Sendable {
    /// The installed app's version and build it restarts as. Both are nil
    /// when the app is the installed build already and only the server is
    /// left to reload as it: then the app's own version and build are the
    /// target.
    public var version: String?
    public var build: String?
    /// What it is doing or waiting for, in words.
    public var summary: String
    /// True while it goes on by itself, so a mismatch of builds is expected
    /// for now; false once it has waited past its limit or will not go on.
    public var inProgress: Bool

    public init(version: String?, build: String?, summary: String, inProgress: Bool) {
      self.version = version
      self.build = build
      self.summary = summary
      self.inProgress = inProgress
    }
  }

  public var version: String
  public var build: String
  /// The bundled Atelier Core version compiled into the running app, or nil
  /// from a build that carries none or predates this field.
  public var core: String?
  /// Where the running app is on disk.
  public var path: String
  /// Kept for older helpers. Older apps checked only for access to any app.
  public var hasAccessibility: Bool
  public var permission: WorkspacePermission?
  public var login: Login
  /// Nil from a build that carries no server, or one from before this was
  /// reported.
  public var server: ServerAgent?
  /// Nil from a build from before this was reported.
  public var spaceOrder: SpaceOrder?
  public var configurationFile: String?
  public var configurationProblems: [Problem]
  /// Nil when no update is being finished, or from a build from before this
  /// was reported.
  public var update: Update?

  public init(
    version: String, build: String, core: String? = nil, path: String, hasAccessibility: Bool,
    permission: WorkspacePermission? = nil, login: Login, server: ServerAgent? = nil,
    spaceOrder: SpaceOrder? = nil, configurationFile: String?,
    configurationProblems: [Problem], update: Update? = nil
  ) {
    self.version = version
    self.build = build
    self.core = core
    self.path = path
    self.hasAccessibility = hasAccessibility
    self.permission = permission
    self.login = login
    self.server = server
    self.spaceOrder = spaceOrder
    self.configurationFile = configurationFile
    self.configurationProblems = configurationProblems
    self.update = update
  }
}
