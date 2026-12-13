import Foundation
import MacOS

/// A configuration as `config show` and `config check` describe it.
public struct ConfigReport: Sendable {
  let file: URL?
  let configuration: Configuration
  /// Why the file was refused, if it was.
  public let rejection: Problem?

  public var problems: [Problem] {
    configuration.problems + (rejection.map { [$0] } ?? [])
  }

  /// The leader key as the HUD writes keys, such as ⌥Space; nil when unbound.
  public var leaderKey: String? { leaderKeyPieces?.joined() }

  /// The same key as `KeyGrammar` takes it apart, for drawing as keycaps: `⌥`, `Space`.
  public var leaderKeyPieces: [String]? { configuration.leader.chord.map(KeyGrammar.pieces) }

  /// The modifiers that show the window list while held, such as ⌥⌘.
  public var windowListModifiers: String { windowListModifierPieces.joined() }

  public var windowListModifierPieces: [String] {
    KeyGrammar.pieces(configuration.windowListModifiers)
  }

  /// The modifiers that show the list of Spaces while held, such as ⌥, for
  /// drawing as keycaps; nil when that list is turned off.
  public var spaceListModifierPieces: [String]? {
    configuration.spaceList.isEnabled ? KeyGrammar.pieces(configuration.spaceList.modifiers) : nil
  }

  /// The file as a person would write it, with `~` for the home folder.
  public var filePath: String? {
    file.map { ($0.path as NSString).abbreviatingWithTildeInPath }
  }

  public var text: String {
    var lines: [String] = []
    if let file, FileManager.default.fileExists(atPath: file.path) {
      lines.append("File: \(file.path)")
    } else {
      lines.append("File: none at \(file?.path ?? "any path"); the built-in defaults are in effect")
    }
    if !problems.isEmpty {
      lines.append("Problems:")
      lines += problems.map { "  \($0.text)" }
    }
    lines.append("Theme: \(configuration.theme.rawValue)")
    let leader = configuration.leader
    let closes =
      leader.timeout.map { "closes after \(Self.seconds($0)) of inactivity" }
      ?? "never closes on its own"
    lines.append(
      "Leader: \(leaderKey ?? "unbound"); \(Self.appears(after: leader.delay)); \(closes)")
    lines.append("Window list: hold \(windowListModifiers)")
    let spaceList = configuration.spaceList
    lines.append(
      spaceList.isEnabled
        ? "Space list: hold \(KeyGrammar.describe(spaceList.modifiers)); "
          + Self.appears(after: spaceList.delay)
        : "Space list: off")
    lines.append("Shortcuts:")
    lines += configuration.global.map { (KeyGrammar.describe($0.key), $0.value.words) }
      .sorted { $0.0 < $1.0 }.map { "  \(Self.column($0.0, 8))  \($0.1)" }
    lines.append("Leader menu:")
    lines += Self.lines(of: configuration.menu, indent: "  ")
    if configuration.quickApps.isEmpty {
      lines.append("Quick Apps: none")
    } else {
      lines.append("Quick Apps:")
      lines += configuration.quickApps.map { app in
        var parts = [app.app]
        if let leader = app.leader { parts.append("leader \(KeyGrammar.describe(leader))") }
        if let shortcut = app.shortcut { parts.append("shortcut \(KeyGrammar.describe(shortcut))") }
        if let size = app.size { parts.append("\(size.width) × \(size.height)") }
        return "  " + parts.joined(separator: "  ")
      }
    }
    return lines.joined(separator: "\n")
  }

  private static func lines(of menu: Menu, indent: String) -> [String] {
    menu.entries.flatMap { entry -> [String] in
      switch entry {
      case .command(let chord, let command, let isHidden):
        [
          "\(indent)\(Self.column(KeyGrammar.describe(chord), 6))  \(command.words)"
            + (isHidden ? "  (not shown in the menu)" : "")
        ]
      case .submenu(let chord, let submenu):
        [
          "\(indent)\(Self.column(KeyGrammar.describe(chord), 6))  \(submenu.label)"
        ]
          + lines(of: submenu, indent: indent + "  ")
      }
    }
  }

  /// Padded to the column, never cut short.
  private static func column(_ text: String, _ width: Int) -> String {
    text.padding(toLength: max(width, text.count), withPad: " ", startingAt: 0)
  }

  private static func appears(after delay: Duration) -> String {
    delay == .zero ? "appears at once" : "appears after \(seconds(delay))"
  }

  private static func seconds(_ duration: Duration) -> String {
    let seconds =
      Double(duration.components.seconds) + Double(duration.components.attoseconds) / 1e18
    return seconds == seconds.rounded() ? "\(Int(seconds)) s" : "\(seconds) s"
  }
}
