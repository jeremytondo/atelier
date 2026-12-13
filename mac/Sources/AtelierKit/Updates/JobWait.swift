import Foundation

/// A wait with a time limit, as for the Atelier server's jobs before a reload
/// or a restart: past `limit` it is overdue, and says so once, for a notice.
/// It waits on after that; nothing is ever cut short for it.
struct JobWait: Sendable {
  /// How long a wait goes on before it is overdue.
  static let limit: TimeInterval = 15 * 60

  /// When the wait began.
  let since: Date
  private var noticed = false

  init(since: Date) {
    self.since = since
  }

  /// Another look at `at`: whether it is overdue, and whether that is news.
  mutating func step(at: Date, limit: TimeInterval = Self.limit) -> (overdue: Bool, notify: Bool) {
    let overdue = at.timeIntervalSince(since) >= limit
    defer { if overdue { noticed = true } }
    return (overdue, overdue && !noticed)
  }
}
