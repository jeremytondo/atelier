import Foundation
import MacOS

/// The `config` subject: the file at `~/.config/atelier/config-next.toml`, what is
/// in effect, and reloading. Atelier reads the file when it starts and when
/// asked, never on its own; a file that cannot be read leaves the last good
/// configuration in effect, or the defaults at startup, with the problem on
/// record until a reload succeeds.
public struct Config: Sendable {
  let store: ConfigStore
  private let workspace: Workspace
  /// The file being read and put into effect at startup. Every question
  /// waits for it, so nothing sees the moment before the file applied.
  private let installation: Task<Void, Never>

  init(store: ConfigStore, workspace: Workspace) {
    self.store = store
    self.workspace = workspace
    installation = Task { await store.start() }
  }

  /// `config show`: what is in effect.
  public func show() async -> ConfigReport {
    await installation.value
    return await store.report()
  }

  /// `config check`: what the file says now, without applying it.
  public func check() async -> ConfigReport {
    await installation.value
    return await store.check()
  }

  /// The file Atelier reads, whether or not it is there, as `config path`
  /// prints it; nil when this Atelier has none. Looking never creates or
  /// changes anything.
  public var file: URL? { store.file }

  /// `config init`: writes a commented starting point, and the folders it
  /// goes in, when there is no file. A file already there is left as it is.
  public func initialize() async throws(AtelierError) -> Outcome {
    try await workspace.runCommand { () async throws(AtelierError) in
      await installation.value
      return try await store.initialize()
    }
  }

  /// `config reload`: reads the file and puts it into effect, every binding
  /// at once. Fails, changing nothing, when the file cannot be read.
  public func reload() async throws(AtelierError) -> ReloadResult {
    try await workspace.runCommand { () async throws(AtelierError) in
      await installation.value
      return try await store.reload()
    }
  }

  /// The theme in effect.
  public func theme() async -> Theme {
    await installation.value
    return await store.current.theme
  }

  /// The problems in effect, until a reload without them.
  public func problems() async -> [Problem] {
    await installation.value
    return await store.problems
  }

  /// Yields after the configuration in effect, or its problems, changed.
  public func changes() async -> AsyncStream<Void> {
    await installation.value
    return await store.changes()
  }

  /// Waits for the configuration read at startup to be in effect.
  package func ready() async {
    await installation.value
  }
}

public struct ReloadResult: Equatable, Sendable {
  public let outcome: Outcome
  public let problems: [Problem]
}

/// The configuration and its bindings are replaced together: the shortcuts
/// registered with macOS are always exactly those of `current`.
actor ConfigStore {
  let mac: any Mac
  nonisolated let file: URL?
  private(set) var current: Configuration
  /// Why the file was last refused, until a reload reads it.
  private(set) var rejection: Problem?
  /// While a configuration is being put into effect; a second reload then
  /// would interleave with it.
  private var isApplying = false
  /// Counts the changes announced, so a reader of `changes()` can tell
  /// whether what it read came before or after the latest one.
  private(set) var revision = 0
  private var listeners: [UUID: AsyncStream<Void>.Continuation] = [:]

  private let workspace: Workspace
  private let placement: AppPlacement
  private var placementProblems: [Problem] = []

  init(mac: any Mac, file: URL?, workspace: Workspace) {
    self.workspace = workspace
    placement = AppPlacement(mac: mac)
    self.mac = mac
    self.file = file
    current = Keymap.resolve(Overrides())
  }

  var problems: [Problem] {
    current.problems + (rejection.map { [$0] } ?? [])
  }

  func changes() -> AsyncStream<Void> {
    let (stream, continuation) = AsyncStream.makeStream(
      of: Void.self, bufferingPolicy: .bufferingNewest(1))
    let id = UUID()
    listeners[id] = continuation
    continuation.onTermination = { [weak self] _ in
      Task { await self?.removeListener(id) }
    }
    return stream
  }

  private func removeListener(_ id: UUID) {
    listeners[id] = nil
  }

  /// Puts the file into effect at startup; the defaults when it is refused.
  func start() async {
    let loaded = await load()
    rejection = loaded.rejection
    await apply(loaded.configuration)
  }

  func report() -> ConfigReport {
    ConfigReport(file: file, configuration: current, rejection: rejection)
  }

  func check() async -> ConfigReport {
    var loaded = await load()
    let settings = loaded.configuration.navigation
    let live = await workspace.namedSpaces()
    loaded.configuration.problems += placement.check(settings.rules) {
      live[$0]?.compactMap(\.uuid) ?? []
    }
    return ConfigReport(
      file: file, configuration: loaded.configuration, rejection: loaded.rejection)
  }

  func reload() async throws(AtelierError) -> ReloadResult {
    guard !isApplying else { throw .busy }
    let loaded = await load()
    if let rejection = loaded.rejection {
      self.rejection = rejection
      announce()
      throw .refused(
        "The configuration was not reloaded, so the previous one stays in effect. \(rejection.text)"
      )
    }
    let before = (current, rejection)
    rejection = nil
    await apply(loaded.configuration)
    return ReloadResult(
      outcome: before == (current, rejection) ? .unchanged : .changed, problems: current.problems)
  }

  static let noFile = AtelierError.unsupported("This Atelier has no configuration file.")

  /// Never writes over a file: one there already, even one that appears
  /// while this runs, is left as it is.
  func initialize() throws(AtelierError) -> Outcome {
    guard let file else { throw Self.noFile }
    guard !FileManager.default.fileExists(atPath: file.path) else { return .unchanged }
    do {
      try FileManager.default.createDirectory(
        at: file.deletingLastPathComponent(), withIntermediateDirectories: true)
      try Data(Defaults.fileTemplate.utf8).write(to: file, options: .withoutOverwriting)
    } catch {
      throw .failed("Could not create \(file.path): \(error.localizedDescription)")
    }
    return .changed
  }

  private struct Loaded {
    var configuration: Configuration
    var rejection: Problem?
  }

  /// Reads and resolves the file. No file is the defaults; a file that
  /// cannot be read or parsed is the defaults with the rejection.
  private func load() async -> Loaded {
    let defaults = Keymap.resolve(Overrides())
    guard let file, FileManager.default.fileExists(atPath: file.path) else {
      return Loaded(configuration: defaults)
    }
    let text: String
    do {
      text = try String(contentsOf: file, encoding: .utf8)
    } catch {
      return Loaded(
        configuration: defaults,
        rejection: Problem(
          location: "file", message: "could not be read: \(error.localizedDescription)"))
    }
    switch Overrides.parse(text) {
    case .success(let overrides):
      var configuration = Keymap.resolve(overrides)
      let settings = configuration.navigation
      let unchecked = settings.apps.filter { $0.desktop == nil }.map(\.name) + settings.launches
      let assigned = Set(settings.rules.map(\.app))
      for name in Set(unchecked).subtracting(assigned).sorted()
      where NavigationSettings.resolve(name, mac: mac) == nil {
        configuration.problems.append(
          Problem(
            location: "app \(name)",
            message: "App not found. Check the name or bundle ID and reload."))
      }
      return Loaded(configuration: configuration)
    case .failure(let problem):
      return Loaded(configuration: defaults, rejection: problem)
    }
  }

  /// Registers the configuration's shortcuts in place of the current ones. A
  /// shortcut macOS refuses is left out, with the reason on record. The new
  /// configuration is current before macOS is asked, so a press that arrives
  /// while the shortcuts change runs the new command for its chord or nothing.
  private func apply(_ configuration: Configuration) async {
    isApplying = true
    defer { isApplying = false }
    current = configuration
    placementProblems = []
    _ = await refreshPlacement()
    let chords = Array(configuration.global.keys) + (configuration.leader.chord.map { [$0] } ?? [])
    let refused = await mac.registerHotKeys(chords)
    for (chord, reason) in refused.sorted(by: { KeyGrammar.text($0.key) < KeyGrammar.text($1.key) })
    {
      if chord == current.leader.chord {
        current.problems.append(Problem(location: "leader key", message: reason))
        current.leader.chord = nil
      } else {
        current.problems.append(
          Problem(location: "shortcut \(KeyGrammar.describe(chord))", message: reason))
        current.global[chord] = nil
      }
    }
    announce()
  }

  /// The configuration in effect and the revision it belongs to, read together.
  func currentRevision() -> (configuration: Configuration, revision: Int) {
    (current, revision)
  }

  func removeAssignments() {
    _ = placement.apply([]) { _ in [] }
  }

  func refreshPlacement() async -> (live: [String: [Space]], problems: [Problem]) {
    let live = await workspace.namedSpaces()
    let problems = placement.apply(current.navigation.rules) { live[$0]?.compactMap(\.uuid) ?? [] }
    if problems != placementProblems {
      current.problems.removeAll { placementProblems.contains($0) }
      current.problems += problems
      placementProblems = problems
      if !isApplying { announce() }
    }
    return (live, problems)
  }

  private func announce() {
    revision += 1
    for listener in listeners.values { listener.yield() }
  }
}
