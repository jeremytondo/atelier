import AppKit
import ApplicationServices
import Client
import DesktopBridge

/// The real Mac.
package struct LiveMac: Mac {
  private let skyLight: SkyLight
  private let census: WindowCensus
  private let shortcuts: SpaceShortcuts
  private let fullScreen: FullScreenSwitch
  private let windowMenu: WindowMenu
  private let hotKeys = HotKeys()

  package init() throws {
    skyLight = try SkyLight()
    census = WindowCensus(skyLight: skyLight)
    shortcuts = SpaceShortcuts(skyLight: skyLight, hotKeys: hotKeys)
    fullScreen = FullScreenSwitch(skyLight: skyLight)
    windowMenu = WindowMenu(skyLight: skyLight)
    // The system-wide element sets the limit for every request this process
    // makes; a limit set on an app's element would not reach its windows.
    AXUIElementSetMessagingTimeout(AXUIElementCreateSystemWide(), WindowCensus.requestTimeLimit)
  }

  package var hasAccessibility: Bool { Accessibility.isGranted }

  package func requestAccessibility() {
    Accessibility.request()
  }

  package var isInstalled: Bool { LoginItem.isInstalled }

  package var appPath: String { Bundle.main.bundleURL.path }

  /// Through the run loop, not the main queue: the app may put its ending off
  /// until a command finishes, and AppKit then waits inside this call for an
  /// answer that arrives on the main queue, which a block of that queue would
  /// be holding up.
  package func terminate() {
    RunLoop.main.perform(inModes: [.common]) {
      MainActor.assumeIsolated { NSApp.terminate(nil) }
    }
  }

  package var buildOnDisk: BundleBuild? { InstalledBuild.read(Bundle.main.bundleURL) }

  package func signingProblemOnDisk() async -> SigningProblem? {
    await Background.run { InstalledBuild.signingProblem(Bundle.main.bundleURL, team: Build.team) }
  }

  package func restartAsAppOnDisk(ended: @escaping @Sendable (Int32) -> Void) -> String? {
    InstalledBuild.restart(
      Bundle.main.bundleURL, requirement: InstalledBuild.helperRequirement(team: Build.team),
      ended: ended)
  }

  package var loginItemStatus: LoginItemStatus { LoginItem.status }

  package func registerLoginItem() -> String? {
    LoginItem.register()
  }

  package func openLoginItemSettings() {
    LoginItem.openSettings()
  }

  package var rearrangesSpaces: Bool { SpaceRearranging.isOn }

  package func openDesktopAndDockSettings() {
    SpaceRearranging.openSettings()
  }

  package var serverAgentStatus: LoginItemStatus? { ServerLaunchAgent.status }

  package func reloadServerAgent() async -> String? {
    await ServerLaunchAgent.reload()
  }

  package var isServerAgentLoaded: Bool { ServerLaunchAgent.isLoaded }

  package var hasInstalledServerAgent: Bool { ServerLaunchAgent.isInLaunchAgents }

  package func focus() async -> Focus {
    let app = NSWorkspace.shared.frontmostApplication?.processIdentifier
    return await census.focus(of: app == getpid() ? nil : app)
  }

  package func snapshot() async -> Snapshot? {
    await census.snapshot()
  }

  package func changes() -> AsyncStream<Void> {
    WindowWatcher.changes()
  }

  package func spaces() -> [DisplaySpaces] {
    DisplaySpaces.decode(skyLight.managedDisplaySpaces())
  }

  package func spaceNames() -> [UInt64: String] {
    DisplaySpaces.names(skyLight.managedDisplaySpaces()) {
      NSRunningApplication(processIdentifier: $0)?.localizedName
    }
  }

  package func isMissionControlOpen() async -> Bool? {
    await Background.run { MissionControl.isOpen }
  }

  package func switchSpace(to space: UInt64, on display: String, expecting: [DisplaySpaces]) async
    -> SpaceDispatch
  {
    let target = expecting.first { $0.id == display }?.spaces.first { $0.id == space }
    // A Space that is not there goes the Desktops' way, which refuses it.
    if target?.isDesktop == false {
      return await fullScreen.switchSpace(to: space, on: display, expecting: expecting)
    }
    return await shortcuts.switchSpace(to: space, on: display, expecting: expecting)
  }

  /// Dock keeps its own list of Desktops, and its shortcuts reach a new one
  /// only once that list has it, so creation waits a moment for Dock.
  package func createDesktop(expecting: [DisplaySpaces]) async -> DesktopCreation {
    let dockCount = skyLight.dockDesktopCount()
    let result = await bridge(expecting: expecting) { DesktopBridge.createDesktop() }
    guard case .sent(let id) = result else { return result.creation }
    let deadline = ContinuousClock.now + .seconds(1)
    while let dockCount, skyLight.dockDesktopCount() == dockCount, ContinuousClock.now < deadline {
      try? await Task.sleep(for: .milliseconds(10))
    }
    return .created(id)
  }

  package func moveSpace(
    _ id: UInt64, toIndex index: Int, onDisplay display: String, expecting: [DisplaySpaces]
  ) async -> SpaceDispatch {
    guard let index = UInt32(exactly: index) else { return .refused("No such place") }
    return await bridge(expecting: expecting) {
      DesktopBridge.moveSpace(id, to: index, onDisplay: display)
    }.dispatch
  }

  package func destroySpace(_ id: UInt64, expecting: [DisplaySpaces]) async -> SpaceDispatch {
    await bridge(expecting: expecting) { DesktopBridge.destroySpace(id) }.dispatch
  }

  package func moveWindow(_ id: UInt32, toSpace space: UInt64, expecting: [DisplaySpaces]) async
    -> SpaceDispatch
  {
    await bridge(expecting: expecting) { DesktopBridge.moveWindow(id, toSpace: space) }.dispatch
  }

  package func spaces(ofWindow id: UInt32) -> [UInt64] {
    skyLight.spaces(ofWindow: id)
  }

  package func raise(window: UInt32, of app: Int32) async -> RaiseResult {
    await census.raise(window: window, of: app)
  }

  package func arrangements(of app: Int32) async -> [Arrangement: ArrangementItem]? {
    await Background.run { windowMenu.read(app: app) }
  }

  package func arrange(_ arrangement: Arrangement, in app: Int32, window: UInt32) async
    -> ArrangeResult
  {
    await Background.run { windowMenu.perform(arrangement, app: app, window: window) }
  }

  package func registerHotKeys(_ chords: [Chord]) async -> [Chord: String] {
    await hotKeys.replace(chords)
  }

  package func hotKeyPresses() -> AsyncStream<Chord> {
    hotKeys.presses()
  }

  package func listenToKeys(_ decide: @escaping @Sendable (KeyEvent) -> KeyDecision) async
    -> (any KeyListening)?
  {
    await MainActor.run { KeyTap.start(codes: KeyCodes(), decide: decide) }
  }

  package func modifierChanges() async -> AsyncStream<Chord.Modifiers> {
    await MainActor.run { ModifierWatcher.changes() }
  }

  package func findApp(_ reference: String) -> AppReference? {
    Apps.find(reference)
  }

  package func findApp(named name: String) -> AppReference? {
    Apps.find(named: name)
  }

  package func findApp(bundleID: String) -> AppReference? {
    Apps.find(bundleID: bundleID)
  }

  package func runningApp(_ app: AppReference) -> Int32? {
    Apps.running(app)?.processIdentifier
  }

  package func launch(_ app: AppReference) async -> Int32? {
    await Apps.launch(app)
  }

  package func isAppHidden(_ pid: Int32) -> Bool? {
    NSRunningApplication(processIdentifier: pid)?.isHidden
  }

  /// AppKit's answer says whether it believed the app already so, from a
  /// state it keeps up to date a moment late; the app hides all the same.
  package func setAppHidden(_ pid: Int32, _ hidden: Bool) -> Bool {
    guard let app = NSRunningApplication(processIdentifier: pid) else { return false }
    _ = hidden ? app.hide() : app.unhide()
    return true
  }

  package func frame(ofWindow id: UInt32, in app: Int32) async -> CGRect? {
    await census.frame(ofWindow: id, in: app)
  }

  package func setFrame(_ frame: CGRect, ofWindow id: UInt32, in app: Int32) async -> Bool {
    await census.setFrame(frame, ofWindow: id, in: app)
  }

  package func usableFrame(ofDisplay id: String) async -> CGRect? {
    await MainActor.run { NSScreen.named(id)?.usableFrame }
  }

  private enum BridgeResult {
    case sent(UInt64)
    case changed
    case unsupported(String)
    case refused(String)
    case uncertain(String)

    var dispatch: SpaceDispatch {
      switch self {
      case .sent: .sent
      case .changed: .changed
      case .unsupported(let reason): .unsupported(reason)
      case .refused(let reason): .refused(reason)
      case .uncertain(let reason): .uncertain(reason)
      }
    }

    var creation: DesktopCreation {
      switch self {
      case .sent(let id): .created(id)
      case .changed: .changed
      case .unsupported(let reason): .unsupported(reason)
      case .refused(let reason): .refused(reason)
      case .uncertain(let reason): .uncertain(reason)
      }
    }
  }

  /// Dock registers Desktops made this way only from macOS 27. On macOS 26
  /// WindowServer makes a Desktop that Mission Control never shows.
  ///
  /// The last look at the Spaces and the operation run together on the main
  /// thread, which the operations need anyway, with no pause between them.
  private func bridge(
    expecting: [DisplaySpaces], _ operation: @MainActor @Sendable () -> DesktopBridgeResult
  ) async -> BridgeResult {
    guard ProcessInfo.processInfo.operatingSystemVersion.majorVersion >= 27 else {
      return .unsupported("This needs macOS 27.")
    }
    return await MainActor.run {
      guard spaces() == expecting else { return .changed }
      let result = operation()
      return switch result.status {
      case .sent: .sent(result.spaceID)
      case .unsupported: .unsupported(result.reason ?? "Unsupported on this macOS.")
      case .refused: .refused(result.reason ?? "macOS refused.")
      default: .uncertain(result.reason ?? "macOS gave no reason.")
      }
    }
  }
}
