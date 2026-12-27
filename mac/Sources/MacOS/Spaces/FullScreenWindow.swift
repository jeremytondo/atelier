import Foundation

/// WindowServer's representative window for a full-screen or Split View
/// Space. A Split View target must belong to a tile of that same Space; no
/// app-name or window-title guessing is allowed.
struct FullScreenWindow: Sendable, Equatable {
  let id: UInt32
  let app: pid_t

  static func read(space: UInt64, on display: String, from raw: [[String: Any]])
    -> FullScreenWindow?
  {
    guard let screen = raw.first(where: { $0["Display Identifier"] as? String == display }),
      let spaces = screen["Spaces"] as? [[String: Any]],
      let target = spaces.first(where: { DisplaySpaces.id(of: $0) == space }),
      (target["type"] as? NSNumber)?.intValue == 4,
      let window = target["fs_wid"] as? NSNumber,
      let id = UInt32(exactly: window.int64Value), id != 0,
      let layout = target["TileLayoutManager"] as? [String: Any],
      let tiles = layout["TileSpaces"] as? [[String: Any]],
      let tile = tiles.first(where: { ($0["TileWindowID"] as? NSNumber) == window }),
      (tile["ManagedSpaceID"] as? NSNumber)?.uint64Value == space,
      (tile["fs_wid"] as? NSNumber) == window,
      let pid = tile["pid"] as? NSNumber, let app = pid_t(exactly: pid.int64Value), app > 0
    else { return nil }

    // Split View can report both apps at the Space level. Only the tile
    // matching the representative window tells us which PID to activate.
    let owners = (target["pid"] as? [NSNumber]) ?? [target["pid"] as? NSNumber].compactMap { $0 }
    guard owners.contains(pid) else { return nil }
    return FullScreenWindow(id: id, app: app)
  }
}
