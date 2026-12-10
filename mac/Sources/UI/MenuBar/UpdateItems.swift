import AppKit
import AtelierKit

/// The menu's word on builds: an update installed under the running app
/// that it waits to restart as, with Restart Now, and the app's build beside
/// the server's, as Rex's About shows its own.
@MainActor
enum UpdateItems {
  /// A section for `update`: the installed build, what the restart waits
  /// for, and Restart Now while choosing it would do something.
  static func items(_ update: UpdateStatus, target: AnyObject, restart: Selector) -> [NSMenuItem] {
    let installed = NSMenuItem(title: "Atelier \(update.installed)", action: nil, keyEquivalent: "")
    installed.subtitle = update.summary
    installed.toolTip = update.summary
    installed.isEnabled = false
    var items: [NSMenuItem] = [.sectionHeader(title: "Update Installed"), installed]
    if update.canRestartNow {
      let now = NSMenuItem(title: "Restart Now", action: restart, keyEquivalent: "")
      now.target = target
      items.append(now)
    }
    return items
  }

  /// The app's build, and the server's against the one the app carries;
  /// only to read.
  static func versions(_ versions: (app: String, server: String)) -> [NSMenuItem] {
    [versions.app, versions.server].map { title in
      let item = NSMenuItem(title: title, action: nil, keyEquivalent: "")
      item.isEnabled = false
      return item
    }
  }
}
