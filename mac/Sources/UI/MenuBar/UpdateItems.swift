import AppKit
import AtelierKit

/// The menu's word on builds: an update installed under the running app
/// that it waits to restart as, with Restart Now, or the server's reload as
/// this app's build waiting for its jobs, and the app's build beside the
/// server's, as Rex's About shows its own.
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

  /// A section for a reload of the server as this app's build that waits
  /// for its jobs: what it waits for, and whether it is overdue. There is
  /// nothing to choose: the reload never cuts a job short.
  static func items(_ reload: PendingReload) -> [NSMenuItem] {
    let server = NSMenuItem(
      title: "Server \(reload.core)" + (reload.isOverdue ? ", overdue" : ""), action: nil,
      keyEquivalent: "")
    server.subtitle = reload.summary
    server.toolTip = reload.summary
    server.isEnabled = false
    return [.sectionHeader(title: "Update Installed"), server]
  }

  /// The app's build, and the server's against the one the app carries;
  /// only to read.
  static func versions(app: String, server: String) -> [NSMenuItem] {
    [app, server].map { title in
      let item = NSMenuItem(title: title, action: nil, keyEquivalent: "")
      item.isEnabled = false
      return item
    }
  }
}
