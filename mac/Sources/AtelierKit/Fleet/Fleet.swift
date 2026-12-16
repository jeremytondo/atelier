import Foundation
import ServerLink
import Synchronization

/// The fleet, live: this Mac and the other Atelier servers on the tailnet, as
/// the Atelier server on this Mac follows them. On each connection to that server it
/// subscribes to `host.list.*` and then loads `host.list`, which the server
/// answers from its cache, and from then on only the server's events change
/// it. Nothing polls: a new snapshot is asked for only on a new connection,
/// an event that cannot be read, or the first event after the server had no
/// fleet. `FleetModel` holds the rules.
public final class Fleet: Sendable {
  /// Calls a method on the Atelier server.
  typealias Call =
    @Sendable (_ method: String, _ params: JSONValue?) async throws(RPCError) -> JSONValue

  private let call: Call
  private let model = Mutex(FleetModel())
  private let listeners = Mutex<[UUID: AsyncStream<Void>.Continuation]>([:])

  init(call: @escaping Call) {
    self.call = call
  }

  /// Over `link`, or with no link, never connected.
  convenience init(link: ServerLink?) {
    self.init { (method: String, params: JSONValue?) async throws(RPCError) -> JSONValue in
      guard let link else {
        throw RPCError(.unavailable, "Atelier has no link to the Atelier server.")
      }
      return try await link.call(method, params: params)
    }
  }

  /// The fleet as it stands.
  public var current: FleetModel { model.withLock { $0 } }

  /// Says when `current` changed what it shows.
  public func changes() -> AsyncStream<Void> {
    let (stream, continuation) = AsyncStream.makeStream(
      of: Void.self, bufferingPolicy: .bufferingNewest(1))
    let id = UUID()
    listeners.withLock { $0[id] = continuation }
    continuation.onTermination = { [self] _ in listeners.withLock { $0[id] = nil } }
    return stream
  }

  /// A new connection to the server: subscribe first, so no change after
  /// the snapshot is missed, then load it. Called from the connection's
  /// `onConnect`, which the link cancels when the connection ends, before it
  /// calls `disconnected`; so a sync that starts only after that never does.
  func connected() async {
    let started: Int? = update { fleet in
      // Checked under the model's lock, which orders it with `disconnected`.
      Task.isCancelled ? nil : fleet.connecting()
    }
    guard let generation = started else { return }
    do throws(RPCError) {
      let result = try await call("events.subscribe", ["topics": ["host.list.*"]])
      guard case .string(let id)? = result["subscription_id"] else {
        throw RPCError(
          .internal, "The Atelier server's events.subscribe answer has no subscription_id.")
      }
      update { $0.subscribed(id, generation: generation) }
    } catch {
      // With no subscription, no event held meanwhile is this sync's, so
      // there is nothing to load after.
      update { _ = $0.unavailable(error.message, generation: generation) }
      return
    }
    await load(generation)
  }

  /// The connection ended.
  func disconnected() {
    update { $0.reset() }
  }

  /// One of the server's notifications; only `host.list.*` events matter here.
  /// On the link's thread, so events are taken in the order they came.
  func received(_ method: String, _ params: JSONValue?) {
    guard method == "event", let event = FleetEvent(params: params) else { return }
    let (next, generation) = update { fleet in (fleet.apply(event), fleet.generation) }
    if next == .resync { Task { await load(generation) } }
  }

  /// Loads `host.list`, and again for as long as what was held while
  /// loading asks for it.
  private func load(_ generation: Int) async {
    var next = FleetModel.Next.resync
    while next == .resync {
      let message: String
      do throws(RPCError) {
        let result = try await call("host.list", ["include_status": true])
        if let peers = FleetPeer.peers(inStatus: result) {
          next = update { $0.load(peers, generation: generation) }
          continue
        }
        message = "The Atelier server's host.list answer could not be read."
      } catch {
        message = error.message
      }
      next = update { $0.unavailable(message, generation: generation) }
    }
  }

  /// Changes the model, and tells the listeners when what it shows changed.
  @discardableResult
  private func update<T: Sendable>(_ change: (inout FleetModel) -> T) -> T {
    let (result, changed) = model.withLock { fleet in
      let before = (fleet.phase, fleet.peers)
      let result = change(&fleet)
      return (result, before != (fleet.phase, fleet.peers))
    }
    if changed {
      for listener in listeners.withLock({ Array($0.values) }) { listener.yield() }
    }
    return result
  }
}
