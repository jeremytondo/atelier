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

  /// Each running op as "op_id (kind)", empty when there are none. Nil when
  /// it cannot be known: no link to the server, a server that does not
  /// answer within `timeout`, or an answer that cannot be read.
  package let running: @Sendable () async -> [String]?

  /// Over `link`; with no link, never known.
  init(link: ServerLink?, timeout: Duration = Self.timeout) {
    running = {
      guard let link else { return nil }
      return await Self.within(timeout) {
        do throws(RPCError) {
          return Self.running(in: try await link.call("op.list", params: ["state": "running"]))
        } catch {
          return nil
        }
      }
    }
  }

  package init(running: @escaping @Sendable () async -> [String]?) {
    self.running = running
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

  /// What `work` gives, or nil when it takes longer than `limit`; a hung
  /// server must not hold up whoever asks. `work` is left to end by itself.
  static func within<T: Sendable>(
    _ limit: Duration, _ work: @escaping @Sendable () async -> T?
  ) async -> T? {
    let waiting = Mutex<CheckedContinuation<T?, Never>?>(nil)
    let finish: @Sendable (T?) -> Void = { value in
      waiting.withLock { $0.take() }?.resume(returning: value)
    }
    return await withCheckedContinuation { continuation in
      waiting.withLock { $0 = continuation }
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
  }
}
