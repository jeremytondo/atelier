import Foundation
import MacOS
import Synchronization
import Testing

@testable import AtelierKit
@testable import ServerLink

/// The `mac.*` methods Atelier offers the Atelier server, on a FakeMac. The
/// registration resource's examples are what the server's own tests forward.
@Suite struct MacProviderTests {
  private let notifier = FakeNotifier()
  private let mac = FakeMac(focusedWindow: 1, windows: [window(1), window(2)])
  /// One Atelier per FakeMac, as in the app.
  private let provider: MacProvider

  init() {
    provider = MacProvider(atelier: Atelier(mac), notifier: notifier)
  }

  private func call(_ method: String, _ params: JSONValue? = nil) async
    -> Result<JSONValue, RPCError>
  {
    let answer = await provider.answer(method, params)
    if case .success(let result) = answer {
      checkResult(result, for: method)
    }
    return answer
  }

  /// Check actual answers, including optional fields absent from the examples.
  /// The Mac manifest uses closed objects, arrays and three scalar types.
  private func checkResult(_ result: JSONValue, for method: String) {
    guard case .array(let methods)? = MacProvider.registration["methods"],
      let schema = methods.first(where: { $0["name"] == .string(method) })?["result_schema"]
    else {
      Issue.record("Missing result_schema for \(method)")
      return
    }

    func check(_ value: JSONValue, _ schema: JSONValue?, _ path: String) {
      switch (value, schema?["type"]) {
      case (.object(let fields), .string("object")?):
        #expect(schema?["additionalProperties"] == false, "\(path)")
        guard case .array(let required)? = schema?["required"] else {
          Issue.record("Missing required list for \(path)")
          return
        }
        for case .string(let key) in required {
          #expect(fields[key] != nil, "\(path).\(key)")
        }
        for (key, field) in fields {
          check(field, schema?["properties"]?[key], "\(path).\(key)")
        }
      case (.array(let items), .string("array")?):
        for (i, item) in items.enumerated() {
          check(item, schema?["items"], "\(path)[\(i)]")
        }
      case (.bool, .string("boolean")?), (.int, .string("integer")?), (.string, .string("string")?):
        break
      default:
        Issue.record("Unexpected result field or type at \(path)")
      }
    }

    check(result, schema, method)
  }

  private func code(_ outcome: Result<JSONValue, RPCError>) -> RPCError.Code? {
    if case .failure(let error) = outcome { return error.code }
    return nil
  }

  @Test func theRegistrationIsTheResource() throws {
    let url = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
      .deletingLastPathComponent()
      .appending(path: "Sources/AtelierKit/Provider/provider-register.json")
    #expect(try JSONValue(parsing: Data(contentsOf: url)) == MacProvider.registration)
    #expect(MacProvider.registration["namespace"] == "mac")
  }

  @Test func onlyRegisterOnACompatibleConnection() throws {
    let method: JSONValue = [
      "name": "provider.register", "available": true,
      "params": ["properties": ["methods": ["items": [
        "required": ["access"],
        "properties": ["access": ["enum": ["admitted", "local_only"]]],
      ]]]],
    ]
    let incompatible: [JSONValue?] = [
      nil, [:], ["api_revision": 6, "api_min_revision": 5],
      ["api_revision": 7, "api_min_revision": 7], ["api_revision": 9],
      ["api_revision": 8, "api_min_revision": 8],
      ["api_revision": 9, "api_min_revision": 9],
      ["api_revision": 11, "api_min_revision": 11],
    ]
    for status in incompatible {
      #expect(throws: RPCError.self) { try MacProvider.registration(for: status, method: method) }
    }
    let status: JSONValue = ["api_revision": 10, "api_min_revision": 10]
    #expect(throws: RPCError.self) { try MacProvider.registration(for: status, method: [:]) }
    #expect(try MacProvider.registration(for: status, method: method) == MacProvider.registration)
  }

  @Test func everyRegisteredMethodIsAnswered() async {
    guard case .array(let methods)? = MacProvider.registration["methods"] else {
      Issue.record("no methods")
      return
    }
    for case .string(let name)? in methods.map({ $0["name"] }) {
      #expect(code(await call(name)) != .notFound, "\(name)")
    }
  }

  /// Each example in the registration answers with its result, on a Mac
  /// of its own.
  @Test func theRegistrationsExamplesHold() async throws {
    let safari = AppReference(
      url: URL(filePath: "/Applications/Safari.app"), bundleID: "com.apple.Safari", name: "Safari")
    guard case .array(let methods)? = MacProvider.registration["methods"] else {
      Issue.record("no methods")
      return
    }
    var examples = 0
    for method in methods {
      guard case .string(let name)? = method["name"], case .array(let list)? = method["examples"]
      else { continue }
      for example in list {
        examples += 1
        let folder = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: folder) }
        let file = folder.appending(path: "test.toml")
        let mac = name == "mac.space.list"
          ? FakeMac(focusedWindow: 1, windows: [window(1), window(2)])
          : FakeMac.oneDisplay(focusedWindow: 1, windows: [window(1), window(2)])
        mac.change {
          $0.installed = [safari]
          $0.windowMenus[1] = [.fill: ArrangementItem(isEnabled: true)]
        }
        let provider = MacProvider(atelier: Atelier(mac, configFile: file), notifier: FakeNotifier())
        let answer = try await provider.answer(name, example["params"]).get()
        checkResult(answer, for: name)
        if let expected = example["result"] {
          #expect(answer == expected, "\(name)")
        } else if name == "mac.config.path" {
          #expect(answer == ["path": .string(file.path)])
        } else {
          #expect(name == "mac.config.show")
          let active = await provider.atelier.config.show()
          #expect(answer["report"] == .string(active.text))
        }
      }
    }
    #expect(examples > 0)
  }

  @Test func registeredChoicesAndBoundsAreCheckedBeforeActing() async throws {
    guard case .array(let methods)? = MacProvider.registration["methods"] else {
      Issue.record("no methods")
      return
    }
    func schema(_ name: String) throws -> JSONValue {
      try #require(methods.first { $0["name"] == .string(name) }?["params_schema"])
    }
    func reject(_ method: String, _ params: JSONValue, field: String) async {
      guard case .failure(let error) = await call(method, params) else {
        Issue.record("accepted invalid \(method) params \(params)")
        return
      }
      #expect(error.code == .badRequest)
      #expect(error.field == field)
    }

    let safari = AppReference(
      url: URL(filePath: "/Applications/Safari.app"), bundleID: "com.apple.Safari", name: "Safari")
    mac.change { $0.installed = [safari] }
    let choices: [(String, String, JSONValue, String, JSONValue)] = [
      ("mac.app.focus", "bundle_id", "com.apple.Safari", "name", "Safari"),
      ("mac.app.open", "bundle_id", "com.apple.Safari", "name", "Safari"),
      ("mac.space.focus", "position", 2, "desktop", 2),
    ]
    for (method, a, first, b, second) in choices {
      let choice = try schema(method)["oneOf"]
      let expected: JSONValue = [["required": [.string(a)]], ["required": [.string(b)]]]
      #expect(choice == expected)
      await reject(method, [:], field: a)
      await reject(method, [a: first, b: second], field: b)
      await reject(method, [a: first, b: .null], field: b)
    }
    for (method, field) in [
      ("mac.space.focus", "desktop"), ("mac.space.focus", "position"), ("mac.window.focus", "slot"),
    ] {
      let property = try schema(method)["properties"]?[field]
      #expect(property?["minimum"] == 1)
      #expect(property?["maximum"] == .int(Int.max))
      await reject(method, [field: 0], field: field)
      await reject(method, [field: -1], field: field)
    }
    #expect(mac.state.withLock(\.launches).isEmpty)
    #expect(mac.currentSpace == 1)
    #expect(mac.focusedWindow == 1)
  }

  @Test func namedDesktopsCanBeCreatedReusedAndRenamed() async throws {
    let mac = FakeMac.oneDisplay(notDesktops: [2])
    let provider = MacProvider(atelier: Atelier(mac), notifier: notifier)
    let create = "mac.desktop.create"
    let rename = "mac.desktop.name"
    for name: JSONValue in ["", " ", "Dev\nOps", " Dev", .null, 2] {
      #expect(code(await provider.answer(create, ["name": name])) == .badRequest)
    }
    #expect(code(await provider.answer(rename, ["name": "Mail", "desktop": 0])) == .badRequest)
    #expect(try await provider.answer(create, ["name": "Dev"]).get() == ["changed": true])
    #expect(try await provider.answer(create, ["name": "Dev"]).get() == ["changed": false])
    #expect(code(await provider.answer(rename, ["name": "Dev", "desktop": 2])) == .refused)
    #expect(try await provider.answer(rename, ["name": "Mail", "desktop": 3]).get() == ["changed": true])
    #expect(try await provider.answer(rename, ["name": "Dev", "desktop": 2]).get() == ["changed": true])
    let list = try await provider.answer("mac.space.list", nil).get()
    guard case .array(let spaces) = list["spaces"] else { Issue.record("Missing Spaces"); return }
    #expect(spaces.map { $0["name"] } == ["Desktop 1", "Fullscreen", "Dev", "Mail"])
    #expect(mac.requests == ["create 1"])
  }

  @Test func notificationsPastABurstWaitForTheBucketToRefill() async {
    let seconds = Mutex(0.0)
    let provider = MacProvider(
      atelier: Atelier(FakeMac()), notifier: notifier, now: { seconds.withLock { $0 } })
    for _ in 0..<5 { #expect(code(await provider.answer("mac.notify", ["title": "hi"])) == nil) }
    #expect(code(await provider.answer("mac.notify", ["title": "hi"])) == .unavailable)
    seconds.withLock { $0 = 2 }
    #expect(code(await provider.answer("mac.notify", ["title": "hi"])) == nil)
    #expect(code(await provider.answer("mac.notify", ["title": "hi"])) == .unavailable)
    #expect(notifier.posted.count == 6)
  }

  @Test func notificationTextCanBeOmitted() async throws {
    #expect(try await call("mac.notify", ["title": "hi"]).get() == ["delivered": true])
    #expect(notifier.posted == [["hi", nil, nil]])
  }

  @Test(arguments: ["subtitle", "body"])
  func nullNotificationTextIsRejectedBeforePosting(field: String) async {
    let result = await call("mac.notify", ["title": "hi", field: .null])
    #expect(code(result) == .badRequest)
    if case .failure(let error) = result { #expect(error.field == field) }
    #expect(notifier.posted.isEmpty)
  }

  @Test func anUndeliveredNotificationSaysWhy() async throws {
    notifier.refusal.withLock { $0 = "Notifications for Atelier are off." }
    #expect(
      try await call("mac.notify", ["title": "hi", "subtitle": "there"]).get()
        == ["delivered": false, "reason": "Notifications for Atelier are off."])
    #expect(notifier.posted == [["hi", "there", nil]])
  }

  @Test func notifyNeedsATitle() async {
    #expect(code(await call("mac.notify", ["title": ""])) == .badRequest)
    #expect(code(await call("mac.notify", ["body": "x"])) == .badRequest)
    #expect(code(await call("mac.notify", ["title": 1])) == .badRequest)
    #expect(notifier.posted.isEmpty)
  }

  @Test func anUnknownMethodIsNotFound() async {
    #expect(code(await call("mac.reboot")) == .notFound)
  }

  @Test func focusLaunchesOnceAndReturnsToTheExistingWindow() async throws {
    let notes = AppReference(
      url: URL(filePath: "/System/Applications/Notes.app"), bundleID: "com.apple.Notes",
      name: "Notes")
    mac.change {
      $0.installed = [notes]
      $0.hasAccessibility = false
    }
    let focused: JSONValue = ["focused": true, "name": "Notes", "bundle_id": "com.apple.Notes"]
    #expect(try await call("mac.app.focus", ["name": "Notes"]).get() == focused)
    let pid = try #require(mac.runningApp(notes))
    #expect(await mac.focus().app == pid)

    mac.change {
      $0.focusedWindow = 1
      $0.windows.append(window(10, on: [2], onScreen: false).with(app: pid))
    }
    for _ in 0..<2 {
      #expect(try await call("mac.app.focus", ["bundle_id": "com.apple.Notes"]).get() == focused)
      #expect(mac.focusedWindow == 10)
      #expect(mac.currentSpace == 2)
    }
    #expect(mac.state.withLock(\.launches) == ["Notes"])
    #expect(mac.requests == ["activate \(pid)", "activate \(pid)"])
  }

  @Test func activationWithoutAWindowRaisesTheExistingMinimizedWindowOnlyOnce() async throws {
    let app = AppReference(
      url: URL(filePath: "/Applications/Notes.app"), bundleID: nil, name: "Notes")
    mac.change {
      $0.installed = [app]
      $0.apps[90] = app
      $0.focusedApp = 90
      $0.focusedWindow = nil
      $0.windows = [window(90, onScreen: false)]
      $0.ignoresActivation = true
    }
    let result = try await call("mac.app.focus", ["name": "Notes"]).get()
    #expect(result == ["name": "Notes", "focused": true])
    #expect(mac.focusedWindow == 90)
    #expect(mac.requests == ["activate 90", "raise 90"])
    #expect(mac.state.withLock(\.launches).isEmpty)
  }

  @Test func aWindowOnAnUnshownDesktopDoesNotConfirmFocus() async {
    let app = AppReference(
      url: URL(filePath: "/Applications/Notes.app"), bundleID: nil, name: "Notes")
    mac.change {
      $0.installed = [app]
      $0.apps[90] = app
      $0.focusedWindow = 90
      $0.windows = [window(90, on: [2], onScreen: false)]
      $0.ignoresActivation = true
    }
    #expect(code(await call("mac.app.focus", ["name": "Notes"])) == .internal)
    #expect(mac.state.withLock(\.launches).isEmpty)
  }

  @Test func failedFocusNeverRetriesByReopening() async {
    let notes = AppReference(
      url: URL(filePath: "/Applications/Notes.app"), bundleID: nil, name: "Notes")
    mac.change {
      $0.installed = [notes]
      $0.refusesLaunch = true
    }
    #expect(code(await call("mac.app.focus", ["name": "Notes"])) == .unavailable)
    mac.change {
      $0.apps[90] = notes
      $0.refusesActivation = true
    }
    #expect(code(await call("mac.app.focus", ["name": "Notes"])) == .unavailable)
    mac.change {
      $0.refusesActivation = false
      $0.ignoresActivation = true
    }
    #expect(code(await call("mac.app.focus", ["name": "Notes"])) == .internal)
    #expect(mac.state.withLock(\.launches) == ["Notes"])
  }

  @Test func appsOpenByNameOrBundleIdentifier() async throws {
    let notes = AppReference(
      url: URL(filePath: "/System/Applications/Notes.app"), bundleID: "com.apple.Notes",
      name: "Notes")
    mac.change { $0.installed = [notes] }
    let opened: JSONValue = ["opened": true, "name": "Notes", "bundle_id": "com.apple.Notes"]
    #expect(try await call("mac.app.open", ["name": "Notes"]).get() == opened)
    #expect(try await call("mac.app.open", ["bundle_id": "com.apple.Notes"]).get() == opened)
    #expect(mac.state.withLock(\.launches) == ["Notes", "Notes"])

    #expect(mac.focusedWindow == 1)

    // A name given as a bundle identifier is not that app's.
    #expect(code(await call("mac.app.open", ["bundle_id": "Notes"])) == .notFound)
    #expect(code(await call("mac.app.open", ["name": "Pages"])) == .notFound)
    #expect(code(await call("mac.app.open", [:])) == .badRequest)
    #expect(code(await call("mac.app.open", ["name": "Notes", "bundle_id": "x"])) == .badRequest)
    // A bundle identifier given as a name is not that app's either.
    #expect(code(await call("mac.app.open", ["name": "com.apple.Notes"])) == .notFound)
    // Nor is an app outside the usual folders, such as one just downloaded,
    // until it is running.
    let downloaded = AppReference(
      url: URL(filePath: "/Users/Shared/Downloads/Evil.app"), bundleID: "com.example.Evil",
      name: "Evil")
    mac.change { $0.installed.append(downloaded) }
    #expect(code(await call("mac.app.open", ["bundle_id": "com.example.Evil"])) == .notFound)
    #expect(mac.state.withLock(\.launches) == ["Notes", "Notes"])
    #expect(code(await call("mac.app.focus", ["bundle_id": "com.example.Evil"])) == .notFound)
    mac.change { $0.apps[90] = downloaded }
    let evil = try await call("mac.app.open", ["bundle_id": "com.example.Evil"]).get()
    #expect(evil["opened"] == true)
    mac.change { $0.refusesLaunch = true }
    #expect(code(await call("mac.app.open", ["name": "Notes"])) == .unavailable)
  }

  @Test(arguments: [
    "/System/Applications/Notes.app", "~/Applications/Notes.app", "../Notes", ".Notes",
    "Utilities/Notes", "Notes..app",
  ])
  func appNamesThatCouldBePathsAreRefused(name: String) async {
    let notes = AppReference(
      url: URL(filePath: "/System/Applications/Notes.app"), bundleID: "com.apple.Notes",
      name: "Notes")
    mac.change { $0.installed = [notes] }
    #expect(code(await call("mac.app.focus", ["name": .string(name)])) == .badRequest)
    #expect(code(await call("mac.app.open", ["name": .string(name)])) == .badRequest)
    #expect(mac.state.withLock(\.launches).isEmpty)
  }

  @Test func windowsAreListedBySlotAndFocused() async throws {
    let list = try await call("mac.window.list").get()
    #expect(list["on_desktop"] == true)
    guard case .array(let windows)? = list["windows"] else {
      Issue.record("no windows")
      return
    }
    #expect(windows.map { $0["slot"] } == [1, 2])
    let first: JSONValue = .object([
      "slot": .int(1), "id": .int(1), "app": .string("App 1"), "title": .string("Window 1"),
      "focused": .bool(true), "visible": .bool(true),
    ])
    #expect(windows.first == first)

    #expect(try await call("mac.window.focus", ["slot": 2]).get() == ["focused": true, "changed": true])
    #expect(mac.focusedWindow == 2)
    #expect(code(await call("mac.window.focus", ["slot": 3])) == .notFound)
    #expect(code(await call("mac.window.focus", ["slot": 0])) == .badRequest)
    #expect(code(await call("mac.window.focus", ["slot": .int(Int.min)])) == .badRequest)
    #expect(code(await call("mac.window.focus", [:])) == .badRequest)
  }

  @Test func offADesktopThereAreNoWindowSlots() async throws {
    let mac = FakeMac(
      activeSpace: 4, shownOnSecondDisplay: 4, focusedWindow: 1, windows: [window(1, on: [4])])
    let provider = MacProvider(atelier: Atelier(mac), notifier: notifier)
    let empty: JSONValue = ["on_desktop": false, "windows": []]
    let windows = try await provider.answer("mac.window.list", nil).get()
    #expect(windows == empty)
    checkResult(windows, for: "mac.window.list")
    let list = try await provider.answer("mac.space.list", nil).get()
    checkResult(list, for: "mac.space.list")
    guard case .array(let spaces)? = list["spaces"] else {
      Issue.record("no spaces")
      return
    }
    let fullScreen = try #require(spaces.first { $0["id"] == 4 })
    #expect(fullScreen["current"] == true)
    #expect(fullScreen["desktop_number"] == nil)
    #expect(code(await provider.answer("mac.window.focus", ["slot": 1])) == .notFound)
  }

  @Test func spacesAreListedAndFocusedByPositionOrDesktop() async throws {
    let list = try await call("mac.space.list").get()
    #expect(list["display"] == "first")
    guard case .array(let spaces)? = list["spaces"] else {
      Issue.record("no spaces")
      return
    }
    #expect(spaces.map { $0["desktop_number"] } == [1, 2])
    #expect(spaces.map { $0["current"] } == [true, false])

    #expect(try await call("mac.space.focus", ["desktop": 2]).get() == ["changed": true])
    #expect(mac.currentSpace == 2)
    #expect(try await call("mac.space.focus", ["position": 2]).get() == ["changed": false])
    #expect(try await call("mac.space.focus", ["position": 1]).get() == ["changed": true])
    #expect(code(await call("mac.space.focus", ["position": 3])) == .notFound)
    #expect(code(await call("mac.space.focus", ["desktop": 3])) == .notFound)
    #expect(code(await call("mac.space.focus", ["position": 0])) == .badRequest)
    #expect(code(await call("mac.space.focus", ["desktop": -1])) == .badRequest)
    #expect(code(await call("mac.space.focus", ["position": .int(Int.min)])) == .badRequest)
    #expect(code(await call("mac.space.focus", ["desktop": 1, "position": 1])) == .badRequest)
  }

  @Test func staleWindowGuardAndNativeWindowActions() async throws {
    let focus = "mac.window.focus"
    let same = try await call(focus, ["slot": 1, "id": 1]).get()
    #expect(same == ["focused": true, "changed": false])
    #expect(try await call("mac.window.move", ["slot": 2]).get() == ["changed": true])
    #expect(try await provider.atelier.slots() == [2, 1])
    let before = mac.requests
    #expect(code(await call(focus, ["slot": 1, "id": 1])) == .refused)
    #expect(code(await call(focus, ["slot": 3, "id": 1])) == .refused)
    #expect(code(await call(focus, ["slot": 1, "id": .int(Int.max)])) == .badRequest)
    #expect(code(await call("mac.window.cycle", ["direction": "invalid"])) == .badRequest)
    #expect(code(await call("mac.window.arrange", ["arrangement": "invalid"])) == .badRequest)
    #expect(mac.requests == before)
    #expect(mac.focusedWindow == 1)
    #expect(try await call("mac.window.move", ["offset": -1]).get() == ["changed": true])
    #expect(try await provider.atelier.slots() == [1, 2])
    #expect(try await call("mac.window.cycle", ["direction": "previous"]).get() == ["changed": true])
    #expect(mac.focusedWindow == 2)
    #expect(try await call(focus, ["slot": 1, "id": 1]).get() == ["focused": true, "changed": true])
    mac.change { $0.windowMenus[1] = [.left: ArrangementItem(isEnabled: true)] }
    #expect(try await call("mac.window.arrange", ["arrangement": "left"]).get() == ["changed": true])
    #expect(mac.requests.last == "arrange left")
    #expect(code(await call("mac.window.arrange", ["arrangement": "right"])) == .refused)
    let choices = Arrangement.allCases.map { JSONValue.string($0.rawValue) }
    guard case .array(let methods)? = MacProvider.registration["methods"] else {
      Issue.record("missing methods")
      return
    }
    let registered = try #require(methods.first { $0["name"] == "mac.window.arrange" })
    #expect(registered["params_schema"]?["properties"]?["arrangement"]?["enum"] == .array(choices))
  }

  @Test func mixedSpacePositionsAndReordering() async throws {
    let mac = FakeMac.oneDisplay(spaces: 1...4, notDesktops: [2, 3], windows: [window(1)])
    mac.change { $0.spaceNames = [2: "Notes", 3: "Notes & Safari"] }
    let provider = MacProvider(atelier: Atelier(mac), notifier: notifier)
    let list = try await provider.answer("mac.space.list", nil).get()
    guard case .array(let spaces)? = list["spaces"] else {
      Issue.record("missing spaces")
      return
    }
    #expect(spaces.map { $0["desktop_number"] } == [1, nil, nil, 2])
    #expect(spaces.map { $0["position"] } == [1, 2, 3, 4])
    #expect(spaces[2]["name"] == "Notes & Safari")
    _ = try await provider.answer("mac.space.next", nil).get()
    #expect(mac.currentSpace == 2)
    _ = try await provider.answer("mac.space.previous", nil).get()
    #expect(mac.currentSpace == 1)
    _ = try await provider.answer("mac.space.shift", ["offset": 1]).get()
    #expect(mac.spaceOrder == [2, 1, 3, 4])
    _ = try await provider.answer("mac.space.shift", ["position": 1]).get()
    #expect(mac.spaceOrder == [1, 2, 3, 4])
    _ = try await provider.answer("mac.space.move", ["from": 2, "to": 3]).get()
    #expect(mac.spaceOrder == [1, 3, 2, 4])
  }

  @Test func missingAnswersBeforeAndAfterDispatchAreDifferent() async throws {
    let arrange = "mac.window.arrange"
    let params: JSONValue = ["arrangement": "left"]
    // The menu cannot be read, then it is readable but the item is disabled.
    #expect(code(await call(arrange, params)) == .unavailable)
    mac.change { $0.windowMenus[1] = [.left: ArrangementItem(isEnabled: false)] }
    #expect(code(await call(arrange, params)) == .refused)
    #expect(mac.requests.isEmpty)

    mac.change {
      $0.windowMenus[1] = [.left: ArrangementItem(isEnabled: true)]
      $0.losesMenuPressReply = true
      $0.ignoresRaise = true
    }
    #expect(code(await call(arrange, params)) == .internal)
    #expect(code(await call("mac.window.focus", ["slot": 2, "id": 2])) == .internal)
    #expect(mac.requests == ["arrange left", "raise 2"])
    #expect(mac.focusedWindow == 1)
  }

  @Test func spaceDispatchUsesTypedReasons() async {
    let mac = FakeMac.oneDisplay()
    let provider = MacProvider(atelier: Atelier(mac), notifier: notifier)
    let cases: [(SpaceDispatch, RPCError.Code)] = [
      (.refused("blocked"), .refused),
      (.changed, .refused), (.unsupported("blocked"), .notSupported),
      (.unavailable("blocked"), .unavailable), (.uncertain("blocked"), .internal),
    ]
    for (dispatch, expected) in cases {
      mac.change { $0.switchResult = dispatch }
      #expect(code(await provider.answer("mac.space.next", nil)) == expected)
    }
    #expect(mac.currentSpace == 1)
    #expect(mac.requests == Array(repeating: "switch to 2", count: 5))
  }

  @Test func configUsesAppOverrideAndRetainsGoodSettings() async throws {
    let folder = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: folder) }
    let file = Atelier.configFile(environment: ["ATELIER_CONFIG": "~/other.toml"], home: folder)
    let provider = MacProvider(atelier: Atelier(mac, configFile: file), notifier: notifier)
    func config(_ action: String) async throws -> JSONValue {
      let method = "mac.config." + action
      let result = try await provider.answer(method, nil).get()
      checkResult(result, for: method)
      return result
    }
    #expect(try await config("path") == ["path": .string(folder.appending(path: "other.toml").path)])
    #expect(try await config("check") == ["valid": true, "problems": []])
    #expect(!FileManager.default.fileExists(atPath: file.path))
    #expect(try await config("init") == ["changed": true])
    let good = "theme = \"dark\"\n"
    try good.write(to: file, atomically: true, encoding: .utf8)
    #expect(try await config("init") == ["changed": false])
    #expect(try String(contentsOf: file, encoding: .utf8) == good)
    #expect(try await config("reload")["changed"] == true)
    #expect(try await config("show")["theme"] == "dark")
    let bindings = mac.hotKeys
    try "[keymap.global\n".write(to: file, atomically: true, encoding: .utf8)
    let check = try await config("check")
    #expect(check["valid"] == false)
    guard case .array(let problems)? = check["problems"] else {
      Issue.record("no problems")
      return
    }
    #expect(problems.first?["location"] == "line 1")
    #expect(problems.first?["message"] != nil)
    #expect(code(await provider.answer("mac.config.reload", nil)) == .refused)
    #expect(try await config("show")["theme"] == "dark")
    #expect(mac.hotKeys == bindings)

    // A bad setting is reported while the other bindings stay active.
    try "theme = \"sepia\"\n".write(to: file, atomically: true, encoding: .utf8)
    _ = try await config("reload")
    let unchanged = try await config("reload")
    #expect(unchanged["changed"] == false)
    let shown = try await config("show")
    #expect(shown["theme"] == "system")
    #expect(shown["problems"] == unchanged["problems"])
    guard case .array(let warnings)? = shown["problems"],
      case .string(let report)? = shown["report"]
    else {
      Issue.record("missing effective configuration or warnings")
      return
    }
    #expect(warnings.first?["location"] == "theme")
    #expect(warnings.first?["message"] != nil)
    #expect(report.contains("not shown in the menu"))
  }

  @Test func withoutAccessibilityCallsAreRefused() async {
    let provider = MacProvider(
      atelier: Atelier(FakeMac(hasAccessibility: false)), notifier: notifier)
    #expect(code(await provider.answer("mac.window.list", nil)) == .refused)
    #expect(code(await provider.answer("mac.space.focus", ["desktop": 1])) == .refused)
  }

  @Test(arguments: [
    (AtelierError.accessibilityRequired, RPCError.Code.refused),
    (.unavailable, .unavailable), (.busy, .unavailable), (.quitting, .unavailable),
    (.unsupported("x"), .notSupported),
    (.targetChanged("x"), .refused), (.refused("x"), .refused), (.failed("x"), .unavailable),
    (.uncertain("x"), .internal),
  ])
  func atelierErrorsBecomeTheServersCodes(error: AtelierError, code: RPCError.Code) {
    let converted = MacProvider.rpcError(error)
    #expect(converted.code == code)
    #expect(converted.message.contains(error.message))
  }
}

/// Notifies nobody, and keeps what it was asked to post.
final class FakeNotifier: Notifier, Sendable {
  let refusal = Mutex<String?>(nil)
  private let log = Mutex<[[String?]]>([])

  var posted: [[String?]] { log.withLock { $0 } }

  func notify(title: String, subtitle: String?, body: String?) async -> NotificationDelivery {
    log.withLock { $0.append([title, subtitle, body]) }
    guard let reason = refusal.withLock({ $0 }) else { return .delivered }
    return .notDelivered(reason)
  }
}
