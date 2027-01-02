import Client
import Foundation
import MacOS
import ServerLink
import os

/// The native subjects used by the interface, shortcuts and Mac provider.
public struct Atelier: Sendable {
  public let windows: Windows
  public let spaces: Spaces
  public let desktops: Desktops
  public let holds: Holds
  public let permissions: Permissions
  public let login: Login
  /// Whether macOS keeps the Spaces in the order Atelier goes by.
  public let spaceOrder: SpaceOrder
  /// The Atelier server this app runs from inside itself.
  public let serverAgent: ServerAgent
  /// Finishing an update installed under the running app.
  public let updates: Updates
  public let config: Config
  public let leader: Leader
  public let notices: Notices
  /// The other Atelier servers on the tailnet, as the server on this Mac
  /// follows them; without `serverLink`, never connected.
  public let fleet: Fleet
  let runner: CommandRunner
  /// The link to the Atelier server, in the one running app only.
  let serverLink: ServerLink?

  /// `stateFolder` is where the window lists are kept between runs; without
  /// one they are not kept. `configFile` is the user's file; without one the
  /// defaults are all there is. `serverLink` is stopped before quitting.
  /// `core` is the server's version this build carries, `team` the team
  /// an update must be signed by, and `serverJobs` what the server is
  /// running, over `serverLink` unless given.
  package init(
    mac: any Mac, stateFolder: URL? = nil, configFile: URL? = nil, patience: Patience = Patience(),
    serverLink: ServerLink? = nil, core: String = Build.core, team: String = Build.team,
    serverJobs: ServerJobs? = nil,
    focusApp: (@Sendable (String) async throws(AtelierError) -> Outcome)? = nil,
    setup: (@Sendable () async throws(AtelierError) -> Outcome)? = nil
  ) {
    self.serverLink = serverLink
    fleet = Fleet(link: serverLink)
    let workspace = Workspace(mac: mac, stateFolder: stateFolder, patience: patience)
    let store = ConfigStore(mac: mac, file: configFile)
    windows = Windows(workspace: workspace)
    spaces = Spaces(workspace: workspace)
    holds = Holds(mac: mac, config: store)
    desktops = Desktops(workspace: workspace)
    permissions = Permissions(mac: mac)
    login = Login(mac: mac, stateFolder: stateFolder)
    spaceOrder = SpaceOrder(mac: mac)
    config = Config(store: store, workspace: workspace)
    notices = Notices()
    let jobs = serverJobs ?? ServerJobs(link: serverLink)
    serverAgent = ServerAgent(mac: mac, core: core, jobs: jobs, notices: notices)
    updates = Updates(
      mac: mac, core: core, team: team, jobs: jobs, isCommandRunning: { await workspace.isBusy },
      notices: notices)
    runner = CommandRunner(
      mac: mac, workspace: workspace, windows: windows, spaces: spaces, desktops: desktops,
      config: config, notices: notices, focusApp: focusApp, setup: setup)
    leader = Leader(
      session: LeaderSession(mac: mac, workspace: workspace, store: store, runner: runner))
    Task { await workspace.watch() }
    let atelier = self
    Task {
      // Each press on its own, so one during a slow command is refused as
      // busy rather than run later against another Desktop.
      for await chord in mac.hotKeyPresses() { Task { await atelier.pressed(chord) } }
    }
  }

  /// This build, as shown to a person: 0.3.0 (112).
  public static let build = Build.description

  /// Kept as `config-next.toml` rather than `config.toml` so older draft
  /// `config.toml` files are not parsed as this format; do not rename without
  /// an explicit migration.
  static let configFileName = "config-next.toml"

  /// The file `ATELIER_CONFIG` names, or the one in `home`'s `.config/atelier`.
  /// An empty `ATELIER_CONFIG` is no setting, and a leading `~` stands for
  /// `home`, as launchd, which starts the app, does not expand it.
  static func configFile(environment: [String: String], home: URL) -> URL {
    guard let named = environment["ATELIER_CONFIG"], !named.isEmpty else {
      return home.appending(path: ".config/atelier/\(configFileName)")
    }
    if named == "~" { return home }
    if named.hasPrefix("~/") { return home.appending(path: String(named.dropFirst(2))) }
    return URL(filePath: named)
  }

  /// Atelier on the real Mac, with its private lifecycle socket and provider.
  /// Throws `Server.StartError.alreadyRunning` when another Atelier has the job.
  /// `ATELIER_CONFIG` in the environment names another file, for trying a
  /// configuration without touching one's own.
  public static func live() throws -> Atelier {
    let configFile = Self.configFile(
      environment: ProcessInfo.processInfo.environment,
      home: FileManager.default.homeDirectoryForCurrentUser)
    let mac = try LiveMac()
    let link = ServerLink()
    let atelier = Atelier(
      mac: mac,
      stateFolder: URL(filePath: Socket.defaultPath).deletingLastPathComponent(),
      configFile: configFile, serverLink: link)
    try Server.start {
      await atelier.reply(to: $0)
    } afterReply: { request, reply, delivered in
      guard reply.ok, request.name == "quit", request.arguments.isEmpty else {
        return
      }
      // Asked to quit and agreed. With the answer delivered, now is the time.
      // An asker that never heard back will say Atelier could not be asked,
      // and must find it still running, so closing is taken back.
      if delivered { mac.terminate() } else { Task { await atelier.runner.reopen() } }
    }
    // Homebrew unlinks the previous cask. A mise replacement can leave
    // the old link until this first launch, even when setup is not rerun.
    if !Build.core.isEmpty, Bundle.main.bundleURL.path == "/Applications/Atelier.app" {
      do {
        try InstalledBuild.retirePublicLink(
          in: URL(filePath: "/opt/homebrew/bin", directoryHint: .isDirectory),
          app: Bundle.main.bundleURL)
      } catch {
        atelier.notices.post("Could not remove the previous command link. Run atelier setup.")
      }
    }
    // Only the one running Atelier has a first launch, and runs the server.
    atelier.login.begin()
    // It waits on macOS and launchd, which app launch must not.
    let serverAgent = atelier.serverAgent
    Task.detached { await serverAgent.begin() }
    // And only it finishes an update installed under it, by restarting.
    atelier.updates.start()
    // And only it offers mac.* to the Atelier server, for as long as it runs.
    // The server forgets the namespace and the fleet subscription when a
    // connection ends, so each one registers and subscribes again.
    let notifier = LiveNotifier()
    // macOS asks the person now, so no mac.notify call waits on their answer.
    notifier.requestAuthorization()
    let provider = MacProvider(atelier: atelier, notifier: notifier)
    let log = Logger(subsystem: "com.elevenideas.Atelier", category: "server-link")
    link.start { method, params in
      await provider.answer(method, params)
    } onConnect: { link in
      // A server of another build than the one this app carries, as after an
      // upgrade that left it running, is reloaded from the app once it runs
      // no job, which may take a while: the connection goes on meanwhile, and
      // the next one is to the new server.
      let status = try? await link.call("server.status")
      if case .string(let version)? = status?["atelier_version"]
      {
        serverAgent.follow(version: version)
      }
      do throws(RPCError) {
        let doc = try await link.call("help.method", params: ["method": "provider.register"])
        let registration = try MacProvider.registration(for: status, method: doc)
        _ = try await link.call("provider.register", params: registration)
      } catch {
        // The connection is gone, so it ends here and the next one tries again.
        if error.code == .unavailable { throw error }
        // Refused: no mac.* on this connection, and the fleet is still worth following.
        let why = error.message
        atelier.notices.post("Mac commands unavailable. " + why)
        log.error("The Atelier server refused mac.*: \(why, privacy: .public)")
      }
      // Never throws: a server without a fleet still takes mac.* calls.
      await atelier.fleet.connected()
    } onNotification: { method, params in
      atelier.fleet.received(method, params)
    } onDisconnect: {
      atelier.fleet.disconnected()
      serverAgent.disconnected()
    }
    return atelier
  }

  /// A global shortcut was pressed: its command runs, or the leader opens,
  /// and a failure is a notice.
  private func pressed(_ chord: Chord) async {
    let current = await config.store.current
    do {
      if chord == current.leader.chord {
        _ = try await leader.open()
      } else if let command = current.global[chord] {
        _ = try await perform(command)
      }
    } catch {
      notices.post(error.message)
    }
  }
}

extension Atelier {
  /// Whether the setup window opens by itself at launch: on the installed
  /// app's first launch, and while something Atelier requires of macOS is
  /// missing, which nothing else would say at launch. An item the user took
  /// out of Login Items is their choice, and waits for Setup to be opened.
  public var needsSetupAtLaunch: Bool {
    login.isFirstLaunch || !permissions.hasFullAccess || spaceOrder.status().rearrangesByUse
  }
}
