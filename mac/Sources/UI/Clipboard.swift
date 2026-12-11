import AppKit

/// Copying text for the person to paste elsewhere: a peer's host name, the
/// configuration's path. Copying only copies; nothing else is touched.
@MainActor
enum Clipboard {
  /// Puts `string` on `pasteboard`, in place of what was there.
  static func copy(_ string: String, to pasteboard: NSPasteboard = .general) {
    pasteboard.clearContents()
    pasteboard.setString(string, forType: .string)
  }

  /// A menu item that copies `string` when chosen.
  static func item(_ title: String, copying string: String) -> NSMenuItem {
    let item = NSMenuItem(
      title: title, action: #selector(MenuTarget.copyRepresentedString), keyEquivalent: "")
    item.target = MenuTarget.shared
    item.representedObject = string
    return item
  }

  /// The target of every copying menu item, for as long as the app runs: a
  /// menu item's target is weak.
  @MainActor final class MenuTarget: NSObject {
    static let shared = MenuTarget()

    @objc func copyRepresentedString(_ sender: NSMenuItem) {
      guard let string = sender.representedObject as? String else { return }
      Clipboard.copy(string)
    }
  }
}
