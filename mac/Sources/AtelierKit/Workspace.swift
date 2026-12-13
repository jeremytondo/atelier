import Foundation
import MacOS
import os

/// How long commands wait for macOS to show what was asked of it.
package struct Patience: Sendable {
  /// Between looks.
  package var interval = Duration.milliseconds(10)
  /// For a Space to become the current one, animation included.
  package var transition = Duration.seconds(3)
  /// For a created, moved, or deleted Desktop to show in the list of Spaces.
  package var confirmation = Duration.seconds(1)
  /// For a raised window to take the keyboard.
  package var focus = Duration.seconds(1)
  /// For a launched app to show a window.
  package var launch = Duration.seconds(4)

  package init() {}
}

/// The state behind every subject: the window lists, the one-command-at-a-time
/// rule, and who is listening for changes. Everything that reads or changes
/// the lists goes through `observe`, so they are only ever brought up to date
/// by a census newer than the last one used.
actor Workspace {
  enum Change: Sendable {
    case windows, spaces
    /// A command that chooses a Space to go to was invoked.
    case selection
  }

  /// One census, and where the keyboard was when it was taken.
  struct Observation: Sendable {
    let snapshot: Snapshot
    let focus: Focus
    /// The display and Space receiving keyboard input.
    let display: DisplaySpaces
    let space: Space

    /// The listed window with the keyboard, if any.
    func focusedWindow(in list: [WindowIdentity]) -> WindowIdentity? {
      list.first { $0.app == focus.app && $0.id == focus.window }
    }
  }

  let mac: any Mac
  let patience: Patience
  private(set) var lists = WindowLists()
  var quickApp = QuickAppState()
  private var file: WindowListFile?
  private var hasRestored = false
  /// Only workspace commands take their own census when they finish.
  private enum CommandKind { case workspace, other }
  private var running: CommandKind?
  /// Atelier is leaving, and no command may start.
  private(set) var isClosed = false
  /// Atelier is leaving whatever is asked, as from the menu's Quit or
  /// macOS: `reopen` does not take it back.
  private var isLeaving = false
  /// When a quit was last refused as busy, by an asker that has not yet
  /// heard that Atelier is quitting: a restart's `atelier-mac`, which asks
  /// again every tenth of a second.
  private var quitRefusedAsBusy: ContinuousClock.Instant?
  /// Whoever waits for the running command to finish.
  private var idleWaiters: [CheckedContinuation<Void, Never>] = []
  private var censusesStarted = 0
  private var censusApplied = 0
  private var lastSeen:
    (displays: [DisplaySpaces], keyboardDisplay: String, windows: [UInt64: [Window]])?
  private var listeners: [UUID: (Change, AsyncStream<Void>.Continuation)] = [:]
  private let log = Logger(subsystem: "com.elevenideas.Atelier", category: "workspace")

  init(mac: any Mac, stateFolder: URL?, patience: Patience) {
    self.mac = mac
    self.patience = patience
    file = stateFolder.map(WindowListFile.init)
  }

  /// Keeps the lists current between commands, for as long as the Mac sends
  /// hints, and the shown Quick App in step with the keyboard at all times.
  func watch() async {
    for await _ in mac.changes() {
      await followQuickApps()
      if running != .workspace { _ = try? await observe() }
    }
  }

  func changes(to change: Change) -> AsyncStream<Void> {
    let (stream, continuation) = AsyncStream.makeStream(
      of: Void.self, bufferingPolicy: .bufferingNewest(1))
    let id = UUID()
    listeners[id] = (change, continuation)
    continuation.onTermination = { [weak self] _ in
      Task { await self?.removeListener(id) }
    }
    return stream
  }

  private func removeListener(_ id: UUID) {
    listeners[id] = nil
  }

  // MARK: - Observing

  /// Takes a census, brings the lists up to date with it, and says where the
  /// keyboard is.
  func observe() async throws(AtelierError) -> Observation {
    guard mac.hasAccessibility else { throw .accessibilityRequired }
    // A census overtaken by a later one is thrown away, since the lists have
    // moved on from it; so is one whose focus and Spaces were read either
    // side of a switch. Both are rare, and neither lasts.
    for _ in 0..<3 {
      censusesStarted += 1
      let census = censusesStarted
      async let snapshotNow = mac.snapshot()
      let focus = await mac.focus()
      guard let snapshot = await snapshotNow, !snapshot.displays.isEmpty else {
        log.notice("observe: no census from macOS")
        throw .unavailable
      }
      guard census > censusApplied else {
        log.notice("observe: census \(census) overtaken by \(self.censusApplied)")
        continue
      }

      guard let display = Self.keyboardDisplay(in: snapshot.displays, focus: focus),
        let space = display.spaces.first(where: { $0.id == display.currentSpace })
      else {
        log.notice(
          "observe: no keyboard display; active \(focus.activeSpace), window Spaces \(focus.windowSpaces, privacy: .public), shown \(snapshot.displays.map(\.currentSpace), privacy: .public)"
        )
        continue
      }

      censusApplied = census
      apply(snapshot, focused: focus.window, keyboardDisplay: display.id)
      return Observation(snapshot: snapshot, focus: focus, display: display, space: space)
    }
    log.notice("observe: gave up after three tries")
    throw .unavailable
  }

  /// The display receiving keyboard input, read without a census.
  func keyboardDisplay() async -> DisplaySpaces? {
    let displays = mac.spaces()
    return Self.keyboardDisplay(in: displays, focus: await mac.focus())
  }

  /// The focused window says which Space has the keyboard, which matters
  /// when several displays each show one. The active Space answers when no
  /// window has focus or the focused window is on every Space.
  static func keyboardDisplay(in displays: [DisplaySpaces], focus: Focus) -> DisplaySpaces? {
    let shown = Set(displays.map(\.currentSpace))
    let focusedSpaces = shown.intersection(focus.windowSpaces)
    let current = focusedSpaces.count == 1 ? focusedSpaces.first! : focus.activeSpace
    return displays.first { $0.currentSpace == current }
  }

  private func apply(_ census: Snapshot, focused: UInt32?, keyboardDisplay: String) {
    // Windows of apps under Quick App behavior are not for the lists.
    let snapshot = Snapshot(
      displays: census.displays,
      windows: census.windows.filter { !quickApp.summoned.contains($0.app) })
    if hasRestored {
      lists.reconcile(with: snapshot, focused: focused)
    } else {
      // Only now, with a census to check them against, can saved lists be believed.
      lists.restore(file?.read() ?? [:], with: snapshot, focused: focused)
      hasRestored = true
    }
    save()
    let windows = lists.byDesktop.mapValues { Self.windows($0, in: snapshot, focused: focused) }
    if let lastSeen {
      // The keyboard can go to another display with every Space where it was.
      if lastSeen.displays != snapshot.displays || lastSeen.keyboardDisplay != keyboardDisplay {
        announce(.spaces)
      }
      if lastSeen.windows != windows { announce(.windows) }
    }
    lastSeen = (snapshot.displays, keyboardDisplay, windows)
  }

  private func save() {
    // The lists in memory stay right whether or not the file can be written.
    try? file?.save(lists.byDesktop)
  }

  func announce(_ change: Change) {
    for (kind, listener) in listeners.values where kind == change {
      listener.yield()
    }
  }

  static func windows(_ list: [WindowIdentity], in snapshot: Snapshot, focused: UInt32?)
    -> [Window]
  {
    list.compactMap { identity in
      snapshot.windows.first { WindowIdentity($0) == identity }.map {
        Window(
          id: $0.id, app: $0.appName, title: $0.title, isFocused: $0.id == focused,
          isVisible: $0.isOnScreen)
      }
    }
  }

  // MARK: - Commands

  /// Runs one state-changing command, handing it a fresh observation. A
  /// command that arrives while another runs is dropped.
  func run(
    _ command: (Observation) async throws(AtelierError) -> Outcome
  ) async throws(AtelierError) -> Outcome {
    try await runReporting(command)
  }

  /// Return details from the same observation that selected the target.
  func runReporting<T: Sendable>(
    _ command: (Observation) async throws(AtelierError) -> T
  ) async throws(AtelierError) -> T {
    guard mac.hasAccessibility else { throw .accessibilityRequired }
    try begin(.workspace)
    defer {
      finish()
      // Whatever happened should show in the lists and reach listeners, but
      // the caller need not wait for it: with an app frozen a census is slow.
      Task { _ = try? await observe() }
    }
    return try await command(try await observe())
  }

  /// Commands that need no window census or Accessibility permission still
  /// have to finish before Atelier can quit or restart.
  func runCommand<T: Sendable>(
    _ command: @Sendable () async throws(AtelierError) -> T
  ) async throws(AtelierError) -> T {
    try begin(.other)
    defer { finish() }
    return try await command()
  }

  private func begin(_ kind: CommandKind) throws(AtelierError) {
    guard !isBusy, !isClosed else { throw .busy }
    running = kind
  }

  /// Whether a command is running now.
  var isBusy: Bool { running != nil }

  /// Atelier is leaving, so no command may start from now on; one started
  /// now would be cut short. Changing nothing, `quitting` when Atelier is
  /// closed already, and busy while a command runs.
  func close() throws(AtelierError) {
    guard !isClosed else {
      quitRefusedAsBusy = nil
      throw .quitting
    }
    guard !isBusy else {
      quitRefusedAsBusy = .now
      throw .busy
    }
    isClosed = true
  }

  /// `close`, for a quit that cannot be refused, as from the menu or from
  /// macOS: no command may start from this moment, so commands that keep
  /// arriving cannot put the ending off, and a quit asked for hears that
  /// Atelier is quitting. It does not wait; `waitUntilIdle` does.
  func beginClosing() {
    isClosed = true
    isLeaving = true
  }

  /// Returns once the command running, which is never cut short, is done.
  func waitUntilIdle() async {
    while isBusy {
      await withCheckedContinuation { idleWaiters.append($0) }
    }
  }

  /// Gives an asker whose quit was refused as busy moments ago, and asks
  /// again shortly, up to `limit` to hear that Atelier is quitting, before
  /// it goes. Told only that it was busy, it would take Atelier's going for
  /// an end while busy, as a crash, and open it again.
  func letQuitAskersHear(within limit: Duration = .milliseconds(500)) async {
    let deadline = ContinuousClock.now + limit
    while let refused = quitRefusedAsBusy, ContinuousClock.now - refused < .seconds(1),
      ContinuousClock.now < deadline
    {
      try? await Task.sleep(for: .milliseconds(10))
    }
  }

  /// Atelier is staying after all, so commands may run again; unless it is
  /// leaving by another road meanwhile.
  func reopen() {
    guard !isLeaving else { return }
    isClosed = false
  }

  /// The running command is done, which whoever waits to close is told.
  private func finish() {
    running = nil
    let waiters = idleWaiters
    idleWaiters = []
    for waiter in waiters { waiter.resume() }
  }

  func moveWindow(_ window: WindowIdentity, on desktop: UInt64, _ move: WindowMove) -> Bool {
    guard lists.move(window, on: desktop, move) else { return false }
    save()
    return true
  }

  func forgetList(of desktop: UInt64) {
    lists.forget(desktop: desktop)
    save()
  }

  /// True as soon as `condition` holds; false once `limit` passes without it.
  func wait(_ limit: Duration, until condition: () async -> Bool) async -> Bool {
    let deadline = ContinuousClock.now + limit
    while true {
      if await condition() { return true }
      guard ContinuousClock.now < deadline else { return false }
      try? await Task.sleep(for: patience.interval)
    }
  }
}
