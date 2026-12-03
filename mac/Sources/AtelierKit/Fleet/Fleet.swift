import Foundation
import ServerLink
import Synchronization

/// The fleet, live: the other Atelier servers on the tailnet, as the Atelier
/// server on this Mac follows them. On each connection to that server it
/// subscribes to `fleet.*` and then loads `fleet.status`, which the server
/// answers from its cache, and from then on only the server's events change
/// it. Nothing polls: a new snapshot is asked for only on a new connection,
/// an event that cannot be read, or the first event after the server had no
/// fleet. `FleetModel` holds the rules.
public final class Fleet: Sendable {
  /// Calls a method on the Atelier server.
  typealias Call =
    @Sendable (_ method: String, _ params: JSONValue?) async -> Result<JSONValue, RPCError>

  private let call: Call
  private let model = Mutex(FleetModel())
  private let listeners = Mutex<[UUID: AsyncStream<Void>.Continuation]>([:])

  init(call: @escaping Call) {
    self.call = call
  }

  /// Over `link`, or with no link, never connected.
  convenience init(link: ServerLink?) {
    self.init { method, params in
      guard let link else {
        return .failure(RPCError(.unavailable, "Atelier has no link to the Atelier server."))
      }
      do throws(RPCError) {
        return .success(try await link.call(method, params: params))
      } catch {
        return .failure(error)
      }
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
    switch await call("events.subscribe", ["topics": ["fleet.*"]]) {
    case .success(let result):
      guard case .string(let id)? = result["subscription_id"] else {
        failed("The Atelier server's events.subscribe answer has no subscription_id.", generation)
        return
      }
      update { $0.subscribed(id, generation: generation) }
      await load(generation)
    case .failure(let error):
      failed(error.message, generation)
    }
  }

  /// The connection ended.
  func disconnected() {
    update { $0.reset() }
  }

  /// One of the server's notifications; only `fleet.*` events matter here.
  /// On the link's thread, so events are taken in the order they came.
  func received(_ method: String, _ params: JSONValue?) {
    guard method == "event", let event = FleetEvent(params: params) else { return }
    let (next, generation) = update { fleet in (fleet.apply(event), fleet.generation) }
    if next == .resync { Task { await load(generation) } }
  }

  /// Loads `fleet.status`, and again for as long as what was held while
  /// loading asks for it.
  private func load(_ generation: Int) async {
    var next = FleetModel.Next.resync
    while next == .resync {
      switch await call("fleet.status", nil) {
      case .success(let result):
        if let peers = FleetPeer.peers(inStatus: result) {
          next = update { $0.load(peers, generation: generation) }
        } else {
          next = update {
            $0.unavailable(
              "The Atelier server's fleet.status answer could not be read.",
              generation: generation)
          }
        }
      case .failure(let error):
        next = update { $0.unavailable(error.message, generation: generation) }
      }
    }
  }

  /// Subscribing failed. With no subscription, no event held meanwhile is
  /// this sync's, so there is nothing to load after.
  private func failed(_ message: String, _ generation: Int) {
    update { _ = $0.unavailable(message, generation: generation) }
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
