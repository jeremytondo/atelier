import Foundation
import ServerLink

/// The ops the Atelier server on this Mac is running, which reloading it
/// would cut short, as `op.list` names them. `service.restart` of atelier
/// counts them the same way: `service.logs` ops, which only follow a log,
/// do not count.
package struct ServerOps: Sendable {
  /// Each running op as "op_id (kind)", empty when there are none. Nil when
  /// the server cannot be asked, as with no link to it.
  package let running: @Sendable () async -> [String]?

  /// Over `link`; with no link, never known.
  init(link: ServerLink?) {
    running = {
      guard let link else { return nil }
      do throws(RPCError) {
        return Self.running(in: try await link.call("op.list", params: ["state": "running"]))
      } catch {
        return nil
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
}
