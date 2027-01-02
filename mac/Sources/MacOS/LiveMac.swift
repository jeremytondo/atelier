import AppKit
import ApplicationServices
import Client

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

  package var hasFullAccess: Bool { Accessibility.hasFullAccess }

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

  package func createDesktops(_ count: Int, expecting: DisplaySpaces) async -> DesktopCreation {
    await Background.run {
      MissionControl.create(count, expecting: expecting, displays: spaces)
    }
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

  package func moveSpace(
    _ id: UInt64, toIndex index: Int, onDisplay display: String, expecting: [DisplaySpaces]
  ) async -> SpaceDispatch {
    guard let index = UInt32(exactly: index) else { return .refused("No such place") }
    return await MainActor.run {
      guard spaces() == expecting else { return .changed }
      return skyLight.move(id, to: index, on: display)
    }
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

  package func fillOnLaunch(in app: Int32, window: UInt32) async -> ArrangeResult {
    await Background.run { windowMenu.perform(.fill, app: app, window: window, onLaunch: true) }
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

  package var supportsAppPlacement: Bool { skyLight.supportsAppPlacement }

  package func dockAppBindings() -> [String: String]? {
    guard let domain = UserDefaults.standard.persistentDomain(forName: "com.apple.spaces") else {
      return nil
    }
    return (domain["app-bindings"] ?? [String: String]()) as? [String: String]
  }

  package func submitAppBindings(_ bindings: [String: String], expecting saved: [String: String])
    -> Bool
  {
    guard dockAppBindings() == saved else { return false }
    return skyLight.submitAppBindings(bindings)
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

  package func launch(_ app: AppReference, activating: Bool) async -> Int32? {
    await Apps.launch(app, activating: activating)
  }

  @MainActor package func activate(_ pid: Int32) async -> Bool {
    guard let app = NSRunningApplication(processIdentifier: pid) else { return false }
    if app.isHidden { app.unhide() }
    return app.isActive || app.activate(options: [])
  }
}
