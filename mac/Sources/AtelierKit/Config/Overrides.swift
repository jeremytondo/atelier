import Foundation
import TOMLDecoder

/// What the user's file says, read but not yet checked against the defaults.
/// TOML the parser cannot read fails the whole file with its line; anything
/// else wrong is a problem with one setting, which is left out.
struct Overrides: Equatable, Sendable {
  enum LeaderTarget: Equatable, Sendable {
    case command(String)
    case app(String, label: String?)
    case menu(String)
    case unbind
  }

  struct Entry<Target: Equatable & Sendable>: Equatable, Sendable {
    var key: String
    var target: Target
    var location: String
  }

  var navigation = NavigationSettings()
  var theme: String?
  var leaderKey: String?
  var leaderDelay: Double?
  /// `.some(nil)` for a leader that never times out.
  var leaderTimeout: Double??
  var windowListModifiers: String?
  var spaceListModifiers: String?
  var spaceListDelay: Double?
  var spaceListEnabled: Bool?
  var global: [Entry<String>] = []
  var leader: [Entry<LeaderTarget>] = []
  var problems: [Problem] = []

  static func parse(_ text: String) -> Result<Overrides, Problem> {
    let root: TOMLTable
    do {
      root = try TOMLTable(source: text)
    } catch {
      return .failure(Self.problem(from: error))
    }
    var overrides = Overrides()
    for key in root.keys {
      switch key {
      case "desktops", "apps", "setup":
        overrides.navigation.read(root, key: key, problems: &overrides.problems)
      case "theme": overrides.theme = overrides.string(root, key, at: key)
      case "leader": overrides.readLeader(root, key)
      case "window-list": overrides.readWindowList(root, key)
      case "space-list": overrides.readSpaceList(root, key)
      case "keymap": overrides.readKeymap(root, key)
      default: overrides.report(key, "is not a setting Atelier knows")
      }
    }
    return .success(overrides)
  }

  /// The parser says "(Line 12) ..." and that becomes the location.
  private static func problem(from error: TOMLError) -> Problem {
    let description = error.description
    if let match = description.firstMatch(of: #/^\(Line (\d+)\) /#) {
      return Problem(
        location: "line \(match.1)", message: String(description[match.range.upperBound...]))
    }
    return Problem(location: "file", message: description)
  }

  private mutating func report(_ location: String, _ message: String) {
    problems.append(Problem(location: location, message: message))
  }

  private mutating func readLeader(_ root: TOMLTable, _ key: String) {
    guard let table = table(root, key) else { return }
    for name in table.keys {
      let location = "leader \(name)"
      switch name {
      case "key": leaderKey = string(table, name, at: location)
      case "delay": leaderDelay = seconds(table, name, at: location)
      case "timeout":
        if (try? table.bool(forKey: name)) == false {
          leaderTimeout = .some(nil)
        } else if let value = seconds(table, name, at: location) {
          leaderTimeout = .some(value)
        }
      default: report(location, "is not a leader setting; the settings are key, delay, and timeout")
      }
    }
  }

  private mutating func readWindowList(_ root: TOMLTable, _ key: String) {
    guard let table = table(root, key) else { return }
    for name in table.keys {
      let location = "window-list \(name)"
      switch name {
      case "modifiers": windowListModifiers = string(table, name, at: location)
      default: report(location, "is not a window-list setting; the setting is modifiers")
      }
    }
  }

  private mutating func readSpaceList(_ root: TOMLTable, _ key: String) {
    guard let table = table(root, key) else { return }
    for name in table.keys {
      let location = "space-list \(name)"
      switch name {
      case "modifiers": spaceListModifiers = string(table, name, at: location)
      case "delay": spaceListDelay = seconds(table, name, at: location)
      case "enabled":
        spaceListEnabled = try? table.bool(forKey: name)
        if spaceListEnabled == nil { report(location, "must be true or false") }
      default:
        report(
          location, "is not a space-list setting; the settings are modifiers, delay, and enabled")
      }
    }
  }

  private mutating func readKeymap(_ root: TOMLTable, _ key: String) {
    guard let keymap = table(root, key) else { return }
    for name in keymap.keys {
      switch name {
      case "global":
        guard let table = table(keymap, "global", in: "keymap") else { continue }
        for chord in table.keys {
          let location = "keymap.global \"\(chord)\""
          guard let value = try? table.string(forKey: chord) else {
            report(location, "must be a command such as \"windows select 1\", or \"unbind\"")
            continue
          }
          global.append(Entry(key: chord, target: value, location: location))
        }
      case "leader":
        guard let table = table(keymap, "leader", in: "keymap") else { continue }
        for sequence in table.keys {
          let location = "keymap.leader \"\(sequence)\""
          if let value = try? table.string(forKey: sequence) {
            leader.append(
              Entry(
                key: sequence, target: value == "unbind" ? .unbind : .command(value),
                location: location))
          } else if let binding = try? table.table(forKey: sequence) {
            guard let target = leaderTarget(binding, at: location) else { continue }
            leader.append(Entry(key: sequence, target: target, location: location))
          } else {
            report(
              location,
              "use a command, \"unbind\", { menu = \"Name\" }, or { app = \"Mail\" }")
          }
        }
      default: report("keymap.\(name)", "is not a keymap; the keymaps are global and leader")
      }
    }
  }

  private mutating func leaderTarget(_ binding: TOMLTable, at location: String) -> LeaderTarget? {
    func text(_ field: String) -> String? {
      guard let raw = try? binding.string(forKey: field) else { return nil }
      let value = raw.trimmingCharacters(in: .whitespacesAndNewlines)
      guard !value.isEmpty, !value.contains(where: \.isNewline) else { return nil }
      return value
    }
    if binding.keys == ["menu"] {
      guard let label = text("menu") else {
        report(location, "menu must be a nonempty name in quotes")
        return nil
      }
      return .menu(label)
    }
    guard binding.keys.allSatisfy({ $0 == "app" || $0 == "label" }) else {
      report(location, "use either menu alone or app with an optional label")
      return nil
    }
    guard let app = text("app"), MacProvider.isPlainAppName(app) else {
      report(location, "app must be a nonempty app name or bundle ID in quotes")
      return nil
    }
    let label = text("label")
    if binding.keys.contains("label"), label == nil {
      report(location, "label must be nonempty text in quotes")
      return nil
    }
    return .app(app, label: label)
  }

  private mutating func table(_ parent: TOMLTable, _ key: String, in path: String? = nil)
    -> TOMLTable?
  {
    guard let table = try? parent.table(forKey: key) else {
      report(path.map { "\($0).\(key)" } ?? key, "must be a table, written as [\(key)]")
      return nil
    }
    return table
  }

  private mutating func string(_ table: TOMLTable, _ key: String, at location: String) -> String? {
    guard let value = try? table.string(forKey: key) else {
      report(location, "must be text in quotes")
      return nil
    }
    return value
  }

  private mutating func seconds(_ table: TOMLTable, _ key: String, at location: String) -> Double? {
    if let value = try? table.float(forKey: key) { return value }
    if let value = try? table.integer(forKey: key) { return Double(value) }
    report(location, "must be a number of seconds")
    return nil
  }
}
