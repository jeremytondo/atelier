import Foundation
import ServerLink

/// One member of the fleet, as the Atelier server's `host.list` and its
/// `host.list.*` events carry it: the server's cached snapshot of this Mac,
/// flagged self, or of a peer, another Atelier server on the tailnet. Only
/// what the menu shows is read, and a field a newer server adds is ignored.
public struct FleetPeer: Equatable, Sendable {
  /// Whether the server is connected to the peer.
  public enum State: Equatable, Sendable {
    /// Connected, its snapshot hydrated and its events followed.
    case online
    /// Found, and not yet reached.
    case connecting
    /// The last attempt to reach it failed; `lastError` says why.
    case unreachable
    case offline
    case stale
    /// A state this app does not know, from a newer server.
    case other(String)

    init(_ name: String) {
      switch name {
      case "online": self = .online
      case "connecting": self = .connecting
      case "offline": self = .offline
      case "unreachable": self = .unreachable
      default: self = .other(name)
      }
    }

    public var name: String {
      switch self {
      case .online: "online"
      case .connecting: "connecting"
      case .offline: "offline"
      case .stale: "discovery stale"
      case .unreachable: "unreachable"
      case .other(let name): name
      }
    }
  }

  /// The peer's short name, such as ws1, which identifies it in the fleet.
  public let host: String
  /// Whether it is this Mac, the machine the server runs on, rather than a
  /// peer. It starts connecting until the first read.
  public let isSelf: Bool
  public let state: State
  /// When the peer last answered or sent an event.
  public let lastSeen: Date?
  /// Why the peer is unreachable.
  public let lastError: String?
  public let atelierVersion: String?
  public let compatibility: String?
  /// From the peer's `host.status`, such as linux and amd64.
  public let os: String?
  public let arch: String?
  /// Its services' versions, as its `service.list` reports them; empty for
  /// a peer that reports none, such as an older one.
  public let services: [FleetService]

  package init(
    host: String, state: State, lastSeen: Date? = nil, lastError: String? = nil,
    atelierVersion: String? = nil, compatibility: String? = nil, os: String? = nil, arch: String? = nil,
    services: [FleetService] = [], isSelf: Bool = false
  ) {
    self.host = host
    self.isSelf = isSelf
    self.state = state
    self.lastSeen = lastSeen
    self.lastError = lastError
    self.atelierVersion = atelierVersion
    self.compatibility = compatibility
    self.os = os
    self.arch = arch
    self.services = services
  }

  /// Only show current needs for online peers. Offline snapshots may be stale.
  public var needs: [String] {
    guard state == .online else { return [] }
    var items = services.flatMap(\.needs)
    if compatibility == "incompatible" {
      items.insert("Incompatible API. Upgrade Atelier on \(host).", at: 0)
    }
    return items
  }

  /// A peer from JSON, or nil when it is not one.
  init?(_ json: JSONValue?) {
    guard case .string(let host)? = json?["host"], case .string(let state)? = json?["status"]
    else { return nil }
    self.init(
      host: host, state: json?["discovery_stale"] == .bool(true) ? .stale : State(state),
      lastSeen: Self.string(json?["last_seen"]).flatMap(Self.date),
      lastError: Self.string(json?["last_error"]),
      atelierVersion: Self.string(json?["atelier_version"]),
      compatibility: Self.string(json?["compatibility"]),
      os: Self.string(json?["host_status"]?["os"]),
      arch: Self.string(json?["host_status"]?["arch"]),
      services: Self.services(json?["services"]),
      isSelf: json?["self"] == .bool(true))
  }

  private static func services(_ json: JSONValue?) -> [FleetService] {
    guard case .array(let list)? = json else { return [] }
    return list.compactMap { FleetService($0) }
  }

  static func string(_ json: JSONValue?) -> String? {
    guard case .string(let text)? = json else { return nil }
    return text
  }

  /// The peers in `host.list`'s result, or nil when it does not hold them.
  static func peers(inStatus result: JSONValue) -> [FleetPeer]? {
    guard case .array(let list)? = result["hosts"] else { return nil }
    let peers = list.compactMap { FleetPeer($0) }
    return peers.count == list.count ? peers : nil
  }

  /// Thread-safe, so one serves every peer.
  nonisolated(unsafe) private static let formatter = ISO8601DateFormatter()

  /// Go writes times as RFC 3339 with up to nine fractional digits, which
  /// the formatter does not take; seconds are plenty here.
  static func date(_ text: String) -> Date? {
    var whole = text
    if let dot = text.firstIndex(of: ".") {
      let fraction = text[text.index(after: dot)...]
      let end = fraction.firstIndex(where: { !$0.isNumber }) ?? fraction.endIndex
      whole = String(text[..<dot]) + String(text[end...])
    }
    return formatter.date(from: whole)
  }
}

/// One service on a peer, as the peer's `service.list` reports its versions:
/// what runs, what a restart would start, the channel it follows, and
/// whether it needs a restart, a repair or an update. The peer works these
/// out; nothing here does.
public struct FleetService: Equatable, Sendable {
  /// atelier, rex or t3.
  public let name: String
  public let running: String?
  public let installed: String?
  /// Such as stable, preview or nightly; nil when unknown.
  public let channel: String?
  /// Each nil when the peer can't tell.
  public let needsRestart: Bool?
  public let behind: Bool?
  /// T3's own verdict on its service, such as needs_repair; nil for the
  /// others.
  public let verdict: String?

  package init(
    name: String, running: String? = nil, installed: String? = nil, channel: String? = nil,
    needsRestart: Bool? = nil, behind: Bool? = nil, verdict: String? = nil
  ) {
    self.name = name
    self.running = running
    self.installed = installed
    self.channel = channel
    self.needsRestart = needsRestart
    self.behind = behind
    self.verdict = verdict
  }

  /// A service from a snapshot's `services`, or nil when it is not one.
  init?(_ json: JSONValue) {
    guard case .string(let name)? = json["name"] else { return nil }
    let versions = json["versions"]
    let channel = FleetPeer.string(versions?["channel"])
    self.init(
      name: name,
      running: FleetPeer.string(versions?["running"]),
      installed: FleetPeer.string(versions?["installed"]),
      channel: channel == "unknown" ? nil : channel,
      needsRestart: Self.bool(versions?["needs_restart"]),
      behind: Self.bool(versions?["behind"]),
      verdict: FleetPeer.string(json["verdict"]?["status"]))
  }

  private static func bool(_ json: JSONValue?) -> Bool? {
    guard case .bool(let value)? = json else { return nil }
    return value
  }

  /// What it needs, in words: a restart, a repair, an update.
  public var needs: [String] {
    var needs: [String] = []
    if needsRestart == true { needs.append("\(name) needs a restart") }
    if verdict == "needs_repair" { needs.append("\(name) needs repair") }
    if behind == true { needs.append("\(name) is behind") }
    return needs
  }
}

/// One of the server's events on a `host.list.*` subscription.
struct FleetEvent: Equatable, Sendable {
  enum Change: Equatable, Sendable {
    /// `host.list.added` and `host.list.updated`: the peer's whole snapshot.
    case added(FleetPeer)
    case updated(FleetPeer)
    /// `host.list.removed`: the peer's last snapshot.
    case removed(FleetPeer)
    /// Another `host.list.*` topic, such as `host.list.restarted`, which comes
    /// before the `host.list.updated` with the peer's new snapshot: nothing
    /// to show.
    case other
    /// A `host.list.*` event whose data could not be read, so what is shown
    /// may now be wrong.
    case unreadable
  }

  let subscriptionID: String
  let change: Change

  init(subscriptionID: String, change: Change) {
    self.subscriptionID = subscriptionID
    self.change = change
  }

  /// The event in an `event` notification's params, or nil when it is not
  /// a `host.list.*` event.
  init?(params: JSONValue?) {
    guard let params, case .string(let id)? = params["subscription_id"],
      case .string(let topic)? = params["topic"], topic.hasPrefix("host.list.")
    else { return nil }
    let data = params["data"]
    let change: Change
    switch topic {
    case "host.list.added": change = FleetPeer(data).map(Change.added) ?? .unreadable
    case "host.list.updated": change = FleetPeer(data).map(Change.updated) ?? .unreadable
    case "host.list.removed": change = FleetPeer(data).map(Change.removed) ?? .unreadable
    default: change = .other
    }
    self.init(subscriptionID: id, change: change)
  }
}

/// The fleet as the Atelier server on this Mac sees it, kept from one
/// `host.list` snapshot and the `host.list.*` events after it, with no polling.
/// Nothing here talks to the server: `Fleet` feeds it.
///
/// On each connection, `connecting` starts a sync, the link subscribes to
/// `host.list.*` first and tells `subscribed`, and then asks for `host.list`
/// and hands it to `load`. Events that arrive before the snapshot is loaded
/// are held, then applied on top of it in order. That is right whichever of
/// the two the server sent first: every change to the server's cache is
/// published, so the subscription's events cover every change since it
/// began, and `added` and `updated` carry the peer's whole snapshot, so the
/// last one applied for a peer is its state, whether or not the snapshot
/// already had it. (A peer's `last_seen` is the one field the server updates
/// without an event, so it may show a moment older than the snapshot's.)
///
/// Within a connection the server never skips an event: a client that falls
/// behind is cut off, and syncs again on reconnecting. So a new snapshot is
/// asked for, with `.resync`, only when an event cannot be read, or when the
/// first event comes after the server had no fleet.
///
/// Outside AtelierKit it is read-only: what it shows is `phase` and
/// `sortedPeers`.
public struct FleetModel: Equatable, Sendable {
  public enum Phase: Equatable, Sendable {
    /// Not connected to the Atelier server.
    case disconnected
    /// Subscribed, or subscribing, with the snapshot on its way.
    case syncing
    /// The snapshot is loaded and events apply as they come.
    case live
    /// The server has no fleet, why being its error's message: `fleet` is not
    /// one of its capabilities when it has no Tailscale or runs with
    /// `--fleet=false`. Tried again on the next connection, or on the first
    /// `host.list.*` event, which says the fleet came up.
    case unavailable(String)
  }

  /// Whether to load a new snapshot.
  enum Next: Equatable, Sendable {
    case upToDate
    case resync
  }

  public private(set) var phase = Phase.disconnected
  /// The members by host: this Mac and its peers.
  private(set) var peers: [String: FleetPeer] = [:]
  /// Counts syncs and resets, so the answer to an older one's call is not
  /// taken for the current one's.
  private(set) var generation = 0
  private var subscriptionID: String?
  /// The events that came while syncing, in order, for whichever
  /// subscription; only the current one's apply.
  private var held: [FleetEvent] = []

  init() {}

  /// A fleet as it might stand, for showing it.
  package init(phase: Phase, peers: [FleetPeer]) {
    self.phase = phase
    self.peers = Dictionary(peers.map { ($0.host, $0) }, uniquingKeysWith: { $1 })
  }

  /// The members: this Mac first, then the peers by host name.
  public var sortedPeers: [FleetPeer] {
    peers.values.sorted { ($0.isSelf ? 0 : 1, $0.host) < ($1.isSelf ? 0 : 1, $1.host) }
  }

  /// Disconnected: nothing is known.
  mutating func reset() {
    generation += 1
    phase = .disconnected
    peers = [:]
    subscriptionID = nil
    held = []
  }

  /// A new connection's sync begins. What it returns is the sync's, for
  /// `subscribed`, `load` and `unavailable`.
  mutating func connecting() -> Int {
    reset()
    phase = .syncing
    return generation
  }

  /// `events.subscribe` answered.
  mutating func subscribed(_ subscriptionID: String, generation: Int) {
    guard generation == self.generation else { return }
    self.subscriptionID = subscriptionID
  }

  /// `host.list` answered with `hosts`. The events held while syncing
  /// apply on top, in order.
  mutating func load(_ peers: [FleetPeer], generation: Int) -> Next {
    guard generation == self.generation, phase == .syncing, subscriptionID != nil else {
      return .upToDate
    }
    self.peers = Dictionary(peers.map { ($0.host, $0) }, uniquingKeysWith: { $1 })
    phase = .live
    return replay()
  }

  /// Subscribing or `host.list` failed, `message` saying why.
  mutating func unavailable(_ message: String, generation: Int) -> Next {
    guard generation == self.generation, phase == .syncing else { return .upToDate }
    peers = [:]
    phase = .unavailable(message)
    // An event already held means the fleet came up meanwhile.
    return replay()
  }

  /// An event arrived.
  mutating func apply(_ event: FleetEvent) -> Next {
    switch phase {
    case .disconnected:
      return .upToDate
    case .syncing:
      held.append(event)
      return .upToDate
    case .live, .unavailable:
      // Another subscription's, such as an older connection's.
      guard event.subscriptionID == subscriptionID else { return .upToDate }
      if phase != .live || event.change == .unreadable {
        // A fleet that has just come up, or an event that cannot be read:
        // only a new snapshot says what the fleet is now.
        phase = .syncing
        return .resync
      }
      switch event.change {
      case .added(let peer), .updated(let peer): peers[peer.host] = peer
      case .removed(let peer): peers[peer.host] = nil
      case .other, .unreadable: break
      }
      return .upToDate
    }
  }

  /// Applies the held events. One that asks for a new snapshot leaves the
  /// rest held for after it.
  private mutating func replay() -> Next {
    while !held.isEmpty {
      let event = held.removeFirst()
      if apply(event) == .resync { return .resync }
    }
    return .upToDate
  }
}
