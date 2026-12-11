import AppKit

/// macOS's "Automatically rearrange Spaces based on most recent use", under
/// Desktop & Dock in System Settings. With it on, a window coming forward, as
/// by Cmd-Tab, a click in the Dock, or Atelier's switch to a full-screen
/// Space, moves its Space next to the one being left. Dock keeps it as
/// `mru-spaces` in its preferences, and takes it as on while that key is
/// absent, as it is until the user first turns it off.
///
/// It is read afresh each time. A running process is handed a value another
/// process wrote, `defaults` included, at its next read, with no
/// synchronizing (seen on macOS 27). Atelier never writes it: Dock applies a
/// written value only once it restarts, as the user's own saved settings are
/// never written either (see `SpaceShortcuts`).
enum SpaceRearranging {
  static var isOn: Bool {
    isOn {
      CFPreferencesGetAppBooleanValue("mru-spaces" as CFString, "com.apple.dock" as CFString, &$0)
    }
  }

  /// What Dock makes of a read shaped as `CFPreferencesGetAppBooleanValue`'s:
  /// on, unless a valid value says off. A key that is absent, or holds what is
  /// no boolean, leaves Dock at its default, which is on.
  static func isOn(reading read: (_ valid: inout DarwinBoolean) -> Bool) -> Bool {
    var valid: DarwinBoolean = false
    let on = read(&valid)
    return !valid.boolValue || on
  }

  /// Opens Desktop & Dock in System Settings, where the setting is.
  static func openSettings() {
    let pane = "x-apple.systempreferences:com.apple.Desktop-Settings.extension"
    if let url = URL(string: pane) { NSWorkspace.shared.open(url) }
  }
}
