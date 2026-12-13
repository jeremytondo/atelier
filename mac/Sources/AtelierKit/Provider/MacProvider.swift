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
      let delivery = try await command { () async throws(AtelierError) in
        let at = self.now()
        guard self.notifications.withLock({ $0.take(at: at) }) else {
          throw .failed("Atelier has posted too many notifications; try again shortly.")
        }
        return await self.notifier.notify(title: title, subtitle: subtitle, body: body)
      }
      switch delivery {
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
      let pid = try await command { await mac.launch(app) }
      guard pid != nil else {
        throw RPCError(.unavailable, "macOS would not launch \(app.name).")
      }
      var result: [String: JSONValue] = ["opened": true, "name": .string(app.name)]
      if let bundleID = app.bundleID { result["bundle_id"] = .string(bundleID) }
      return .object(result)

    case "mac.space.list":
      let list = try await kit { () async throws(AtelierError) in try await atelier.spaces.list() }
      guard list.spaces.allSatisfy({ Int(exactly: $0.id) != nil }) else {
        throw RPCError(.notSupported, "A Space ID exceeds the supported integer range.")
      }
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

    case "mac.window.focus", "mac.window.cycle", "mac.window.move", "mac.window.arrange":
      return try await window(method, Params(params))

    case "mac.space.next", "mac.space.previous", "mac.space.move", "mac.space.shift":
      return try await navigate(method, Params(params))

    case "mac.desktop.create":
      return try await createDesktop()

    case "mac.desktop.delete":
      let id = try Params(params).positive("id")
      let destination = try await kit { () async throws(AtelierError) in
        try await atelier.desktops.workspace.deleteDesktop(expecting: UInt64(id))
      }
      guard let target = Int(exactly: destination) else {
        throw RPCError(.internal, "Deleted Desktop \(id). Windows moved to Desktop ID \(destination).")
      }
      return ["id": .int(id), "destination_id": .int(target)]

    case "mac.quick_app.list":
      await atelier.config.ready()
      let apps = await atelier.quickApps.list()
      return ["apps": .array(apps.map(Self.json))]

    case "mac.quick_app.toggle":
      return try await toggle(Params(params))

    case "mac.config.show":
      let report = await atelier.config.show()
      return [
        "report": .string(report.text), "theme": .string(report.configuration.theme.rawValue),
        "problems": Self.problems(report.problems),
      ]

    case "mac.config.check":
      let report = await atelier.config.check()
      return ["valid": .bool(report.problems.isEmpty), "problems": Self.problems(report.problems)]

    case "mac.config.path":
      guard let file = atelier.config.file else { throw Self.rpcError(ConfigStore.noFile) }
      return ["path": .string(file.path)]

    case "mac.config.init":
      let outcome = try await kit { () async throws(AtelierError) in
        try await atelier.config.initialize()
      }
      return ["changed": .bool(outcome == .changed)]

    case "mac.config.reload":
      let result = try await kit { () async throws(AtelierError) in
        try await atelier.config.reload()
      }
      return ["changed": .bool(result.outcome == .changed), "problems": Self.problems(result.problems)]

    default:
      throw RPCError(.notFound, "Atelier has no method \(method).")
    }
  }

  /// An app's name alone, which cannot be read as a path.
  static func isPlainAppName(_ name: String) -> Bool {
    !name.contains("/") && !name.hasPrefix("~") && !name.hasPrefix(".") && !name.contains("..")
  }

  /// Actions that go straight to macOS need the same admission check as
  /// commands that already go through a native subject.
  private func command<T: Sendable>(
    _ action: @Sendable () async throws(AtelierError) -> T
  ) async throws(RPCError) -> T {
    try await kit { () async throws(AtelierError) in
      try await atelier.runner.workspace.runCommand(action)
    }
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
    case .accessibilityRequired, .targetChanged, .refused: RPCError(.refused, error.message)
    case .unsupported: RPCError(.notSupported, error.message)
    case .unavailable, .busy, .quitting, .failed:
      RPCError(.unavailable, error.message)
    case .uncertain:
      RPCError(.internal, "Completion uncertain. \(error.message) Check the current state before retrying.")
    case .incomplete, .desktopCreated: RPCError(.internal, error.message)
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

  func positive(_ key: String) throws(RPCError) -> Int {
    guard let value = try int(key), value > 0 else {
      throw RPCError(.badRequest, "Give a positive integer for \(key).", field: key)
    }
    return value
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

extension MacProvider {
  private func window(_ method: String, _ p: Params) async throws(RPCError) -> JSONValue {
    let workspace = atelier.windows.workspace
    let action: WindowAction
    switch method {
    case "mac.window.focus":
      let slot = try p.positive("slot")
      let id: UInt32?
      if let value = try p.int("id") {
        guard value > 0, let target = UInt32(exactly: value) else {
          throw RPCError(.badRequest, "Give a listed window ID.", field: "id")
        }
        id = target
      } else {
        id = nil
      }
      action = try await kit { () async throws(AtelierError) in
        try await workspace.selectWindow(slot, expecting: id)
      }
    case "mac.window.cycle":
      let direction: CycleDirection
      switch try p.string("direction") {
      case "next": direction = .next
      case "previous": direction = .previous
      default: throw RPCError(.badRequest, "Choose next or previous.", field: "direction")
      }
      action = try await kit { () async throws(AtelierError) in
        try await workspace.cycleWindow(direction)
      }
    case "mac.window.move":
      let (field, value) = try p.exactlyOne("offset", "slot", p.int)
      if field == "slot", value < 1 {
        throw RPCError(.badRequest, "Slots count from 1.", field: field)
      }
      action = try await kit { () async throws(AtelierError) in
        try await workspace.moveFocusedWindow(field == "slot" ? .toSlot(value) : .by(value))
      }
    default:
      guard let name = try p.string("arrangement"), let arrangement = Arrangement(rawValue: name)
      else { throw RPCError(.badRequest, "Unknown arrangement.", field: "arrangement") }
      let outcome = try await kit { () async throws(AtelierError) in
        try await atelier.windows.arrange(arrangement)
      }
      return ["changed": .bool(outcome == .changed)]
    }

    let changed: Bool
    switch action {
    case .notDesktop:
      throw RPCError(.notFound, "Switch to a Desktop to work with numbered windows.")
    case .missing:
      if method == "mac.window.focus" {
        throw RPCError(.notFound, "The current Desktop has no window in that slot.", field: "slot")
      }
      throw RPCError(.notFound, "No eligible window. Check mac.window.list on this Desktop.")
    case .changed: changed = true
    case .alreadyFocused, .unchanged: changed = false
    }
    if method == "mac.window.focus" { return ["focused": true, "changed": .bool(changed)] }
    return ["changed": .bool(changed)]
  }

  private func navigate(_ method: String, _ p: Params) async throws(RPCError) -> JSONValue {
    let spaces = atelier.spaces
    let outcome: Outcome
    switch method {
    case "mac.space.next":
      outcome = try await kit { () async throws(AtelierError) in try await spaces.next() }
    case "mac.space.previous":
      outcome = try await kit { () async throws(AtelierError) in try await spaces.previous() }
    case "mac.space.move":
      let from = try p.positive("from")
      let to = try p.positive("to")
      outcome = try await kit { () async throws(AtelierError) in
        try await spaces.move(from: from, to: to)
      }
    default:
      let (field, value) = try p.exactlyOne("offset", "position", p.int)
      if field == "position", value < 1 {
        throw RPCError(.badRequest, "Positions count from 1.", field: field)
      }
      outcome = try await kit { () async throws(AtelierError) -> Outcome in
        if field == "offset" { return try await spaces.move(by: value) }
        return try await spaces.move(to: value)
      }
    }
    return ["changed": .bool(outcome == .changed)]
  }

  private func createDesktop() async throws(RPCError) -> JSONValue {
    let created: UInt64
    let reason: String?
    do throws(AtelierError) {
      created = try await atelier.desktops.workspace.newDesktop()
      reason = nil
    } catch .desktopCreated(let id, let message) {
      created = id
      reason = message
    } catch {
      throw Self.rpcError(error)
    }
    guard let id = Int(exactly: created) else {
      throw RPCError(.internal, "Created Desktop \(created). Check Spaces before doing anything else.")
    }
    var result: [String: JSONValue] = ["id": .int(id), "switched": .bool(reason == nil)]
    if let reason { result["reason"] = .string(reason) }
    return .object(result)
  }

  private static func json(_ app: QuickAppInfo) -> JSONValue {
    var item: [String: JSONValue] = ["app": .string(app.app), "shown": .bool(app.isShown)]
    if let name = app.name { item["name"] = .string(name) }
    if let leader = app.leader { item["leader"] = .string(leader) }
    if let shortcut = app.shortcut { item["shortcut"] = .string(shortcut) }
    if let problem = app.problem { item["problem"] = .string(problem) }
    return .object(item)
  }

  private func toggle(_ params: Params) async throws(RPCError) -> JSONValue {
    guard let selector = try params.string("app"), !selector.isEmpty else {
      throw RPCError(.badRequest, "Give a configured Quick App.", field: "app")
    }
    // Resolve only configured references. A caller's path is never opened
    // or looked up. Prefer an exact binding, just like the native shortcut.
    let settings = await atelier.config.show().configuration.quickApps
    let mac = atelier.runner.mac
    let exact = settings.filter { $0.app == selector }
    let matches = exact.isEmpty ? settings.filter { setting in
      guard let app = mac.findApp(setting.app) else { return false }
      return app.name == selector || app.bundleID == selector || app.url.path == selector
    } : exact
    guard let match = matches.first else {
      throw RPCError(.notFound, "No such Quick App. Check mac.quick_app.list.", field: "app")
    }
    guard matches.count == 1 else {
      throw RPCError(.badRequest, "Ambiguous Quick App. Use its configured reference.", field: "app")
    }
    guard let app = mac.findApp(match.app) else {
      throw RPCError(.notFound, QuickApps.notFound(match.app), field: "app")
    }
    let shown = try await kit { () async throws(AtelierError) in
      try await atelier.quickApps.workspace.toggleQuickApp(app, size: match.size)
    }
    return ["app": .string(match.app), "shown": .bool(shown)]
  }

  private static func problems(_ problems: [Problem]) -> JSONValue {
    .array(problems.map { ["location": .string($0.location), "message": .string($0.message)] })
  }
}
