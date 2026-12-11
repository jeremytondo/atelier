import AppKit
import AtelierKit

/// The menu's Fleet item: a summary such as "1 of 4 online", and a submenu
/// with one item per member of the fleet the Atelier server on this Mac
/// follows, this Mac first and marked as this Mac, or a line saying why
/// there are none. A member whose services need a restart, a repair or an
/// update is marked, this Mac included. Each member's own submenu has its
/// details and a way to copy its host name; nothing else does anything.
@MainActor
enum FleetItems {
  /// The Fleet item as `fleet` stands.
  static func item(_ fleet: FleetModel) -> NSMenuItem {
    let item = NSMenuItem(title: "Fleet", action: nil, keyEquivalent: "")
    item.badge = NSMenuItemBadge(string: summary(fleet))
    let menu = NSMenu(title: "Fleet")
    let peers = fleet.sortedPeers
    for peer in peers { menu.addItem(row(peer)) }
    if peers.isEmpty {
      // No members: the line says why.
      menu.addItem(line(emptyLine(fleet.phase)))
    } else if fleet.phase == .live, peers.allSatisfy(\.isSelf) {
      // Only this Mac: it has no peers.
      menu.addItem(line(emptyLine(.live)))
    }
    item.submenu = menu
    return item
  }

  /// A line that only shows, with a title and maybe a subtitle.
  private static func line(_ text: (String, String?)) -> NSMenuItem {
    let item = NSMenuItem(title: text.0, action: nil, keyEquivalent: "")
    item.subtitle = text.1
    item.isEnabled = false
    return item
  }

  /// Makes `item`, a Fleet item already in a menu, show `fleet`. It and the
  /// items under it are changed in place where they line up, so a submenu
  /// open over one of them stays open as the fleet changes.
  static func refresh(_ item: NSMenuItem, _ fleet: FleetModel) {
    update(item, to: Self.item(fleet))
  }

  private static func summary(_ fleet: FleetModel) -> String {
    let peers = fleet.sortedPeers
    guard peers.isEmpty else {
      return "\(peers.count(where: { $0.state == .online })) of \(peers.count) online"
    }
    return emptyLine(fleet.phase).0
  }

  private static func emptyLine(_ phase: FleetModel.Phase) -> (String, String?) {
    switch phase {
    case .disconnected: ("Not connected", "Waiting for the Atelier server on this Mac.")
    case .syncing: ("Loading…", nil)
    case .live: ("No peers", "No other Atelier servers on the tailnet.")
    case .unavailable(let why): ("Unavailable", why)
    }
  }

  /// The member's name, marked for this Mac, its dot, and its state in a
  /// word; the details, with why it can't be reached, are in its submenu.
  private static func row(_ peer: FleetPeer) -> NSMenuItem {
    let row = NSMenuItem(title: name(peer), action: nil, keyEquivalent: "")
    row.badge = NSMenuItemBadge(string: badge(peer))
    row.image = dot(peer.state, attention: !peer.needs.isEmpty)
    // macOS 27 hides menu items' images unless asked; the dot is the state.
    // The API needs the macOS 27 SDK (Swift 6.4); CI builds with Xcode 26.
    #if compiler(>=6.4)
      if #available(macOS 27, *) { row.preferredImageVisibility = .visible }
    #endif
    row.representedObject = peer.host
    let menu = NSMenu(title: peer.host)
    for detail in details(peer) { menu.addItem(detail) }
    menu.addItem(.separator())
    let copy = NSMenuItem(
      title: "Copy Host Name", action: #selector(Actions.copyHostName), keyEquivalent: "")
    copy.target = Actions.shared
    copy.representedObject = peer.host
    menu.addItem(copy)
    row.submenu = menu
    return row
  }

  /// The member's host name, with "(this Mac)" after this Mac's.
  static func name(_ peer: FleetPeer) -> String {
    peer.isSelf ? "\(peer.host) (this Mac)" : peer.host
  }

  /// The peer's state in a word, and whether its services need attention.
  static func badge(_ peer: FleetPeer) -> String {
    peer.needs.isEmpty ? shortState(peer.state) : "\(shortState(peer.state)) · needs attention"
  }

  /// online, connecting, offline when unreachable, or a newer server's name.
  static func shortState(_ state: FleetPeer.State) -> String {
    state == .unreachable ? "offline" : state.name
  }

  /// State, platform, version, when last seen, and the last error, each a
  /// line that only shows. How long ago is as of when the menu opens. This
  /// Mac is never seen, only changed, so it has no last seen line.
  private static func details(_ peer: FleetPeer) -> [NSMenuItem] {
    var lines = ["State: \(shortState(peer.state))"]
    let platform = [peer.os, peer.arch].compactMap { $0 }
    if !platform.isEmpty { lines.append("OS: \(platform.joined(separator: " "))") }
    if let version = peer.atelierVersion { lines.append("Atelier \(version)") }
    for service in peer.services where service.name != "atelier" {
      guard let version = service.running ?? service.installed else { continue }
      let name = service.name == "rex" ? "Rex" : service.name == "t3" ? "T3" : service.name
      let channel = service.channel.map { " (\($0))" } ?? ""
      lines.append("\(name) \(version)\(channel)")
    }
    lines.append(contentsOf: peer.needs)
    if let seen = peer.lastSeen, !peer.isSelf {
      let ago = seen.formatted(.relative(presentation: .named, unitsStyle: .abbreviated))
      lines.append("Last seen \(ago)")
    }
    var items = lines.map(info)
    if let error = peer.lastError {
      let line = info("Last error")
      line.subtitle = wrapped(error)
      line.toolTip = error
      items.append(line)
    }
    return items
  }

  private static func info(_ title: String) -> NSMenuItem {
    let item = NSMenuItem(title: title, action: nil, keyEquivalent: "")
    item.isEnabled = false
    return item
  }

  /// `text` in lines of at most `width` characters, broken between words,
  /// and at most `lines` of them; the whole is in the tooltip.
  static func wrapped(_ text: String, width: Int = 50, lines: Int = 4) -> String {
    var result: [String] = []
    var line = ""
    for word in text.split(whereSeparator: \.isWhitespace) {
      if !line.isEmpty, line.count + 1 + word.count > width {
        result.append(line)
        line = ""
      }
      line += line.isEmpty ? String(word) : " " + word
    }
    if !line.isEmpty { result.append(line) }
    // A word longer than a line is cut.
    result = result.map { $0.count > width ? String($0.prefix(width - 1)) + "…" : $0 }
    guard result.count > lines else { return result.joined(separator: "\n") }
    var kept = Array(result.prefix(lines))
    kept[lines - 1] = String(kept[lines - 1].prefix(width - 1)) + "…"
    return kept.joined(separator: "\n")
  }

  private static func dot(_ state: FleetPeer.State, attention: Bool = false) -> NSImage? {
    let color: NSColor =
      switch state {
      case .online: attention ? .systemOrange : .systemGreen
      case .connecting: .systemYellow
      case .unreachable: .systemRed
      case .other: .systemGray
      }
    return NSImage(systemSymbolName: "circle.fill", accessibilityDescription: shortState(state))?
      .withSymbolConfiguration(
        NSImage.SymbolConfiguration(pointSize: 8, weight: .regular)
          .applying(NSImage.SymbolConfiguration(paletteColors: [color])))
  }

  /// Makes `old` look and act as `new` does, keeping `old` and, where they
  /// line up, the items of its submenu.
  private static func update(_ old: NSMenuItem, to new: NSMenuItem) {
    old.title = new.title
    old.subtitle = new.subtitle
    old.badge = new.badge
    old.image = new.image
    // Needs the macOS 27 SDK (Swift 6.4); CI builds with Xcode 26.
    #if compiler(>=6.4)
      if #available(macOS 27, *) { old.preferredImageVisibility = new.preferredImageVisibility }
    #endif
    old.toolTip = new.toolTip
    old.action = new.action
    old.target = new.target
    old.representedObject = new.representedObject
    old.isEnabled = new.isEnabled
    // Taken from `new` first: a menu or an item can be in only one place.
    let replacement = new.submenu
    new.submenu = nil
    guard let menu = old.submenu, let replacement else {
      old.submenu = replacement
      return
    }
    let items = replacement.items
    replacement.removeAllItems()
    for (index, item) in items.enumerated() {
      if index < menu.numberOfItems, let existing = menu.item(at: index),
        existing.isSeparatorItem == item.isSeparatorItem,
        (existing.submenu == nil) == (item.submenu == nil)
      {
        if !item.isSeparatorItem { update(existing, to: item) }
      } else {
        if index < menu.numberOfItems { menu.removeItem(at: index) }
        menu.insertItem(item, at: index)
      }
    }
    while menu.numberOfItems > items.count { menu.removeItem(at: items.count) }
  }

  /// The target of the peers' Copy Host Name, for as long as the app runs.
  @MainActor final class Actions: NSObject {
    static let shared = Actions()

    @objc func copyHostName(_ sender: NSMenuItem) {
      guard let host = sender.representedObject as? String else { return }
      NSPasteboard.general.clearContents()
      NSPasteboard.general.setString(host, forType: .string)
    }
  }
}
