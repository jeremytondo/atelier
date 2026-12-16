import Foundation
import Synchronization
import Testing

@testable import AtelierKit
@testable import ServerLink

/// The fleet from `host.list` and `host.list.*` events, read from the JSON in
/// `Tests/Fixtures/fleet`, which the server's tests take from real servers.
/// The snapshot there has this machine, mac, flagged self, beside its peers.
/// The subscription's events there, in order: ws3 added connecting, ws3
/// online, ws1 restarted, ws1's new snapshot, ws2 removed, and mac's own
/// snapshot with its T3 service needing repair.
@Suite struct FleetTests {
  private static func fixture(_ name: String) throws -> JSONValue {
    let url = URL(filePath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
      .appending(path: "Fixtures/fleet/\(name)")
    return try JSONValue(parsing: Data(contentsOf: url))
  }

  private let status: JSONValue
  private let notifications: [JSONValue]
  private let events: [FleetEvent]

  init() throws {
    status = try Self.fixture("status.json")
    guard case .array(let notifications) = try Self.fixture("events.json") else {
      throw FixtureError()
    }
    self.notifications = notifications
    events = try notifications.map { notification in
      guard notification["method"] == "event",
        let event = FleetEvent(params: notification["params"])
      else { throw FixtureError() }
      return event
    }
    guard events.count == 6 else { throw FixtureError() }
  }

  private struct FixtureError: Error {}

  private var subscription: String { events[0].subscriptionID }

  private var snapshot: [FleetPeer] {
    get throws {
      guard let peers = FleetPeer.peers(inStatus: status) else { throw FixtureError() }
      return peers
    }
  }

  /// Starts `model` syncing, subscribed, with the snapshot not yet loaded.
  private func sync(_ model: inout FleetModel) -> Int {
    let generation = model.connecting()
    model.subscribed(subscription, generation: generation)
    return generation
  }

  private func hosts(_ model: FleetModel) -> [String] {
    model.sortedPeers.map(\.host)
  }

  /// `event`, as another subscription's.
  private func elsewhere(_ event: FleetEvent) -> FleetEvent {
    FleetEvent(subscriptionID: "sub_other", change: event.change)
  }

  @Test func theFixturesDecode() throws {
    let peers = try snapshot
    #expect(peers.map(\.host) == ["mac", "ws1", "ws2"])
    #expect(peers.map(\.isSelf) == [true, false, false])
    let mac = peers[0]
    #expect(mac.state == .online && mac.os == "linux" && mac.services.isEmpty && mac.needs.isEmpty)
    let ws1 = peers[1]
    #expect(ws1.state == .online && ws1.os == "linux" && ws1.arch == "amd64")
    #expect(ws1.atelierVersion == "v0.4.0")
    // Go's nanoseconds are dropped, not a reason to lose the time.
    #expect(ws1.lastSeen == ISO8601DateFormatter().date(from: "2026-12-02T20:00:01Z"))
    #expect(peers[2].state == .unreachable)
    #expect(peers[2].lastError?.contains("no such file or directory") == true)
    #expect(peers[2].lastSeen == nil)
    // ws1's service.list says what its services need; ws2 says nothing.
    #expect(ws1.services.map(\.name) == ["atelier", "rex", "t3"])
    #expect(
      ws1.services[1]
        == FleetService(
          name: "rex", running: "1.0.2-snapshot.2714", installed: "1.0.2.3099+3f2a1c9",
          channel: "snapshot", needsRestart: true, behind: true))
    #expect(ws1.services[2].verdict == "needs_repair" && ws1.services[2].needsRestart == nil)
    #expect(ws1.needs == ["rex needs a restart", "rex is behind", "t3 needs repair"])
    #expect(peers[2].services.isEmpty && peers[2].needs.isEmpty)

    #expect(events.allSatisfy { $0.subscriptionID == subscription })
    guard case .added(let added) = events[0].change, case .updated(let online) = events[1].change,
      case .other = events[2].change, case .updated(let restarted) = events[3].change,
      case .removed(let removed) = events[4].change, case .updated(let ownRepair) = events[5].change
    else {
      Issue.record("unexpected changes: \(events.map(\.change))")
      return
    }
    #expect(added.host == "ws3" && added.state == .connecting)
    #expect(online.host == "ws3" && online.state == .online)
    // host.list.restarted shows nothing; the update after it does.
    #expect(restarted.host == "ws1" && restarted.state == .online)
    #expect(removed.host == "ws2")
    // This machine's own services' versions arrive as its update.
    #expect(ownRepair.host == "mac" && ownRepair.isSelf && ownRepair.state == .online)
    #expect(ownRepair.needs == ["rex needs a restart", "rex is behind", "t3 needs repair"])
  }

  @Test func staleDiscoveryOverridesCachedOnlineStatus() throws {
    let result: JSONValue = [
      "hosts": [
        ["host": "sleeping", "status": "offline"],
        ["host": "cached", "status": "online", "discovery_stale": true],
        ["host": "current", "status": "online", "discovery_stale": false],
      ]
    ]
    let peers = try #require(FleetPeer.peers(inStatus: result))
    #expect(peers.map(\.state) == [.offline, .stale, .online])
  }

  @Test func compatibleUpdateClearsUpgradeWarning() throws {
    var model = FleetModel()
    let generation = sync(&model)
    let result: JSONValue = [
      "hosts": [
        ["host": "ws1", "status": "online", "api_revision": 9, "compatibility": "incompatible"]
      ]
    ]
    let peers = try #require(FleetPeer.peers(inStatus: result))
    _ = model.load(peers, generation: generation)
    #expect(model.peers["ws1"]?.needs == ["Incompatible API. Upgrade Atelier on ws1."])
    let event = try #require(FleetEvent(params: [
      "subscription_id": .string(subscription), "topic": "host.list.updated",
      "data": ["host": "ws1", "status": "online", "api_revision": 10, "compatibility": "compatible"],
    ]))
    _ = model.apply(event)
    #expect(model.peers["ws1"]?.needs.isEmpty == true)
  }

  @Test func eventsApplyOnTheSnapshotInOrder() throws {
    var model = FleetModel()
    let generation = sync(&model)
    let loaded = model.load(try snapshot, generation: generation)
    #expect(loaded == .upToDate)
    #expect(model.phase == .live)
    #expect(hosts(model) == ["mac", "ws1", "ws2"])
    for event in events {
      let next = model.apply(event)
      #expect(next == .upToDate)
    }
    #expect(hosts(model) == ["mac", "ws1", "ws3"])
    #expect(model.peers["mac"]?.needs.contains("t3 needs repair") == true)
    #expect(model.peers["ws3"]?.state == .online)
    guard case .updated(let restarted) = events[3].change else { return }
    #expect(model.peers["ws1"] == restarted)
  }

  /// Events that come before the snapshot is loaded are held and applied on
  /// top of it, so the result is the same whichever came first.
  @Test func eventsBeforeTheSnapshotAreHeldAndReplayed() throws {
    var model = FleetModel()
    let generation = sync(&model)
    var nexts: [FleetModel.Next] = []
    for event in events.prefix(3) { nexts.append(model.apply(event)) }
    // Another subscription's event, held too, is never applied.
    nexts.append(model.apply(elsewhere(events[4])))
    #expect(model.peers.isEmpty)
    nexts.append(model.load(try snapshot, generation: generation))
    #expect(hosts(model) == ["mac", "ws1", "ws2", "ws3"])
    for event in events.dropFirst(3) { nexts.append(model.apply(event)) }
    #expect(hosts(model) == ["mac", "ws1", "ws3"])
    #expect(nexts.allSatisfy { $0 == .upToDate })
  }

  @Test func otherSubscriptionsAreIgnored() throws {
    var model = FleetModel()
    let generation = sync(&model)
    _ = model.load(try snapshot, generation: generation)
    let before = model
    let next = model.apply(elsewhere(events[4]))
    #expect(next == .upToDate)
    #expect(model == before)
  }

  /// When the fleet is unavailable, the first host.list.*
  /// event says the fleet came up, and only then is the snapshot asked for
  /// again.
  @Test func anUnavailableFleetComesBackOnItsFirstEvent() throws {
    var model = FleetModel()
    let generation = sync(&model)
    let failed = model.unavailable("no fleet", generation: generation)
    #expect(failed == .upToDate)
    #expect(model.phase == .unavailable("no fleet"))
    let cameUp = model.apply(events[0])
    #expect(cameUp == .resync)
    #expect(model.phase == .syncing)
    let held = model.apply(events[1])
    let loaded = model.load(try snapshot, generation: generation)
    #expect(held == .upToDate && loaded == .upToDate)
    #expect(model.peers["ws3"]?.state == .online)
  }

  @Test func anEventHeldWhileFailingAsksForTheSnapshotAgain() throws {
    var model = FleetModel()
    let generation = sync(&model)
    _ = model.apply(events[0])
    let failed = model.unavailable("no fleet", generation: generation)
    #expect(failed == .resync)
    let loaded = model.load(try snapshot, generation: generation)
    #expect(loaded == .upToDate)
    #expect(hosts(model) == ["mac", "ws1", "ws2"])
  }

  /// This Mac comes first, whatever its name, and its needs come and go as
  /// its own updates do.
  @Test func thisMacComesFirstAndFollowsItsUpdates() throws {
    let shown = FleetModel(
      phase: .live,
      peers: [
        FleetPeer(host: "ws1", state: .online), FleetPeer(host: "zed", state: .online, isSelf: true),
        FleetPeer(host: "air", state: .unreachable),
      ])
    #expect(hosts(shown) == ["zed", "air", "ws1"])

    var model = FleetModel()
    let generation = sync(&model)
    _ = model.load(try snapshot, generation: generation)
    #expect(model.peers["mac"]?.needs == [])
    let needsRepair = model.apply(events[5])
    #expect(needsRepair == .upToDate)
    #expect(model.peers["mac"]?.needs.contains("t3 needs repair") == true)
    guard case .updated(let needy) = events[5].change else { return }
    let repaired = FleetPeer(
      host: "mac", state: .online, services: needy.services.filter { $0.name != "t3" },
      isSelf: true)
    let cleared = model.apply(FleetEvent(subscriptionID: subscription, change: .updated(repaired)))
    #expect(cleared == .upToDate)
    #expect(model.peers["mac"]?.needs.contains("t3 needs repair") == false)
    #expect(model.peers["mac"]?.isSelf == true)
  }

  @Test func resetForgetsAndAnOlderSyncsAnswersAreIgnored() throws {
    var model = FleetModel()
    let old = sync(&model)
    model.reset()
    #expect(model.phase == .disconnected)
    let ignored = [
      model.apply(events[0]), model.load(try snapshot, generation: old),
    ]
    #expect(ignored == [.upToDate, .upToDate])
    #expect(model.phase == .disconnected && model.peers.isEmpty)

    let generation = model.connecting()
    let stale = model.unavailable("not connected", generation: old)
    #expect(stale == .upToDate)
    #expect(model.phase == .syncing)
    model.subscribed(subscription, generation: generation)
    _ = model.load(try snapshot, generation: generation)
    #expect(model.phase == .live)
    model.reset()
    #expect(model.peers.isEmpty)
  }

  @Test func anUnreadableEventAsksForANewSnapshot() throws {
    var model = FleetModel()
    let generation = sync(&model)
    _ = model.load(try snapshot, generation: generation)
    let unreadable = FleetEvent(
      params: [
        "subscription_id": .string(subscription), "topic": "host.list.updated",
        "data": ["status": "online"],
      ])
    #expect(unreadable?.change == .unreadable)
    if let unreadable {
      let next = model.apply(unreadable)
      #expect(next == .resync)
    }
    // Other topics are not the fleet's.
    #expect(FleetEvent(params: ["subscription_id": "s", "topic": "host.changed"]) == nil)
  }

  /// `Fleet` over a stand-in server: it subscribes before it asks for the
  /// snapshot, events then apply as they come, and an unreadable one asks
  /// for the snapshot again, with no other calls and no timer.
  @Test(.timeLimit(.minutes(1)))
  func theFleetSubscribesFirstAndFollowsEvents() async throws {
    let calls = Mutex<[String]>([])
    let status = self.status
    let subscription = self.subscription
    let fleet = Fleet { (method: String, params: JSONValue?) async throws(RPCError) -> JSONValue in
      calls.withLock { $0.append(method) }
      switch method {
      case "events.subscribe":
        #expect(params == ["topics": ["host.list.*"]])
        return ["subscription_id": .string(subscription)]
      case "host.list":
        #expect(params == ["include_status": true])
        return status
      default: throw RPCError(.notFound, method)
      }
    }
    let changes = fleet.changes()
    await fleet.connected()
    #expect(calls.withLock { $0 } == ["events.subscribe", "host.list"])
    #expect(fleet.current.phase == .live)
    for notification in notifications.prefix(2) { fleet.received("event", notification["params"]) }
    #expect(fleet.current.peers["ws3"]?.state == .online)
    fleet.received("provider.registered", nil)  // not the fleet's

    // An event that cannot be read, so the snapshot is loaded again.
    fleet.received(
      "event",
      ["subscription_id": .string(subscription), "topic": "host.list.updated", "data": [:]])
    // What connecting changed is buffered, so this waits only if the new
    // snapshot is not loaded yet.
    for await _ in changes where fleet.current.phase == .live { break }
    #expect(calls.withLock { $0 } == ["events.subscribe", "host.list", "host.list"])

    fleet.disconnected()
    #expect(fleet.current.phase == .disconnected)
    #expect(fleet.current.peers.isEmpty)
  }

  @Test func aServerWithoutAFleetIsUnavailable() async {
    let fleet = Fleet { (method: String, _: JSONValue?) async throws(RPCError) -> JSONValue in
      guard method == "events.subscribe" else {
        throw RPCError(.notSupported, "fleet is not supported here")
      }
      return ["subscription_id": "sub_1"]
    }
    await fleet.connected()
    #expect(fleet.current.phase == .unavailable("fleet is not supported here"))
  }

  /// The link cancels a connection's `onConnect` when the connection ends,
  /// before it says so; one that only then gets to the fleet starts nothing.
  @Test(.timeLimit(.minutes(1)))
  func aCancelledConnectStartsNoSync() async {
    let calls = Mutex<[String]>([])
    let fleet = Fleet { (method: String, _: JSONValue?) async throws(RPCError) -> JSONValue in
      calls.withLock { $0.append(method) }
      throw RPCError(.unavailable, "not connected")
    }
    let (gate, opener) = AsyncStream.makeStream(of: Void.self)
    defer { opener.finish() }
    // Waits until cancelled: cancelling ends the wait for the stream.
    let connect = Task {
      for await _ in gate {}
      await fleet.connected()
    }
    connect.cancel()
    await connect.value
    #expect(calls.withLock { $0 }.isEmpty)
    #expect(fleet.current.phase == .disconnected)
  }

  /// The connection ends while the fleet subscribes: the call then fails,
  /// and that is not taken for the fleet being unavailable.
  @Test(.timeLimit(.minutes(1)))
  func aSyncCutOffByTheConnectionEndingStaysDisconnected() async {
    typealias Waiting = CheckedContinuation<Result<JSONValue, RPCError>, Never>
    let (asked, ask) = AsyncStream.makeStream(of: Waiting.self)
    let fleet = Fleet { (_: String, _: JSONValue?) async throws(RPCError) -> JSONValue in
      try await withCheckedContinuation { (continuation: Waiting) in _ = ask.yield(continuation) }
        .get()
    }
    async let sync: Void = fleet.connected()
    var pending = asked.makeAsyncIterator()
    let subscribe = await pending.next()
    #expect(fleet.current.phase == .syncing)
    fleet.disconnected()
    subscribe?.resume(returning: .failure(RPCError(.unavailable, "not connected")))
    await sync
    #expect(fleet.current.phase == .disconnected)
  }
}
