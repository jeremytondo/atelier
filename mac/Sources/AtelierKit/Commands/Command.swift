import Foundation
import MacOS

/// Native key binding grammar. These words are persisted in TOML and
/// independent of the CLI and both wire protocols.
package enum Command: Hashable, Sendable {
  case windowsList
  case windowsSelect(Int)
  case windowsCycle(CycleDirection)
  case windowsMove(WindowMove)
  case windowsArrange(Arrangement)
  case spacesList
  case spacesNext
  case spacesPrevious
  case spacesSelect(Int)
  case spacesMove(from: Int, to: Int)
  case spacesMoveBy(Int)
  case spacesMoveTo(Int)
  case desktopsNew
  case desktopsSelect(Int)
  case desktopsDelete
  case quickAppsList
  case quickAppsToggle(String)
  case configShow
  case configCheck
  case configPath
  case configInit
  case configReload
  case doctor
  case quit

  package init?(words: String) {
    let parts = words.split(whereSeparator: \.isWhitespace).map(String.init)
    guard !parts.isEmpty else { return nil }
    // A no-argument binding could also be written as one dotted word.
    let name = parts.count == 1
      ? parts[0].replacingOccurrences(of: ".", with: " ")
      : parts.prefix(2).joined(separator: " ")
    let arguments = Array(parts.dropFirst(2))
    let number = arguments.count == 1 ? Int(arguments[0]) : nil
    let second = arguments.count == 2 ? Int(arguments[1]) : nil
    switch (name, arguments.first, arguments.count) {
    case ("windows list", nil, _): self = .windowsList
    case ("windows select", _, 1):
      guard let number else { return nil }
      self = .windowsSelect(number)
    case ("windows cycle", "next", 1): self = .windowsCycle(.next)
    case ("windows cycle", "previous", 1): self = .windowsCycle(.previous)
    case ("windows move", "by", 2):
      guard let second else { return nil }
      self = .windowsMove(.by(second))
    case ("windows move", "to", 2):
      guard let second else { return nil }
      self = .windowsMove(.toSlot(second))
    case ("windows arrange", _, 1):
      guard let arrangement = Arrangement(rawValue: arguments[0]) else { return nil }
      self = .windowsArrange(arrangement)
    case ("spaces list", nil, _): self = .spacesList
    case ("spaces next", nil, _): self = .spacesNext
    case ("spaces previous", nil, _): self = .spacesPrevious
    case ("spaces select", _, 1):
      guard let number else { return nil }
      self = .spacesSelect(number)
    case ("spaces move", "by", 2):
      guard let second else { return nil }
      self = .spacesMoveBy(second)
    case ("spaces move", "to", 2):
      guard let second else { return nil }
      self = .spacesMoveTo(second)
    case ("spaces move", _, 2):
      guard let from = Int(arguments[0]), let second else { return nil }
      self = .spacesMove(from: from, to: second)
    case ("desktops new", nil, _): self = .desktopsNew
    case ("desktops select", _, 1):
      guard let number else { return nil }
      self = .desktopsSelect(number)
    case ("desktops delete", nil, _): self = .desktopsDelete
    case ("quick-apps list", nil, _): self = .quickAppsList
    case ("quick-apps toggle", .some, _): self = .quickAppsToggle(arguments.joined(separator: " "))
    case ("config show", nil, _): self = .configShow
    case ("config check", nil, _): self = .configCheck
    case ("config path", nil, _): self = .configPath
    case ("config init", nil, _): self = .configInit
    case ("config reload", nil, _): self = .configReload
    case ("doctor", nil, _): self = .doctor
    case ("quit", nil, _): self = .quit
    default: return nil
    }
  }

  /// The same words used in configuration reports.
  package var words: String {
    switch self {
    case .windowsList: "windows list"
    case .windowsSelect(let slot): "windows select \(slot)"
    case .windowsCycle(.next): "windows cycle next"
    case .windowsCycle(.previous): "windows cycle previous"
    case .windowsMove(.by(let offset)): "windows move by \(offset)"
    case .windowsMove(.toSlot(let slot)): "windows move to \(slot)"
    case .windowsArrange(let arrangement): "windows arrange \(arrangement.rawValue)"
    case .spacesList: "spaces list"
    case .spacesNext: "spaces next"
    case .spacesPrevious: "spaces previous"
    case .spacesSelect(let position): "spaces select \(position)"
    case .spacesMove(let from, let to): "spaces move \(from) \(to)"
    case .spacesMoveBy(let offset): "spaces move by \(offset)"
    case .spacesMoveTo(let position): "spaces move to \(position)"
    case .desktopsNew: "desktops new"
    case .desktopsSelect(let number): "desktops select \(number)"
    case .desktopsDelete: "desktops delete"
    case .quickAppsList: "quick-apps list"
    case .quickAppsToggle(let app): "quick-apps toggle \(app)"
    case .configShow: "config show"
    case .configCheck: "config check"
    case .configPath: "config path"
    case .configInit: "config init"
    case .configReload: "config reload"
    case .doctor: "doctor"
    case .quit: "quit"
    }
  }

  /// A query answers; it has nothing to do for a key.
  package var isQuery: Bool {
    switch self {
    case .windowsList, .spacesList, .quickAppsList, .configShow, .configCheck, .configPath, .doctor:
      true
    default: false
    }
  }

  /// What a menu calls it.
  package var label: String {
    switch self {
    case .windowsList: "Window List"
    case .windowsSelect(let slot): "Window \(slot)"
    case .windowsCycle(.next): "Next Window"
    case .windowsCycle(.previous): "Previous Window"
    case .windowsMove(.by(1)): "Move Later"
    case .windowsMove(.by(-1)): "Move Earlier"
    case .windowsMove(.by(let offset)):
      offset > 0 ? "Move \(offset) Later" : "Move \(offset.magnitude) Earlier"
    case .windowsMove(.toSlot(let slot)): "Move to \(slot)"
    case .windowsArrange(let arrangement): arrangement.label
    case .spacesList: "Space List"
    case .spacesNext: "Next Space"
    case .spacesPrevious: "Previous Space"
    case .spacesSelect(let position): "Space \(position)"
    case .spacesMove(let from, let to): "Move Space \(from) to \(to)"
    case .spacesMoveBy(1): "Move Space Later"
    case .spacesMoveBy(-1): "Move Space Earlier"
    case .spacesMoveBy(let offset):
      offset > 0 ? "Move Space \(offset) Later" : "Move Space \(offset.magnitude) Earlier"
    case .spacesMoveTo(let position): "Move Space to \(position)"
    case .desktopsNew: "New Desktop"
    case .desktopsSelect(let number): "Desktop \(number)"
    case .desktopsDelete: "Delete Desktop"
    case .quickAppsList: "Quick App List"
    case .quickAppsToggle(let app): app
    case .configShow: "Show Configuration"
    case .configCheck: "Check Configuration"
    case .configPath: "Configuration Path"
    case .configInit: "Create Configuration"
    case .configReload: "Reload Configuration"
    case .doctor: "Doctor"
    case .quit: "Quit Atelier"
    }
  }
}
