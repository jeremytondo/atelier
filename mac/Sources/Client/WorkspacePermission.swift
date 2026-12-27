/// The app and its local Doctor helper use the same System Settings pane.
public enum WorkspacePermission: String, Codable, Sendable {
  case accessibility, protectionOverride

  package static var current: Self {
    if #available(macOS 27.3, *) { return .protectionOverride }
    return .accessibility
  }

  package var name: String {
    switch self {
    case .accessibility: "Accessibility"
    case .protectionOverride: "System & App Protection Override"
    }
  }

  package var instruction: String {
    switch self {
    case .accessibility: "Turn on Accessibility for Atelier."
    case .protectionOverride:
      "Choose “Override System Protections” for Atelier. Switching Desktops requires access to all apps."
    }
  }
}
