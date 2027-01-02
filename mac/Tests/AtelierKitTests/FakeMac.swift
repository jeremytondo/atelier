import Client
import Foundation
import MacOS
import Synchronization

@testable import AtelierKit

/// A Mac that does what it is asked at once, unless told to misbehave. It
/// starts with two displays: Desktops 1 and 2 on the first, showing 1, and
/// Desktop 3 beside full-screen Space 4 and Split View Space 5 on the second,
/// showing 3. `FakeMac.oneDisplay` is the Mac the Desktop commands need.
final class FakeMac: Mac, Sendable {
  struct State: Sendable {
    var hasAccessibility = true
    var hasFullAccess: Bool?
    var isInstalled = false
    var loginItemStatus = LoginItemStatus.notRegistered
    /// Why macOS refuses to add the login item; nil to add it.
    var loginRefusal: String?
    /// What a login item that was added becomes: enabled, or awaiting approval.
    var registeredLoginItemStatus = LoginItemStatus.enabled
    /// Whether "Automatically rearrange Spaces based on most recent use" is on.
    var rearrangesSpaces = false
    /// What macOS says of the server's agent; nil for a build without one.
    var serverAgentStatus: LoginItemStatus?
    /// Why macOS refuses to register the server's agent; nil to register it.
    var serverAgentRefusal: String?
    /// Whether launchd has the server's agent loaded.
    var isServerAgentLoaded = false
    /// Whether the agent `atelier server install` wrote is there.
    var hasInstalledServerAgent = false
    /// The build of the app on disk where this app runs from; nil while it
    /// cannot be read.
    var buildOnDisk: BundleBuild?
    /// How many times the build on disk has been read, as each look does.
    var buildOnDiskReads = 0
    /// Why the app on disk is not one to run; nil when it is.
    var signingProblemOnDisk: String?
    /// Why its signature could not be checked; nil when it could. A refusal
    /// above comes first.
    var signingCheckFailure: String?
    /// Why its `atelier mac restart` would not start; nil to start it.
    var restartRefusal: String?
    /// What each restart started is told when it ends, in order.
    var restartsEnded: [@Sendable (Int32) -> Void] = []
    /// A restart started ends with this status before it is even reported
    /// started, as an `atelier-mac` that exits at once may.
    var restartEndsAtOnce: Int32?
    /// Run as a restart is started, while it is being let run.
    var whileRestartStarts: (@Sendable () -> Void)?
    /// Held at, when set, before the server's agent is reloaded.
    var reloadGate: Gate?
    /// Held at, when set, before the signature on disk is checked.
    var signingGate: Gate?
    var hotKeyGate: Gate?
    var launchGate: Gate?
    var displays: [DisplaySpaces] = []
    /// The full-screen and Split View Spaces whose apps could be named.
    var spaceNames: [UInt64: String] = [:]
    var activeSpace: UInt64 = 1
    /// Nil while Atelier itself is frontmost. It need not be in `windows`: a
    /// panel can have the keyboard.
    var focusedWindow: UInt32?
    var focusedWindowSpaces: [UInt64]?
    /// A dialog or sheet that keeps the keyboard when its app's windows are raised.
    var modalWindow: UInt32?
    /// The app of the focused window when the census does not list that window.
    var focusedApp: Int32?
    var windows: [WindowFacts] = []
    var refusesCensus = false
    var frozenApps: Set<Int32> = []
    var ignoresRaise = false
    var losesMenuPressReply = false
    /// Says it switched Spaces and stays where it is.
    var ignoresSwitches = false
    var switchResult = SpaceDispatch.sent
    var moveResult = SpaceDispatch.sent
    var creationLimit = Int.max
    var ignoresSpaceChanges = false
    /// Runs once, just after the next census is taken: a change on the Mac
    /// that the census missed.
    var afterSnapshot: (@Sendable (inout State) -> Void)?
    /// Runs once, just after the next move of a Space.
    var afterMove: (@Sendable (inout State) -> Void)?
    /// Everything asked of the Mac that could change it, in order.
    var requests: [String] = []
    /// The global shortcuts registered now.
    var hotKeys: [Chord] = []
    var refusedHotKeys: [Chord: String] = [:]
    /// Each app's Window menu; an app not listed has no menu bar.
    var windowMenus: [Int32: [Arrangement: ArrangementItem]] = [:]
    /// The key listener now, if one is on.
    var listener: FakeListener?
    var refusesListening = false
    /// Every start and stop of a key listener, in order.
    var listening: [String] = []
    /// Apps on disk, by the references that find them.
    var installed: [AppReference] = []
    var supportsAppPlacement = true
    var dockAppBindings: [String: String]? = [:]
    var submittedBindings: [[String: String]] = []
    /// Running apps by process number.
    var apps: [Int32: AppReference] = [:]
    var launches: [String] = []
    var nextPid: Int32 = 50
    var refusesLaunch = false
    var refusesActivation = false
    var ignoresActivation = false
  }

  /// A key listener the test drives.
  final class FakeListener: KeyListening, Sendable {
    let decide: @Sendable (KeyEvent) -> KeyDecision
    let onStop: @Sendable () -> Void

    init(
      decide: @escaping @Sendable (KeyEvent) -> KeyDecision, onStop: @escaping @Sendable () -> Void
    ) {
      self.decide = decide
      self.onStop = onStop
    }

    func stop() {
      onStop()
    }
  }

  let state: Mutex<State>
  private let hints = AsyncStream.makeStream(of: Void.self)
  private let hotKeyPressed = AsyncStream.makeStream(of: Chord.self)
  private let modifiers = AsyncStream.makeStream(of: Chord.Modifiers.self)

  init(
    hasAccessibility: Bool = true, displays: [DisplaySpaces]? = nil, activeSpace: UInt64 = 1,
    shownOnSecondDisplay: UInt64 = 3, focusedWindow: UInt32? = nil,
    focusedWindowSpaces: [UInt64]? = nil, windows: [WindowFacts] = [],
    refusesCensus: Bool = false
  ) {
    let displays =
      displays ?? [
        DisplaySpaces(
          id: "first", currentSpace: 1,
          spaces: [Space(id: 1, isDesktop: true), Space(id: 2, isDesktop: true)]),
        DisplaySpaces(
          id: "second", currentSpace: shownOnSecondDisplay,
          spaces: [
            Space(id: 3, isDesktop: true), Space(id: 4, isDesktop: false),
            Space(id: 5, isDesktop: false),
          ]),
      ]
    state = Mutex(
      State(
        hasAccessibility: hasAccessibility, displays: displays, activeSpace: activeSpace,
        focusedWindow: focusedWindow, focusedWindowSpaces: focusedWindowSpaces, windows: windows,
        refusesCensus: refusesCensus))
  }

  /// One display whose Spaces are numbered from 1 in order, showing `current`.
  /// `notDesktops` are full-screen or Split View Spaces.
  static func oneDisplay(
    spaces: ClosedRange<UInt64> = 1...3, notDesktops: Set<UInt64> = [], current: UInt64 = 1,
    focusedWindow: UInt32? = nil, windows: [WindowFacts] = []
  ) -> FakeMac {
    FakeMac(
      displays: [
        DisplaySpaces(
          id: "only", currentSpace: current,
          spaces: spaces.map {
            Space(id: $0, isDesktop: !notDesktops.contains($0), uuid: $0 == 1 ? "" : "space-\($0)")
          })
      ], activeSpace: current, focusedWindow: focusedWindow, windows: windows)
  }

  func change(_ body: (inout State) -> Void) {
    state.withLock { body(&$0) }
  }

  /// Tells Atelier to look, as the real Mac does when it notices a change.
  func hint() {
    hints.continuation.yield()
  }

  var requests: [String] { state.withLock(\.requests) }
  var spaceOrder: [UInt64] { state.withLock { $0.displays[0].spaces.map(\.id) } }
  var currentSpace: UInt64 { state.withLock { $0.displays[0].currentSpace } }
  var focusedWindow: UInt32? { state.withLock(\.focusedWindow) }
  var hotKeys: [Chord] { state.withLock(\.hotKeys) }

  /// The user presses a registered shortcut.
  func press(_ chord: Chord) {
    hotKeyPressed.continuation.yield(chord)
  }

  /// The user holds these modifiers.
  func hold(_ modifiers: Chord.Modifiers) {
    self.modifiers.continuation.yield(modifiers)
  }

  var isListening: Bool { state.withLock { $0.listener != nil } }
  var listening: [String] { state.withLock(\.listening) }

  /// A key event while a listener is on; nil when none is. Returns whether
  /// the event went on to apps.
  @discardableResult
  func type(_ event: KeyEvent) -> Bool? {
    guard let listener = state.withLock(\.listener) else { return nil }
    return listener.decide(event) == .pass
  }

  @discardableResult
  func type(_ text: String) -> Bool? {
    type(.keyDown(chord(text)))
  }

  // MARK: - Mac

  var hasAccessibility: Bool { state.withLock(\.hasAccessibility) }

  var hasFullAccess: Bool { state.withLock { $0.hasFullAccess ?? $0.hasAccessibility } }

  func requestAccessibility() {}

  var isInstalled: Bool { state.withLock(\.isInstalled) }

  var appPath: String { "/Applications/Atelier.app" }

  func terminate() {
    state.withLock { $0.requests.append("terminate") }
  }

  var buildOnDisk: BundleBuild? {
    state.withLock { state in
      state.buildOnDiskReads += 1
      return state.buildOnDisk
    }
  }

  var buildOnDiskReads: Int { state.withLock(\.buildOnDiskReads) }

  func signingProblemOnDisk() async -> SigningProblem? {
    await state.withLock(\.signingGate)?.pass()
    return state.withLock { state in
      state.requests.append("check signing on disk")
      return state.signingProblemOnDisk.map { SigningProblem(text: $0, isRefusal: true) }
        ?? state.signingCheckFailure.map { SigningProblem(text: $0, isRefusal: false) }
    }
  }

  func restartAsAppOnDisk(ended: @escaping @Sendable (Int32) -> Void) -> String? {
    let (refusal, atOnce, meanwhile) = state.withLock { state in
      state.requests.append("restart as app on disk")
      if state.restartRefusal == nil { state.restartsEnded.append(ended) }
      return (state.restartRefusal, state.restartEndsAtOnce, state.whileRestartStarts)
    }
    meanwhile?()
    if refusal == nil, let atOnce { ended(atOnce) }
    return refusal
  }

  /// A restart started ends with `status`, this app still running: the
  /// last one, or the one with this index.
  func restartEnds(_ status: Int32, restart index: Int? = nil) {
    state.withLock { state in index.map { state.restartsEnded[$0] } ?? state.restartsEnded.last }?(
      status)
  }

  var loginItemStatus: LoginItemStatus { state.withLock(\.loginItemStatus) }

  func registerLoginItem() -> String? {
    state.withLock { state in
      state.requests.append("register login item")
      if state.loginRefusal == nil { state.loginItemStatus = state.registeredLoginItemStatus }
      return state.loginRefusal
    }
  }

  func openLoginItemSettings() {
    state.withLock { $0.requests.append("open login item settings") }
  }

  var rearrangesSpaces: Bool { state.withLock(\.rearrangesSpaces) }

  func openDesktopAndDockSettings() {
    state.withLock { $0.requests.append("open desktop and dock settings") }
  }

  var serverAgentStatus: LoginItemStatus? { state.withLock(\.serverAgentStatus) }

  /// Registered, launchd loads it.
  func reloadServerAgent() async -> String? {
    await state.withLock(\.reloadGate)?.pass()
    let cancelled = Task.isCancelled
    return state.withLock { state in
      state.requests.append("reload server agent" + (cancelled ? " (cancelled)" : ""))
      guard state.serverAgentRefusal == nil else { return state.serverAgentRefusal }
      state.serverAgentStatus = .enabled
      state.isServerAgentLoaded = true
      return nil
    }
  }

  var isServerAgentLoaded: Bool { state.withLock(\.isServerAgentLoaded) }

  var hasInstalledServerAgent: Bool { state.withLock(\.hasInstalledServerAgent) }

  func focus() async -> Focus {
    state.withLock { state in
      let facts = state.windows.first { $0.id == state.focusedWindow }
      return Focus(
        app: facts?.app ?? state.focusedApp ?? state.focusedWindow.map(Int32.init),
        window: state.focusedWindow,
        windowIsOrdinary: facts?.report == .ordinary,
        windowSpaces: state.focusedWindowSpaces ?? facts?.spaces ?? [],
        activeSpace: state.activeSpace)
    }
  }

  func snapshot() async -> Snapshot? {
    state.withLock { state in
      guard !state.refusesCensus else { return nil }
      let windows = state.windows.map { window in
        state.frozenApps.contains(window.app) ? window.with(report: .unanswered) : window
      }
      let snapshot = Snapshot(displays: state.displays, windows: windows)
      let afterSnapshot = state.afterSnapshot
      state.afterSnapshot = nil
      afterSnapshot?(&state)
      return snapshot
    }
  }

  func changes() -> AsyncStream<Void> { hints.stream }

  func spaces() -> [DisplaySpaces] { state.withLock(\.displays) }

  func spaceNames() -> [UInt64: String] { state.withLock(\.spaceNames) }

  func createDesktops(_ count: Int, expecting: DisplaySpaces) async -> DesktopCreation {
    state.withLock { state in
      guard state.displays == [expecting] else { return DesktopCreation([], .changed) }
      state.requests.append("create \(count)")
      var added: [Space] = []
      for _ in 0..<min(count, state.creationLimit) {
        let id = (state.displays[0].spaces.map(\.id).max() ?? 0) + 1
        let new = Space(id: id, isDesktop: true, uuid: "space-\(id)")
        state.replaceSpaces { $0 + [new] }
        added.append(new)
      }
      return DesktopCreation(added, added.count == count ? .sent : .unavailable("Desktop limit"))
    }
  }

  func switchSpace(to space: UInt64, on display: String, expecting: [DisplaySpaces]) async
    -> SpaceDispatch
  {
    state.withLock { state in
      guard state.displays == expecting else { return .changed }
      state.requests.append("switch to \(space)")
      guard state.switchResult == .sent, !state.ignoresSwitches else { return state.switchResult }
      state.show(space)
      return .sent
    }
  }

  func moveSpace(
    _ id: UInt64, toIndex index: Int, onDisplay display: String, expecting: [DisplaySpaces]
  ) async -> SpaceDispatch {
    state.withLock { state in
      guard state.displays == expecting else { return .changed }
      state.requests.append("move \(id) to \(index)")
      guard state.moveResult == .sent, !state.ignoresSpaceChanges else { return state.moveResult }
      state.replaceSpaces { spaces in
        var spaces = spaces
        guard let from = spaces.firstIndex(where: { $0.id == id }) else { return spaces }
        spaces.insert(spaces.remove(at: from), at: index)
        return spaces
      }
      let afterMove = state.afterMove
      state.afterMove = nil
      afterMove?(&state)
      return .sent
    }
  }

  func raise(window: UInt32, of app: Int32) async -> RaiseResult {
    state.withLock { state in
      state.requests.append("raise \(window)")
      guard !state.frozenApps.contains(app) else { return .unanswered }
      guard let index = state.windows.firstIndex(where: { $0.id == window && $0.app == app })
      else { return .closed }
      guard !state.ignoresRaise else { return .asked }
      state.windows[index] = state.windows[index].with(isOnScreen: true)
      state.focusedWindow = state.modalWindow ?? window
      state.focusedApp = app
      return .asked
    }
  }
}

extension FakeMac.State {
  mutating func activate(_ pid: Int32) {
    guard !ignoresActivation else { return }
    focusedApp = pid
    focusedWindow = nil
    if let i = windows.firstIndex(where: { $0.app == pid }) {
      focusedWindow = windows[i].id
      windows[i] = windows[i].with(isOnScreen: true)
      if let space = windows[i].spaces.first { show(space) }
    }
  }

  mutating func show(_ space: UInt64) {
    displays = displays.map { display in
      display.spaces.contains { $0.id == space }
        ? DisplaySpaces(id: display.id, currentSpace: space, spaces: display.spaces) : display
    }
    activeSpace = space
  }

  /// Changes the Spaces of the first display, as the Desktop commands do.
  mutating func replaceSpaces(_ change: ([Space]) -> [Space]) {
    displays[0] = DisplaySpaces(
      id: displays[0].id, currentSpace: displays[0].currentSpace,
      spaces: change(displays[0].spaces))
  }
}

extension WindowFacts {
  func with(
    app: Int32? = nil, spaces: [UInt64]? = nil, isOnScreen: Bool? = nil, report: Report? = nil,
    appLaunched: Double?? = nil
  ) -> WindowFacts {
    WindowFacts(
      id: id, app: app ?? self.app, appLaunched: appLaunched ?? self.appLaunched, appName: appName,
      title: title, spaces: spaces ?? self.spaces, isOnScreen: isOnScreen ?? self.isOnScreen,
      report: report ?? self.report)
  }
}

/// Window `id` of an app of its own, whose process number is also `id`.
func window(
  _ id: UInt32, on spaces: [UInt64] = [1], onScreen: Bool = true, ordinary: Bool = true
) -> WindowFacts {
  WindowFacts(
    id: id, app: Int32(id), appLaunched: 1000, appName: "App \(id)", title: "Window \(id)",
    spaces: spaces, isOnScreen: onScreen, report: ordinary ? .ordinary : .other)
}

extension Patience {
  /// Short enough that a test of something never happening stays quick.
  static var short: Patience {
    var patience = Patience()
    patience.interval = .milliseconds(1)
    patience.transition = .milliseconds(30)
    patience.confirmation = .milliseconds(30)
    patience.focus = .milliseconds(30)
    return patience
  }
}

extension Atelier {
  init(_ mac: FakeMac, stateFolder: URL? = nil, configFile: URL? = nil) {
    self.init(mac: mac, stateFolder: stateFolder, configFile: configFile, patience: .short)
  }

  /// The current Desktop's window numbers in slot order; nil off a Desktop.
  func slots() async throws -> [UInt32]? {
    guard case .desktop(let windows, _) = try await windows.list() else { return nil }
    return windows.map(\.id)
  }
}

extension FakeMac {
  func arrangements(of app: Int32) async -> [Arrangement: ArrangementItem]? {
    state.withLock { state in
      state.frozenApps.contains(app) ? nil : state.windowMenus[app]
    }
  }

  func fillOnLaunch(in app: Int32, window: UInt32) async -> ArrangeResult {
    state.withLock { $0.requests.append("fill \(app) \(window)") }
    return .pressed
  }

  func arrange(_ arrangement: Arrangement, in app: Int32, window: UInt32) async -> ArrangeResult {
    state.withLock { state in
      guard !state.frozenApps.contains(app), let menu = state.windowMenus[app] else {
        return .unanswered
      }
      guard let item = menu[arrangement] else { return .missing }
      guard item.isEnabled else { return .disabled }
      guard state.focusedWindow == window else { return .windowChanged }
      state.requests.append("arrange \(arrangement.rawValue)")
      return state.losesMenuPressReply ? .unconfirmed : .pressed
    }
  }

  func registerHotKeys(_ chords: [Chord]) async -> [Chord: String] {
    await state.withLock(\.hotKeyGate)?.pass()
    return state.withLock { state in
      let refused = state.refusedHotKeys.filter { chords.contains($0.key) }
      state.hotKeys = chords.filter { refused[$0] == nil }
      return refused
    }
  }

  func hotKeyPresses() -> AsyncStream<Chord> { hotKeyPressed.stream }

  var supportsAppPlacement: Bool { state.withLock(\.supportsAppPlacement) }

  func dockAppBindings() -> [String: String]? { state.withLock(\.dockAppBindings) }

  func submitAppBindings(_ bindings: [String: String], expecting saved: [String: String]) -> Bool {
    state.withLock { state in
      guard state.supportsAppPlacement, state.dockAppBindings == saved else { return false }
      state.submittedBindings.append(bindings)
      return true
    }
  }

  func findApp(named name: String) -> AppReference? {
    state.withLock { state in state.installed.first { $0.name == name } }
  }

  func findApp(bundleID: String) -> AppReference? {
    state.withLock { state in state.installed.first { $0.bundleID == bundleID } }
  }

  func runningApp(_ app: AppReference) -> Int32? {
    state.withLock { $0.apps.first { $0.value == app }?.key }
  }

  func activate(_ pid: Int32) async -> Bool {
    state.withLock { state in
      guard state.apps[pid] != nil, !state.refusesActivation else { return false }
      state.requests.append("activate \(pid)")
      state.activate(pid)
      return true
    }
  }

  func launch(_ app: AppReference, activating: Bool) async -> Int32? {
    await state.withLock(\.launchGate)?.pass()
    return state.withLock { state in
      state.launches.append(app.name)
      guard !state.refusesLaunch else { return nil }
      if let pid = state.apps.first(where: { $0.value == app })?.key {
        return pid
      }
      let pid = state.nextPid
      state.nextPid += 1
      state.apps[pid] = app
      if activating { state.activate(pid) }
      return pid
    }
  }

  func listenToKeys(_ decide: @escaping @Sendable (KeyEvent) -> KeyDecision) async
    -> (any KeyListening)?
  {
    state.withLock { state in
      guard !state.refusesListening else { return nil }
      let listener = FakeListener(decide: decide) { [self] in
        self.state.withLock { state in
          state.listener = nil
          state.listening.append("stop")
        }
      }
      state.listener = listener
      state.listening.append("start")
      return listener
    }
  }

  func modifierChanges() async -> AsyncStream<Chord.Modifiers> { modifiers.stream }
}

/// True as soon as `condition` holds, within a second; false when it never does.
func eventually(_ condition: @Sendable () async -> Bool) async -> Bool {
  for _ in 0..<200 {
    if await condition() { return true }
    try? await Task.sleep(for: .milliseconds(5))
  }
  return await condition()
}

func chord(_ text: String) -> Chord {
  try! KeyGrammar.chord(text, bare: true)
}

extension Request {
  /// `send` from a thread of its own. `send` blocks until the reply comes,
  /// and the server words its reply on Swift's shared threads, so a test that
  /// blocked one of those for each request could leave none to answer: on a
  /// Mac with three cores, three such tests at once wait on each other until
  /// the socket gives up.
  func sent(to path: String) async throws -> Reply {
    try await withCheckedThrowingContinuation { continuation in
      Thread.detachNewThread {
        continuation.resume(with: Result { try send(to: path) })
      }
    }
  }
}

/// Runs what is given it on a thread of its own, never on one of Swift's
/// shared threads: a test that blocks it, as one holding a lock open does,
/// takes none of those, of which a Mac with three cores has only three, and
/// other tests may hold them all.
final class OwnThread: TaskExecutor {
  private let queue: DispatchQueue

  init(_ label: String) {
    queue = DispatchQueue(label: label)
  }

  func enqueue(_ job: consuming ExecutorJob) {
    let job = UnownedJob(job)
    queue.async { job.runSynchronously(on: self.asUnownedTaskExecutor()) }
  }
}

/// Holds whoever passes it until it is opened, counting them.
final class Gate: Sendable {
  private let state = Mutex<(open: Bool, arrived: Int, waiting: [CheckedContinuation<Void, Never>])>(
    (false, 0, []))

  /// How many have come to it.
  var arrived: Int { state.withLock(\.arrived) }

  func pass() async {
    await withCheckedContinuation { continuation in
      let through = state.withLock { state in
        state.arrived += 1
        if state.open { return true }
        state.waiting.append(continuation)
        return false
      }
      if through { continuation.resume() }
    }
  }

  func open() {
    let waiting = state.withLock { state in
      state.open = true
      defer { state.waiting = [] }
      return state.waiting
    }
    for continuation in waiting { continuation.resume() }
  }

  /// Until `count` have come, within a second.
  func waitFor(_ count: Int = 1) async {
    for _ in 0..<1000 where arrived < count { try? await Task.sleep(for: .milliseconds(1)) }
  }
}
