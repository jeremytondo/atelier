import AppKit
import AtelierKit
import ServerLink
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
      lines(FleetModel()) == [
        "Fleet", "Not connected | Waiting for the Atelier server on this Mac.",
      ])
  }

  @Test func loading() {
    var fleet = FleetModel()
    _ = fleet.connecting()
    #expect(lines(fleet) == ["Fleet", "Loading…"])
  }

  @Test func unavailable() {
    var fleet = FleetModel()
    let generation = fleet.connecting()
    _ = fleet.unavailable("fleet is not supported here", generation: generation)
    #expect(lines(fleet) == ["Fleet", "Unavailable | fleet is not supported here"])
  }

  @Test func peers() {
    var fleet = FleetModel()
    let generation = fleet.connecting()
    fleet.subscribed("sub_1", generation: generation)
    _ = fleet.load([], generation: generation)
    #expect(lines(fleet) == ["Fleet", "No peers | No other Atelier servers on the tailnet."])

    let peers: [JSONValue] = [
      ["host": "ws2", "status": "unreachable", "last_error": "connection refused"],
      [
        "host": "ws1", "status": "online", "atelier_version": "v0.4.0",
        "host_status": ["os": "linux", "arch": "amd64"],
      ],
    ]
    for peer in peers {
      let added = FleetEvent(
        params: ["subscription_id": "sub_1", "topic": "fleet.peer.added", "data": peer])
      guard let added else {
        Issue.record("not an event: \(peer)")
        return
      }
      _ = fleet.apply(added)
    }
    let items = FleetItems.items(fleet)
    #expect(
      lines(fleet) == [
        "Fleet", "ws1 | online · linux amd64 · v0.4.0", "ws2 | unreachable · connection refused",
      ])
    #expect(items.last?.toolTip == "connection refused")
    #expect(items.dropFirst().allSatisfy { !$0.isEnabled })
  }
}
