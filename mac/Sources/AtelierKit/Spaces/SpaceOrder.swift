import MacOS

/// The `spaceOrder` subject: whether macOS keeps the Spaces in the order the
/// user put them. Atelier goes by that order, for Desktop numbers, positions,
/// next and previous, so it requires "Automatically rearrange Spaces based on
/// most recent use" off. It neither changes the setting nor undoes the moves:
/// Dock applies a written setting only once it restarts, and a move undone
/// after the fact still showed the wrong order for a moment, and only for
/// Atelier's own switches.
public struct SpaceOrder: Sendable {
  let mac: any Mac

  /// What macOS says now. It sends no word of changes, so ask when it matters.
  public func status() -> SpaceOrderStatus {
    SpaceOrderStatus(rearrangesByUse: mac.rearrangesSpaces)
  }

  /// Opens Desktop & Dock in System Settings, where the setting is.
  public func openSettings() {
    mac.openDesktopAndDockSettings()
  }
}

public struct SpaceOrderStatus: Equatable, Sendable {
  /// True while macOS moves a Space whenever one of its windows comes forward.
  public let rearrangesByUse: Bool

  public init(rearrangesByUse: Bool) {
    self.rearrangesByUse = rearrangesByUse
  }

  public var needsAttention: Bool { rearrangesByUse }

  public var summary: String {
    rearrangesByUse
      ? "macOS moves a Space whenever one of its windows comes forward, so the order Atelier goes by changes under you."
      : "macOS keeps your Spaces in the order you put them."
  }

  /// What to do about it; nil when there is nothing to do.
  public var advice: String? {
    rearrangesByUse
      ? "Turn off \"Automatically rearrange Spaces based on most recent use\" under Desktop & Dock in System Settings."
      : nil
  }
}
