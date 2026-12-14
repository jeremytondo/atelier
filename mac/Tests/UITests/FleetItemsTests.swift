import AppKit
import AtelierKit
import Testing

@testable import UI

/// The menu's Fleet item in each phase: its summary, its submenu with a line
/// saying why there are no members or an item for each, this Mac first, and
/// each member's details.
@MainActor
@Suite struct FleetItemsTests {
  /// Each item's title, its badge after a bar, and its subtitle after another.
  private func lines(_ menu: NSMenu?) -> [String] {
    (menu?.items ?? []).map { item in
      if item.isSeparatorItem { return "-" }
      return [item.title, item.badge?.stringValue, item.subtitle].compactMap { $0 }
        .joined(separator: " | ")
    }
  }

  private func summary(_ fleet: FleetModel) -> String {
    let item = FleetItems.item(fleet)
    return [item.title, item.badge?.stringValue].compactMap { $0 }.joined(separator: " | ")
  }

  @Test func disconnected() {
    let fleet = FleetModel(phase: .disconnected, peers: [])
    #expect(summary(fleet) == "Fleet | Not connected")
    #expect(
      lines(FleetItems.item(fleet).submenu) == [
        "Not connected | Waiting for the Atelier server on this Mac."
      ])
  }

  @Test func loading() {
    let fleet = FleetModel(phase: .syncing, peers: [])
    #expect(summary(fleet) == "Fleet | Loading…")
    #expect(lines(FleetItems.item(fleet).submenu) == ["Loading…"])
  }

  @Test func unavailable() {
    let fleet = FleetModel(phase: .unavailable("fleet is not supported here"), peers: [])
    #expect(summary(fleet) == "Fleet | Unavailable")
    #expect(
      lines(FleetItems.item(fleet).submenu) == ["Unavailable | fleet is not supported here"])
  }

  @Test func noPeers() {
    let fleet = FleetModel(phase: .live, peers: [])
    #expect(summary(fleet) == "Fleet | No peers")
    #expect(
      lines(FleetItems.item(fleet).submenu) == [
        "No peers | No other Atelier servers on the tailnet."
      ])
  }

  private let fleet = FleetModel(
    phase: .live,
    peers: [
      FleetPeer(
        host: "ws2", state: .unreachable, lastSeen: .now.addingTimeInterval(-300),
        lastError: "connection refused"),
      FleetPeer(
        host: "ws1", state: .online, atelierVersion: "v0.4.0", os: "linux", arch: "amd64"),
      FleetPeer(host: "mini", state: .connecting),
      FleetPeer(host: "vm3", state: .other("restarting")),
    ])

  /// One item per peer by name, with its state in a word and never the error.
  @Test func peers() {
    #expect(summary(fleet) == "Fleet | 1 of 4 online")
    let menu = FleetItems.item(fleet).submenu
    #expect(
      lines(menu) == [
        "mini | connecting", "vm3 | restarting", "ws1 | online", "ws2 | unreachable",
      ])
    #expect(menu?.items.allSatisfy { $0.toolTip == nil && $0.submenu != nil } == true)
    // The dots show, though macOS 27 hides menu items' images by default.
    #expect(menu?.items.allSatisfy { $0.image != nil } == true)
    // Needs the macOS 27 SDK (Swift 6.4); CI builds with Xcode 26.
    #if compiler(>=6.4)
      if #available(macOS 27, *) {
        #expect(menu?.items.allSatisfy { $0.preferredImageVisibility == .visible } == true)
      }
    #endif
  }

  @Test func offlineAndStalePeersDoNotCountAsOnline() {
    let services = [FleetService(name: "rex", needsRestart: true)]
    let fleet = FleetModel(
      phase: .live,
      peers: [
        FleetPeer(host: "air", state: .offline, services: services),
        FleetPeer(host: "dev", state: .stale, services: services),
        FleetPeer(host: "mini", state: .online),
      ])
    #expect(summary(fleet) == "Fleet | 1 of 3 online")
    #expect(
      lines(FleetItems.item(fleet).submenu) == [
        "air | offline", "dev | discovery stale", "mini | online",
      ])
  }

  @Test func details() throws {
    let rows = try #require(FleetItems.item(fleet).submenu?.items)
    #expect(
      lines(rows[2].submenu) == [
        "State: online", "OS: linux amd64", "Atelier v0.4.0", "-", "Copy Host Name",
      ])
    let unreachable = try #require(rows[3].submenu)
    let shown = lines(unreachable)
    #expect(shown.count == 5)
    #expect(shown[0] == "State: unreachable")
    #expect(shown[1].hasPrefix("Last seen "))
    #expect(shown[2] == "Last error | connection refused")
    #expect(unreachable.items[2].toolTip == "connection refused")
    #expect(Array(shown.suffix(2)) == ["-", "Copy Host Name"])
    // Only Copy Host Name does anything.
    #expect(unreachable.items.filter { $0.action != nil }.map(\.title) == ["Copy Host Name"])
    let copy = unreachable.items[4]
    #expect(copy.representedObject as? String == "ws2")
    #expect(copy.target === Clipboard.MenuTarget.shared)
    #expect(copy.action == #selector(Clipboard.MenuTarget.copyRepresentedString))
  }

  /// A peer whose services need a restart, a repair or an update is marked,
  /// and its submenu says which, with its Rex and T3 versions.
  @Test func needsAttention() throws {
    let peer = FleetPeer(
      host: "ws1", state: .online, atelierVersion: "v0.4.0", os: "linux", arch: "amd64",
      services: [
        FleetService(name: "atelier", running: "v0.4.0", channel: "stable", needsRestart: false),
        FleetService(
          name: "rex", running: "1.0.2-snapshot.2714", installed: "1.0.2.3099+3f2a1c9",
          channel: "snapshot", needsRestart: true, behind: true),
        FleetService(
          name: "t3", running: "0.1.14-nightly.20261203.5664", channel: "nightly",
          verdict: "needs_repair"),
      ])
    let menu = FleetItems.item(FleetModel(phase: .live, peers: [peer])).submenu
    #expect(lines(menu) == ["ws1 | online · needs attention"])
    #expect(
      lines(menu?.items.first?.submenu) == [
        "State: online", "OS: linux amd64", "Atelier v0.4.0",
        "Rex 1.0.2-snapshot.2714 (snapshot)", "T3 0.1.14-nightly.20261203.5664 (nightly)",
        "rex needs a restart", "rex is behind", "t3 needs repair", "-", "Copy Host Name",
      ])
    // Versions alone, with nothing needed, change nothing but the details.
    let fine = FleetPeer(
      host: "ws2", state: .online,
      services: [
        FleetService(name: "rex", running: "1.0.2", channel: "stable", needsRestart: false)
      ])
    let item = FleetItems.item(FleetModel(phase: .live, peers: [fine]))
    let row = try #require(item.submenu?.items.first)
    #expect(row.badge?.stringValue == "online")
    #expect(lines(row.submenu) == ["State: online", "Rex 1.0.2 (stable)", "-", "Copy Host Name"])
    // Offline, its services' needs are from when it was last seen: none show.
    let away = FleetPeer(host: "ws3", state: .unreachable, services: peer.services)
    let awayRow = try #require(
      FleetItems.item(FleetModel(phase: .live, peers: [away])).submenu?.items.first)
    #expect(awayRow.badge?.stringValue == "unreachable")
    #expect(!lines(awayRow.submenu).contains { $0.hasSuffix("needs repair") })
  }

  /// This Mac comes first, marked as this Mac, and counts in the summary;
  /// it is never "last seen".
  @Test func thisMac() throws {
    let mini = FleetPeer(
      host: "mini", state: .online, lastSeen: .now.addingTimeInterval(-60),
      atelierVersion: "v0.4.0", os: "darwin", arch: "arm64", isSelf: true)
    let fleet = FleetModel(
      phase: .live,
      peers: [
        FleetPeer(host: "air", state: .unreachable), mini,
        FleetPeer(host: "ws1", state: .online),
      ])
    #expect(summary(fleet) == "Fleet | 2 of 3 online")
    let menu = FleetItems.item(fleet).submenu
    #expect(lines(menu) == ["mini (this Mac) | online", "air | unreachable", "ws1 | online"])
    #expect(menu?.items.first?.image != nil)
    #expect(
      lines(menu?.items.first?.submenu) == [
        "State: online", "OS: darwin arm64", "Atelier v0.4.0", "-", "Copy Host Name",
      ])
    #expect(menu?.items.first?.submenu?.items.last?.representedObject as? String == "mini")
  }

  /// With no peers, a line under this Mac says so.
  @Test func thisMacAlone() {
    let fleet = FleetModel(
      phase: .live, peers: [FleetPeer(host: "mini", state: .online, isSelf: true)])
    #expect(summary(fleet) == "Fleet | 1 of 1 online")
    #expect(
      lines(FleetItems.item(fleet).submenu) == [
        "mini (this Mac) | online", "No peers | No other Atelier servers on the tailnet.",
      ])
  }

  /// This Mac's own T3 service needing repair marks its row, and the mark
  /// clears in place once it is repaired.
  @Test func thisMacNeedsAttention() throws {
    let needy = FleetPeer(
      host: "mini", state: .online,
      services: [
        FleetService(
          name: "t3", running: "0.1.14-nightly.20261203.5664", channel: "nightly",
          verdict: "needs_repair")
      ], isSelf: true)
    let ws1 = FleetPeer(host: "ws1", state: .online)
    let item = FleetItems.item(FleetModel(phase: .live, peers: [ws1, needy]))
    let row = try #require(item.submenu?.items.first)
    #expect(lines(item.submenu) == ["mini (this Mac) | online · needs attention", "ws1 | online"])
    #expect(
      lines(row.submenu) == [
        "State: online", "T3 0.1.14-nightly.20261203.5664 (nightly)", "t3 needs repair", "-",
        "Copy Host Name",
      ])

    let repaired = FleetPeer(
      host: "mini", state: .online,
      services: [
        FleetService(
          name: "t3", running: "0.1.15", channel: "nightly", needsRestart: false,
          verdict: "installed")
      ], isSelf: true)
    FleetItems.refresh(item, FleetModel(phase: .live, peers: [ws1, repaired]))
    #expect(item.submenu?.items.first === row)
    #expect(row.badge?.stringValue == "online")
    #expect(!lines(row.submenu).contains("t3 needs repair"))
  }

  @Test func longErrorsWrap() {
    let error = Array(repeating: "dial tcp 100.64.0.2:8443: connect: refused", count: 6)
      .joined(separator: " ")
    let wrapped = FleetItems.wrapped(error)
    let wrappedLines = wrapped.split(separator: "\n")
    #expect(wrappedLines.count == 4)
    #expect(wrappedLines.allSatisfy { $0.count <= 50 })
    #expect(wrapped.hasSuffix("…"))
    #expect(FleetItems.wrapped("connection refused") == "connection refused")
    #expect(FleetItems.wrapped(String(repeating: "x", count: 60)).count == 50)
  }

  /// A change keeps the items that line up, so open submenus stay open.
  @Test func refreshChangesInPlace() throws {
    let item = FleetItems.item(fleet)
    let row = try #require(item.submenu?.items[3])
    let detail = try #require(row.submenu?.items[0])

    let ws2 = FleetPeer(
      host: "ws2", state: .online, atelierVersion: "v0.5.0", os: "linux", arch: "arm64")
    var peers = fleet.sortedPeers.filter { $0.host != "ws2" }
    peers.append(ws2)
    FleetItems.refresh(item, FleetModel(phase: .live, peers: peers))
    #expect(item.badge?.stringValue == "2 of 4 online")
    #expect(item.submenu?.items[3] === row)
    #expect(row.badge?.stringValue == "online")
    #expect(row.submenu?.items[0] === detail)
    #expect(
      lines(row.submenu) == [
        "State: online", "OS: linux arm64", "Atelier v0.5.0", "-", "Copy Host Name",
      ])

    FleetItems.refresh(item, FleetModel(phase: .disconnected, peers: []))
    #expect(item.badge?.stringValue == "Not connected")
    #expect(
      lines(item.submenu) == ["Not connected | Waiting for the Atelier server on this Mac."])
  }
}
