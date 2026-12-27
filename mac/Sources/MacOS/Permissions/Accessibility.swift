import AppKit
import ApplicationServices
import Client

enum Accessibility {
  /// Since 27.3 the untargeted check can succeed for just one app. Keep it
  /// for commands that can still work with that app.
  static var isGranted: Bool { AXIsProcessTrusted() }

  static var hasFullAccess: Bool { check(.current, prompt: false) }

  /// The same all-applications target is used for preflight and for the
  /// explicit request. Never fall back to an untargeted check on 27.3.
  static func check(
    _ permission: WorkspacePermission, prompt: Bool,
    constant: (String) -> String? = systemConstant,
    trusted: (CFDictionary) -> Bool = AXIsProcessTrustedWithOptions
  ) -> Bool {
    var options: [String: Any] = [:]
    if permission == .protectionOverride {
      guard let key = constant("kAXTrustedCheckOptionTargetBundleIdentifier"),
        let all = constant("kAXTrustedCheckTargetAllApplications")
      else { return false }
      options[key] = all
    }
    if prompt { options["AXTrustedCheckOptionPrompt"] = true }
    return trusted(options as CFDictionary)
  }

  /// Xcode 26 lacks the 27.3 declarations. Resolve the exported CFStrings
  /// from HIServices at runtime so those builds use Apple's values too.
  private static func systemConstant(_ name: String) -> String? {
    guard let bundle = CFBundleGetBundleWithIdentifier("com.apple.HIServices" as CFString),
      let address = CFBundleGetDataPointerForName(bundle, name as CFString)
    else { return nil }
    return address.load(as: CFString.self) as String
  }

  /// macOS shows its own prompt only the first time. The same URL opens
  /// System & App Protection Override on 27.3 and Accessibility before it.
  static func request() {
    _ = check(.current, prompt: true)
    let pane = "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility"
    if let url = URL(string: pane) { NSWorkspace.shared.open(url) }
  }
}
