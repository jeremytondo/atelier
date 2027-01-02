import Foundation
import MacOS
import Testing

@testable import AtelierKit

@Suite struct WorkspaceSetupTests {
  let terminal = AppReference(
    url: URL(filePath: "/Applications/Terminal.app"),
    bundleID: "com.apple.Terminal", name: "Terminal")
  let editor = AppReference(
    url: URL(filePath: "/Applications/TextEdit.app"),
    bundleID: "com.apple.TextEdit", name: "TextEdit")

  @Test func settingsPreserveOrderAndRejectAmbiguity() throws {
    let input = try Overrides.parse(
      """
      [[desktops]]
      name = "Development"
      fill = true
      [[desktops]]
      name = "Communication"
      [[apps]]
      name = "Terminal"
      desktop = "Development"
      fill = false
      [[apps]]
      name = "TextEdit"
      fill = true
      [setup]
      apps = ["Terminal", "TextEdit"]
      """
    ).get()
    let settings = Keymap.resolve(input).navigation
    #expect(input.problems.isEmpty)
    #expect(settings.desktops.map(\.name) == ["Development", "Communication"])
    #expect(settings.desktops.map(\.fill) == [true, false])
    #expect(settings.apps.map(\.fill) == [false, true])
    #expect(settings.apps.map(\.desktop) == ["Development", nil])
    #expect(settings.launches == ["Terminal", "TextEdit"])
    let invalid = try Overrides.parse(
      """
      [[apps]]
      name = "Mail"
      [[apps]]
      name = "mail"
      [[apps]]
      name = "Safari"
      fill = "yes"
      [setup]
      apps = [1, "Terminal"]
      """
    ).get()
    #expect(invalid.problems.count == 3)
    #expect(invalid.navigation.apps.isEmpty)
    #expect(invalid.navigation.launches == ["Terminal"])
    #expect(try Overrides.parse("[setup]\napps = []").get().navigation.launches.isEmpty)
  }

  @Test func onlyExplicitSetupOpensClosedApps() async throws {
    let file = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: file) }
    try "[setup]\napps = [\"Terminal\", \"com.apple.Terminal\"]".write(
      to: file, atomically: true, encoding: .utf8)
    let mac = FakeMac()
    mac.change { $0.installed = [terminal, editor] }
    let atelier = Atelier(mac, configFile: file)
    _ = await atelier.config.check()
    _ = try await atelier.config.reload()
    #expect(mac.state.withLock(\.launches).isEmpty)
    #expect(try await atelier.runner.runSetup().changed)
    #expect(try await !atelier.runner.runSetup().changed)
    #expect(mac.state.withLock(\.launches) == ["Terminal"])
    mac.change { $0.apps = [:] }
    _ = try await atelier.config.reload()
    #expect(mac.state.withLock(\.launches) == ["Terminal"])
    #expect(try await atelier.runner.runSetup().changed)
    #expect(mac.state.withLock(\.launches) == ["Terminal", "Terminal"])
  }

  @Test func aMissingOrAmbiguousDesktopSkipsOnlyItsApp() async {
    for ids: [UInt64] in [[], [2, 3]] {
      let mac = FakeMac()
      mac.change { $0.installed = [terminal, editor] }
      let settings = NavigationSettings(
        apps: [
          .init(name: "TextEdit", desktop: "Communication", fill: true),
          .init(name: "Terminal", desktop: "Development", fill: false),
        ], launches: ["TextEdit", "Terminal"])
      var result = SetupResult()
      await settings.openApps(
        mac: mac, desktops: ["Development": [1], "Communication": ids], result: &result)
      #expect(mac.state.withLock(\.launches) == ["Terminal"])
      #expect(result.problems.first?.text.contains("Communication") == true)
      #expect(result.problems.first?.text.contains("TextEdit") == true)
    }
  }

  @Test func fillOnlyTouchesNewOrdinaryWindowsOfThisLaunch() async {
    for override: Bool? in [true, nil, false] {
      let mac = FakeMac(focusedWindow: 1, windows: [window(1)])
      mac.change {
        $0.installed = [editor]
        $0.windowMenus[50] = [.fill: ArrangementItem(isEnabled: true)]
        $0.afterSnapshot = { state in
          state.windows.append(window(50, on: [2]))
          state.focusedWindow = 50
        }
      }
      let settings = NavigationSettings(
        desktops: [.init(name: "Communication", fill: override != true)],
        apps: [.init(name: "TextEdit", desktop: nil, fill: override)], launches: ["TextEdit"])
      var result = SetupResult()
      for _ in 1...2 {
        await settings.openApps(mac: mac, desktops: ["Communication": [2]], result: &result)
      }
      #expect(mac.requests == (override == false ? [] : ["arrange fill"]))
      #expect(result.problems.isEmpty)
    }
  }
}

extension WorkspaceSetupTests {
  @Test func backgroundFillNeverTakesFocusOrRetriesOnTheNextRun() async {
    let mac = FakeMac(focusedWindow: 1, windows: [window(1)])
    mac.change {
      $0.installed = [editor]
      $0.windowMenus[50] = [.fill: ArrangementItem(isEnabled: true)]
      $0.afterSnapshot = { state in state.windows.append(window(50)) }
    }
    let settings = NavigationSettings(
      apps: [.init(name: "TextEdit", desktop: nil, fill: true)], launches: ["TextEdit"])
    var result = SetupResult()
    await settings.openApps(mac: mac, desktops: [:], result: &result)
    #expect(result.problems.count == 1)
    #expect(mac.focusedWindow == 1)
    mac.change { $0.focusedWindow = 50 }
    await settings.openApps(mac: mac, desktops: [:], result: &result)
    #expect(mac.requests.isEmpty)
  }

  @Test func setupCreatesOnlyMissingDesktopsAndReconcilesPlacement() async throws {
    let file = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: file) }
    try """
    [[desktops]]
    name = "Development"
    [[desktops]]
    name = "Communication"
    [[apps]]
    name = "Terminal"
    desktop = "Development"
    [[apps]]
    name = "TextEdit"
    desktop = "Communication"
    [setup]
    apps = ["Terminal", "TextEdit"]
    """.write(to: file, atomically: true, encoding: .utf8)
    let mac = FakeMac.oneDisplay(spaces: 1...1)
    mac.change { $0.installed = [terminal, editor] }
    let atelier = Atelier(mac, configFile: file)
    await atelier.config.ready()
    #expect(await atelier.config.problems().count == 2)
    #expect(mac.state.withLock(\.submittedBindings).isEmpty)
    _ = try await atelier.runner.workspace.nameDesktop(1, name: "Development")
    #expect(await atelier.config.check().problems.count == 1)
    #expect(mac.state.withLock(\.submittedBindings).isEmpty)
    let first = try await atelier.runner.runSetup()
    #expect(first.problems.isEmpty)
    #expect(first.changed)
    #expect(
      mac.state.withLock(\.submittedBindings).last == [
        "com.apple.terminal": "", "com.apple.textedit": "space-2",
      ])
    #expect(await atelier.config.problems().isEmpty)
    #expect(try await !atelier.runner.runSetup().changed)
    #expect(mac.spaceOrder == [1, 2])
    #expect(mac.state.withLock(\.launches) == ["Terminal", "TextEdit"])
    #expect(mac.currentSpace == 1)
    try "".write(to: file, atomically: true, encoding: .utf8)
    _ = try await atelier.config.reload()
    #expect(mac.state.withLock(\.submittedBindings).last == [:])
  }
}
