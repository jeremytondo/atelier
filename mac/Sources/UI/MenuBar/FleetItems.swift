import AppKit
import AtelierKit

/// The menu's fleet section: one row per peer the Atelier server on this Mac
/// follows, with its state and what it runs, or a line saying why there are
/// none. Rows only show; choosing one does nothing.
@MainActor
enum FleetItems {
  static func items(_ fleet: FleetModel) -> [NSMenuItem] {
    let peers = fleet.sortedPeers
    var items: [NSMenuItem] = [.sectionHeader(title: "Fleet")]
    if peers.isEmpty {
      let (title, subtitle) = emptyLine(fleet.phase)
      let line = NSMenuItem(title: title, action: nil, keyEquivalent: "")
      line.subtitle = subtitle
      line.isEnabled = false
      items.append(line)
    }
    for peer in peers { items.append(row(peer)) }
    return items
  }

  private static func emptyLine(_ phase: FleetModel.Phase) -> (String, String?) {
    switch phase {
    case .disconnected: ("Not connected", "Waiting for the Atelier server on this Mac.")
    case .syncing: ("Loading…", nil)
    case .live: ("No peers", "No other Atelier servers on the tailnet.")
    case .unavailable(let why): ("Unavailable", why)
    }
  }

  private static func row(_ peer: FleetPeer) -> NSMenuItem {
    let row = NSMenuItem(title: peer.host, action: nil, keyEquivalent: "")
    row.subtitle = details(peer)
    row.toolTip = peer.lastError
    row.image = dot(peer.state)
    row.isEnabled = false
    return row
  }

  /// online · linux amd64 · v0.4.0, or unreachable · seen 5 min. ago ·
  /// connection refused. How long ago is as of when the menu opens.
  private static func details(_ peer: FleetPeer) -> String {
    var parts = [peer.state.name]
    let platform = [peer.os, peer.arch].compactMap { $0 }
    if peer.state == .online {
      if !platform.isEmpty { parts.append(platform.joined(separator: " ")) }
      if let version = peer.atelierVersion { parts.append(version) }
    } else {
      if let seen = peer.lastSeen {
        let ago = seen.formatted(.relative(presentation: .named, unitsStyle: .abbreviated))
        parts.append("seen \(ago)")
      }
      if let error = peer.lastError { parts.append(error) }
    }
    return parts.joined(separator: " · ")
  }

  private static func dot(_ state: FleetPeer.State) -> NSImage? {
    let color: NSColor =
      switch state {
      case .online: .systemGreen
      case .connecting: .systemYellow
      case .unreachable: .systemRed
      case .other: .systemGray
      }
    return NSImage(systemSymbolName: "circle.fill", accessibilityDescription: state.name)?
      .withSymbolConfiguration(
        NSImage.SymbolConfiguration(pointSize: 8, weight: .regular)
          .applying(NSImage.SymbolConfiguration(paletteColors: [color])))
  }
}
