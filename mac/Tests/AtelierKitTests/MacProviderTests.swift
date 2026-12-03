import Foundation
import MacOS
import Synchronization
import Testing

@testable import AtelierKit
@testable import ServerLink

/// The `mac.*` methods Atelier offers the Atelier server, on a FakeMac.
/// `Tests/Fixtures` holds JSON the server's own tests use too, as they do the
/// registration resource.
@Suite struct MacProviderTests {
  private static func fixture(_ name: String) throws -> JSONValue {
    let url = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
      .appending(path: "Fixtures/\(name)")
    return try JSONValue(parsing: Data(contentsOf: url))
  }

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
    await provider.answer(method, params)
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

  @Test func everyRegisteredMethodIsAnswered() async {
    guard case .array(let methods)? = MacProvider.registration["methods"] else {
      Issue.record("no methods")
      return
    }
    for case .string(let name)? in methods.map({ $0["name"] }) {
      #expect(code(await call(name, ["no_such_param": 1])) == .badRequest, "\(name)")
    }
  }

  @Test func aForwardedNotifyRoundTrips() async throws {
    let fixture = try Self.fixture("mac-notify.json")
    guard let request = fixture["request"], let expected = fixture["response"],
      case .request(let id, let method, let params)? = RPCMessage(request.encoded)
    else {
      Issue.record("the fixture's request is not a request")
      return
    }
    let answer = RPCMessage.encodeResponse(id: id, await call(method, params))
    #expect(try JSONValue(parsing: answer) == expected)
    #expect(notifier.posted == [["ws1 build done", nil, "All 42 tests passed"]])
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
    #expect(try await provider.answer("mac.window.list", nil).get() == empty)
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
    (.unavailable, .unavailable), (.busy, .unavailable), (.unsupported("x"), .notSupported),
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
