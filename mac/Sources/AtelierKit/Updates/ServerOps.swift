import Foundation
import ServerLink
import Synchronization

/// The ops the Atelier server on this Mac is running, which reloading it
/// would cut short, as `op.list` names them. `service.restart` of atelier
/// counts them the same way: `service.logs` ops, which only follow a log,
/// do not count.
package struct ServerOps: Sendable {
  /// How long a server is given to answer.
  static let timeout = Duration.seconds(10)

  /// What asking came to.
  package enum Answer: Equatable, Sendable {
    /// Each running op as "op_id (kind)", empty when there are none.
    case running([String])
    /// No link to the server is up: nothing could be asked.
    case notConnected
    /// A link is up and no answer came within `timeout`, or none that can
    /// be read: the server is there, and may be running anything.
    case unknown
  }

  package let ask: @Sendable () async -> Answer

  /// Over `link`; with no link, never connected. One `op.list` is out at a
  /// time, which every asker meanwhile waits on, so asking a server that
  /// does not answer piles nothing up.
  init(link: ServerLink?, timeout: Duration = Self.timeout) {
    let flight = Flight()
    ask = {
      guard let link, link.isConnected else { return .notConnected }
      let call = flight.join {
        do throws(RPCError) {
          let result = try await link.call("op.list", params: ["state": "running"])
          return Self.running(in: result).map { .running($0) } ?? .unknown
        } catch {
          return link.isConnected ? .unknown : .notConnected
        }
      }
      return await Self.within(timeout) { await call.value } ?? .unknown
    }
  }

  package init(ask: @escaping @Sendable () async -> Answer) {
    self.ask = ask
  }

  /// Answers from `running`: nil is an answer that could not be had.
  package init(running: @escaping @Sendable () async -> [String]?) {
    ask = { await running().map { .running($0) } ?? .unknown }
  }

  /// The running ops; nil when they cannot be known, for whatever reason.
  func running() async -> [String]? {
    if case .running(let ops) = await ask() { return ops }
    return nil
  }

  /// What `op.list` answered, as a person reads it; nil for an answer that
  /// cannot be read.
  static func running(in result: JSONValue) -> [String]? {
    guard case .array(let ops)? = result["ops"] else { return nil }
    return ops.compactMap { op in
      guard case .string(let id)? = op["op_id"] else { return nil }
      var kind = ""
      if case .string(let named)? = op["kind"] { kind = named }
      if case .string(let state)? = op["state"], state != "running" { return nil }
      return kind == "service.logs" ? nil : kind.isEmpty ? id : "\(id) (\(kind))"
    }
  }

  /// The one call out, which askers share until it ends.
  final class Flight: Sendable {
    private let current = Mutex<Task<Answer, Never>?>(nil)

    func join(_ work: @escaping @Sendable () async -> Answer) -> Task<Answer, Never> {
      current.withLock { current in
        if let current { return current }
        let task = Task { [self] in
          let answer = await work()
          self.current.withLock { $0 = nil }
          return answer
        }
        current = task
        return task
      }
    }
  }

  /// What `work` gives, or nil when it takes longer than `limit` or the
  /// asker is cancelled; a hung server must not hold up whoever asks.
  /// `work` is left to end by itself.
  static func within<T: Sendable>(
    _ limit: Duration, _ work: @escaping @Sendable () async -> T?
  ) async -> T? {
    /// The asker's continuation, once there is one, and whether it has an
    /// answer already, which a cancellation before it came may give.
    let waiting = Mutex<(CheckedContinuation<T?, Never>?, done: Bool)>((nil, false))
    let finish: @Sendable (T?) -> Void = { value in
      waiting.withLock { waiting -> CheckedContinuation<T?, Never>? in
        guard !waiting.done else { return nil }
        waiting.done = true
        return waiting.0.take()
      }?.resume(returning: value)
    }
    return await withTaskCancellationHandler {
      await withCheckedContinuation { continuation in
        let early = waiting.withLock { waiting in
          if waiting.done { return true }
          waiting.0 = continuation
          return false
        }
        // Cancelled before it began: nothing to wait for.
        if early {
          continuation.resume(returning: nil)
          return
        }
        let timer = Task {
          // Cancelled once the work is done: then it is not a timeout.
          guard (try? await Task.sleep(for: limit)) != nil else { return }
          finish(nil)
        }
        Task {
          finish(await work())
          timer.cancel()
        }
      }
    } onCancel: {
      finish(nil)
    }
  }
}
