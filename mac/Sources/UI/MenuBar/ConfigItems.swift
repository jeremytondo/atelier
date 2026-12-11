import AppKit
import AtelierKit

/// The menu's configuration section: its problems, each only to read, as the
/// Fleet's details are, then reloading, and a way to copy the file's path.
/// Atelier opens no editor: the path goes where the person wants it, as
/// `atelier-mac config path` prints it.
@MainActor
enum ConfigItems {
  /// The problems under their header, if there are any, then `reload` and,
  /// when there is a file, Copy Configuration Path.
  static func items(_ problems: [Problem], file: URL?, reload: NSMenuItem) -> [NSMenuItem] {
    let rows = problems.map { problem in
      let row = NSMenuItem(title: problem.location, action: nil, keyEquivalent: "")
      row.subtitle = problem.message
      row.toolTip = problem.text
      row.isEnabled = false
      return row
    }
    var items: [NSMenuItem] =
      rows.isEmpty ? [] : [.sectionHeader(title: "Configuration Problems")] + rows
    items.append(reload)
    if let file { items.append(copyPath(file)) }
    return items
  }

  /// Shows the path with `~` for the home folder and copies it in full.
  /// Copying only copies: the file need not be there, and is not made.
  static func copyPath(_ file: URL) -> NSMenuItem {
    let item = NSMenuItem(
      title: "Copy Configuration Path", action: #selector(Actions.copyPath), keyEquivalent: "")
    item.target = Actions.shared
    item.representedObject = file.path
    item.subtitle = (file.path as NSString).abbreviatingWithTildeInPath
    return item
  }

  /// Puts `path` on `pasteboard`, in place of what was there.
  static func copy(_ path: String, to pasteboard: NSPasteboard = .general) {
    pasteboard.clearContents()
    pasteboard.setString(path, forType: .string)
  }

  /// The target of Copy Configuration Path, for as long as the app runs.
  @MainActor final class Actions: NSObject {
    static let shared = Actions()

    @objc func copyPath(_ sender: NSMenuItem) {
      guard let path = sender.representedObject as? String else { return }
      ConfigItems.copy(path)
    }
  }
}
