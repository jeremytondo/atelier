import Foundation
import MacOS
import ServerLink
import Synchronization

/// The `mac.*` methods Atelier offers the Atelier server on this Mac, and
/// their answers. Each runs the same command the keys and `atelier-mac` do,
/// so a remote host or an agent calling `mac.window.focus` gets what
/// `atelier-mac windows select` would. The server checks params against the
/// closed schemas in `registration` before forwarding a call. The provider
/// also checks its arguments before looking up targets on the Mac.
///
/// The server enforces each method's access before forwarding it. Only a
/// connection known to enforce that policy may receive the registration.
final class MacProvider: Sendable {
  let atelier: Atelier
  let notifier: any Notifier
  /// Seconds, for `notifications`.
  private let now: @Sendable () -> Double
  /// `mac.notify` takes a burst of 5, then one every 2 seconds, so no caller
  /// can bury the Mac in notifications.
  private let notifications = Mutex(TokenBucket(burst: 5, interval: 2))

  init(
    atelier: Atelier, notifier: any Notifier,
    now: @escaping @Sendable () -> Double = { Date.now.timeIntervalSinceReferenceDate }
  ) {
    self.atelier = atelier
    self.notifier = notifier
    self.now = now
  }

  /// Answers one forwarded call.
  func answer(_ method: String, _ params: JSONValue?) async -> Result<JSONValue, RPCError> {
    do throws(RPCError) {
      return .success(try await run(method, params))
    } catch {
      return .failure(error)
    }
  }

  private func run(_ method: String, _ params: JSONValue?) async throws(RPCError) -> JSONValue {
    switch method {
    case "mac.notify":
      let p = try Params(params)
      let title = try p.string("title")
      guard let title, !title.isEmpty else {
        throw RPCError(.badRequest, "title must not be empty", field: "title")
      }
      let subtitle = try p.string("subtitle")
      let body = try p.string("body")
      let at = now()
      guard notifications.withLock({ $0.take(at: at) }) else {
        throw RPCError(
          .unavailable, "Atelier has posted too many notifications; try again shortly.")
      }
      switch await notifier.notify(title: title, subtitle: subtitle, body: body) {
      case .delivered: return ["delivered": true]
      case .notDelivered(let reason): return ["delivered": false, "reason": .string(reason)]
      }

    case "mac.app.open":
      let p = try Params(params)
      let (field, reference) = try p.exactlyOne("bundle_id", "name", p.string)
      let mac = atelier.runner.mac
      let found: AppReference?
      if field == "name" {
        // Only a name: a path would open whatever is there.
        guard Self.isPlainAppName(reference) else {
          throw RPCError(.badRequest, "name must be an app's name, not a path", field: field)
        }
        found = mac.findApp(named: reference)
      } else {
        // Launch Services knows apps anywhere on disk, such as one just
        // downloaded, so only one in the usual folders or already running.
        found = mac.findApp(bundleID: reference).flatMap { app in
          app.isInAppFolder || mac.runningApp(app) != nil ? app : nil
        }
      }
      guard let app = found else {
        throw RPCError(.notFound, "No app \(reference) was found on this Mac.", field: field)
      }
      guard await mac.launch(app) != nil else {
        throw RPCError(.unavailable, "macOS would not launch \(app.name).")
      }
      var result: [String: JSONValue] = ["opened": true, "name": .string(app.name)]
      if let bundleID = app.bundleID { result["bundle_id"] = .string(bundleID) }
      return .object(result)

    case "mac.space.list":
      let list = try await kit { () async throws(AtelierError) in try await atelier.spaces.list() }
      return Self.json(list)

    case "mac.space.focus":
      let p = try Params(params)
      let (field, target) = try p.exactlyOne("position", "desktop", p.int)
      guard target >= 1 else {
        throw RPCError(.badRequest, "\(field) counts from 1", field: field)
      }
      let spaces = try await kit { () async throws(AtelierError) in
        try await atelier.spaces.list()
      }
      let exists =
        field == "position"
        ? spaces.spaces.indices.contains(target - 1)
        : spaces.spaces.contains(where: { $0.desktopNumber == target })
      guard exists else {
        throw RPCError(
          .notFound,
          field == "position"
            ? "The display has no Space at position \(target); it has \(spaces.spaces.count)."
            : "The display has no Desktop \(target).",
          field: field)
      }
      let outcome = try await kit { () async throws(AtelierError) -> Outcome in
        if field == "position" { return try await atelier.spaces.select(position: target) }
        return try await atelier.desktops.select(number: target)
      }
      return ["changed": .bool(outcome == .changed)]

    case "mac.window.list":
      let list = try await kit { () async throws(AtelierError) in try await atelier.windows.list() }
      return Self.json(list)

    case "mac.window.focus":
      let p = try Params(params)
      guard let slot = try p.int("slot") else {
        throw RPCError(.badRequest, "slot is required", field: "slot")
      }
      guard slot >= 1 else { throw RPCError(.badRequest, "slot counts from 1", field: "slot") }
      // Unchanged when there is no window in the slot, or no Desktop showing.
      let outcome = try await kit { () async throws(AtelierError) in
        try await atelier.windows.select(slot)
      }
      guard outcome == .changed else {
        throw RPCError(
          .notFound, "The current Desktop has no window in slot \(slot).", field: "slot")
      }
      return ["focused": true]

    default:
      throw RPCError(.notFound, "Atelier has no method \(method).")
    }
  }

  /// An app's name alone, which cannot be read as a path.
  static func isPlainAppName(_ name: String) -> Bool {
    !name.contains("/") && !name.hasPrefix("~") && !name.hasPrefix(".") && !name.contains("..")
  }

  /// Runs an AtelierKit command, turning its error into the server's terms.
  private func kit<T>(_ body: () async throws(AtelierError) -> T) async throws(RPCError) -> T {
    do throws(AtelierError) {
      return try await body()
    } catch {
      throw Self.rpcError(error)
    }
  }

  static func rpcError(_ error: AtelierError) -> RPCError {
    switch error {
    case .accessibilityRequired: RPCError(.refused, error.message)
    case .unsupported: RPCError(.notSupported, error.message)
    case .unavailable, .busy, .quitting, .targetChanged, .failed:
      RPCError(.unavailable, error.message)
    case .uncertain, .desktopCreated: RPCError(.internal, error.message)
    }
  }

  static func json(_ list: SpaceList) -> JSONValue {
    [
      "display": .string(list.display),
      "spaces": .array(
        list.spaces.enumerated().map { index, space -> JSONValue in
          var item: [String: JSONValue] = [
            "position": .int(index + 1), "id": .int(Int(clamping: space.id)),
            "name": .string(space.name), "current": .bool(space.isCurrent),
          ]
          if let number = space.desktopNumber { item["desktop_number"] = .int(number) }
          return .object(item)
        }),
    ]
  }

  static func json(_ list: WindowList) -> JSONValue {
    guard case .desktop(let windows, _) = list else { return ["on_desktop": false, "windows": []] }
    return [
      "on_desktop": true,
      "windows": .array(
        windows.enumerated().map { index, window -> JSONValue in
          [
            "slot": .int(index + 1), "id": .int(Int(window.id)), "app": .string(window.app),
            "title": .string(window.title), "focused": .bool(window.isFocused),
            "visible": .bool(window.isVisible),
          ]
        }),
    ]
  }
}

extension MacProvider {
  /// Check each new connection, including when an upgrade left a previous
  /// core running. Never send even a partial namespace to an older server.
  static func registration(for status: JSONValue?, method: JSONValue) throws(RPCError)
    -> JSONValue
  {
    let item = method["params"]?["properties"]?["methods"]?["items"]
    guard case .int(let revision)? = status?["api_revision"], revision >= 7,
      case .int(let minimum)? = status?["api_min_revision"], (1...7).contains(minimum),
      method["name"] == "provider.register", method["available"] == true,
      case .array(let required)? = item?["required"], required.contains("access"),
      case .array(let access)? = item?["properties"]?["access"]?["enum"],
      access.contains("admitted"), access.contains("local_only")
    else {
      throw RPCError(
        .notSupported,
        "Mac commands require API revision 7 with provider access checks. Update Atelier and restart the local server.")
    }
    return registration
  }

  /// `provider.register`'s params: the namespace and each method's summary,
  /// safety, and closed JSON Schemas, which the server publishes in
  /// `help.all` and `/llms.txt`. The one copy is `provider-register.json`
  /// beside this file, a resource of the package, which the Go server's tests
  /// register too. A bundle without it, or with it broken, is a build gone
  /// wrong, so it stops the app at once.
  static let registration: JSONValue = {
    guard let url = Bundle.module.url(forResource: "provider-register", withExtension: "json")
    else { fatalError("Atelier's resources lack provider-register.json.") }
    let registration: JSONValue
    do {
      registration = try JSONValue(parsing: Data(contentsOf: url))
    } catch {
      fatalError("provider-register.json could not be read: \(error)")
    }
    guard registration["namespace"] == "mac", case .array(let methods)? = registration["methods"],
      !methods.isEmpty
    else {
      fatalError("provider-register.json is not the mac namespace's registration.")
    }
    return registration
  }()
}

/// Keep explicit nulls so typed fields reject them even when optional.
private struct Params {
  let values: [String: JSONValue]

  init(_ params: JSONValue?) throws(RPCError) {
    switch params {
    case nil, .null?: values = [:]
    case .object(let object)?: values = object
    default: throw RPCError(.badRequest, "params must be an object")
    }
  }

  func string(_ key: String) throws(RPCError) -> String? {
    switch values[key] {
    case nil: return nil
    case .string(let value)?: return value
    default: throw RPCError(.badRequest, "\(key) must be a string", field: key)
    }
  }

  func int(_ key: String) throws(RPCError) -> Int? {
    switch values[key] {
    case nil: return nil
    case .int(let value)?: return value
    default: throw RPCError(.badRequest, "\(key) must be an integer", field: key)
    }
  }

  /// Which of two params was given, and its value read with `read`, when
  /// exactly one was.
  func exactlyOne<T>(
    _ a: String, _ b: String, _ read: (String) throws(RPCError) -> T?
  ) throws(RPCError) -> (String, T) {
    let first = try read(a)
    let second = try read(b)
    switch (first, second) {
    case (let value?, .none): return (a, value)
    case (.none, let value?): return (b, value)
    default:
      throw RPCError(.badRequest, "give exactly one of \(a) and \(b)", field: first == nil ? a : b)
    }
  }
}

/// A token bucket with no timer: what was spent comes back by the time
/// between takes.
struct TokenBucket {
  let burst: Double
  /// Seconds for one token to come back.
  let interval: Double
  private var tokens: Double
  private var last: Double?

  init(burst: Double, interval: Double) {
    self.burst = burst
    self.interval = interval
    tokens = burst
  }

  /// Takes a token at `now`, in seconds, when there is one.
  mutating func take(at now: Double) -> Bool {
    if let last { tokens = min(burst, tokens + max(0, now - last) / interval) }
    last = now
    guard tokens >= 1 else { return false }
    tokens -= 1
    return true
  }
}
