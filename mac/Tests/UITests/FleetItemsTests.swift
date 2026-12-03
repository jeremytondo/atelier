import AppKit
import AtelierKit
import Testing

@testable import UI

/// The menu's fleet section in each phase: a line saying why there are no
/// peers, or a row for each.
@MainActor
@Suite struct FleetItemsTests {
  /// Each item's title, and its subtitle after a bar.
  private func lines(_ fleet: FleetModel) -> [String] {
    FleetItems.items(fleet).map { item in
      [item.title, item.subtitle].compactMap { $0 }.joined(separator: " | ")
    }
  }

  @Test func disconnected() {
    #expect(
      lines(FleetModel(phase: .disconnected, peers: [])) == [
        "Fleet", "Not connected | Waiting for the Atelier server on this Mac.",
      ])
  }

  @Test func loading() {
    #expect(lines(FleetModel(phase: .syncing, peers: [])) == ["Fleet", "Loading…"])
  }

  @Test func unavailable() {
    let fleet = FleetModel(phase: .unavailable("fleet is not supported here"), peers: [])
    #expect(lines(fleet) == ["Fleet", "Unavailable | fleet is not supported here"])
  }

  @Test func peers() {
    #expect(
      lines(FleetModel(phase: .live, peers: [])) == [
        "Fleet", "No peers | No other Atelier servers on the tailnet.",
      ])

    let fleet = FleetModel(
      phase: .live,
      peers: [
        FleetPeer(host: "ws2", state: .unreachable, lastError: "connection refused"),
        FleetPeer(
          host: "ws1", state: .online, atelierVersion: "v0.4.0", os: "linux", arch: "amd64"),
      ])
    let items = FleetItems.items(fleet)
    #expect(
      lines(fleet) == [
        "Fleet", "ws1 | online · linux amd64 · v0.4.0", "ws2 | unreachable · connection refused",
      ])
    #expect(items.last?.toolTip == "connection refused")
    #expect(items.dropFirst().allSatisfy { !$0.isEnabled })
  }
}
