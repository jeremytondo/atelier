import Client
import MacOS

/// The `permissions` subject: what macOS must allow before Atelier can work.
public struct Permissions: Sendable {
  let mac: any Mac

  public var hasFullAccess: Bool { mac.hasFullAccess }

  package static var pane: WorkspacePermission { .current }

  /// System Settings finishes the request. Check `hasFullAccess` again afterwards.
  public func requestAccessibility() {
    mac.requestAccessibility()
  }
}
