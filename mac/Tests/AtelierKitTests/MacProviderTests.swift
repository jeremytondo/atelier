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
      nil, [:], ["api_revision": 6, "api_min_revision": 5], ["api_revision": 7],
      ["api_revision": 8, "api_min_revision": 8],
    ]
    for status in incompatible {
      #expect(throws: RPCError.self) { try MacProvider.registration(for: status, method: method) }
    }
    let status: JSONValue = ["api_revision": 7, "api_min_revision": 7]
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
        let mac = FakeMac(focusedWindow: 1, windows: [window(1), window(2)])
        mac.change { $0.installed = [safari] }
        let provider = MacProvider(atelier: Atelier(mac), notifier: FakeNotifier())
        let answer = try await provider.answer(name, example["params"]).get()
        checkResult(answer, for: name)
        #expect(answer == example["result"], "\(name)")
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

  @Test func appsOpenByNameOrBundleIdentifier() async throws {
    let notes = AppReference(
      url: URL(filePath: "/System/Applications/Notes.app"), bundleID: "com.apple.Notes",
      name: "Notes")
    mac.change { $0.installed = [notes] }
    let opened: JSONValue = ["opened": true, "name": "Notes", "bundle_id": "com.apple.Notes"]
    #expect(try await call("mac.app.open", ["name": "Notes"]).get() == opened)
    #expect(try await call("mac.app.open", ["bundle_id": "com.apple.Notes"]).get() == opened)
    #expect(mac.state.withLock(\.launches) == ["Notes", "Notes"])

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
    mac.change { $0.apps[90] = (downloaded, false) }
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

    #expect(try await call("mac.window.focus", ["slot": 2]).get() == ["focused": true])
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
    (.targetChanged("x"), .unavailable), (.failed("x"), .unavailable),
    (.uncertain("x"), .internal), (.desktopCreated(1, then: "x"), .internal),
  ])
  func atelierErrorsBecomeTheServersCodes(error: AtelierError, code: RPCError.Code) {
    let converted = MacProvider.rpcError(error)
    #expect(converted.code == code)
    #expect(converted.message == error.message)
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
