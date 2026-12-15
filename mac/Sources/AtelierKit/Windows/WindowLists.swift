import MacOS

/// One window for as long as the Mac stays up: window and process numbers
/// come round again, but not together with the moment the process launched.
struct WindowIdentity: Hashable, Codable, Sendable {
  var app: Int32
  var id: UInt32
  /// Nil when macOS has no launch time for the app. Such a window is listed
  /// but never saved, since a later one could not be told from it.
  var launched: Double?

  init(_ window: WindowFacts) {
    app = window.app
    id = window.id
    launched = window.appLaunched
  }

  /// A missing launch time can bridge consecutive live observations only.
  /// Two known launch times must always agree.
  func matches(_ current: Self, continuouslyListed: Bool) -> Bool {
    guard id == current.id, app == current.app else { return false }
    guard let launched, let other = current.launched else { return continuouslyListed }
    return launched == other
  }
}

public enum WindowMove: Hashable, Sendable {
  /// So many slots later, or earlier when negative.
  case by(Int)
  /// To this one-based slot.
  case toSlot(Int)
}

/// Every Desktop's windows in the order their numbers follow. Membership
/// follows macOS: a window is listed on every Desktop it belongs to, and each
/// list keeps its own order. Full-screen and Split View Spaces have no list.
///
/// A list starts with the focused window, then the visible ones front to
/// back, then the rest. After that only arrivals, which append, and closures
/// and departures, which close ranks, change it. Absence of evidence changes
/// nothing: a window stays while WindowServer lists it, unless its app says
/// it is gone or WindowServer places it elsewhere.
struct WindowLists: Equatable, Sendable {
  /// Commands only see windows in the current census. Keep their order
  /// separately so a temporary omission cannot turn a window into an arrival.
  private(set) var byDesktop: [UInt64: [WindowIdentity]] = [:]
  private(set) var order: [UInt64: [WindowIdentity]] = [:]

  mutating func reconcile(with snapshot: Snapshot, focused: UInt32?) {
    let open = Self.openWindows(in: snapshot, previously: byDesktop)
    let openIDs = Set(open.map(\.id))
    let reported = Dictionary(snapshot.windows.map { ($0.id, $0) }) { first, _ in first }
    // Apps describe only windows on shown Spaces, so a window already listed
    // anywhere is taken as ordinary wherever it turns up next.
    let known = Set(byDesktop.values.joined())
    let desktops = snapshot.displays.flatMap(\.spaces).filter(\.isDesktop).map(\.id)

    for desktop in desktops {
      let here = open.filter {
        $0.spaces.contains(desktop)
          && ($0.report == .ordinary || known.contains(WindowIdentity($0)))
      }
      guard let previous = order[desktop] else {
        let rank = { (window: WindowFacts) in
          window.id == focused ? 0 : window.isOnScreen ? 1 : 2
        }
        // The sort is stable, so front-to-back order survives within each rank.
        byDesktop[desktop] = here.sorted { rank($0) < rank($1) }.map(WindowIdentity.init)
        order[desktop] = byDesktop[desktop]
        continue
      }
      var list: [WindowIdentity] = []
      var remembered: [WindowIdentity] = []
      let listed = Set(byDesktop[desktop, default: []].map(\.id))
      for window in previous {
        let wasListed = listed.contains(window.id)
        guard let facts = reported[window.id] else {
          // Allow one gap in WindowServer's list, without leaving a selectable slot.
          if wasListed, window.launched != nil { remembered.append(window) }
          continue
        }
        let current = WindowIdentity(facts)
        guard window.matches(current, continuouslyListed: wasListed),
          facts.spaces.contains(desktop) || (wasListed && facts.spaces.isEmpty)
        else { continue }
        // A closed window can linger in WindowServer, and a hidden Desktop
        // can have no Accessibility answers. Keep only the position until
        // the window is confirmed again. Inactive tabs lose membership.
        guard openIDs.contains(window.id),
          wasListed || facts.report == .ordinary || known.contains(current)
        else {
          if current == window, window.launched != nil, facts.spaces.contains(desktop) {
            remembered.append(window)
          }
          continue
        }
        list.append(current)
        // Keep the last known launch time for the next comparison.
        remembered.append(current.launched == nil ? window : current)
      }
      let arrivals = here.map(WindowIdentity.init).filter { !list.contains($0) }
      byDesktop[desktop] = list + arrivals
      order[desktop] = remembered + arrivals
    }
    byDesktop = byDesktop.filter { desktops.contains($0.key) && !$0.value.isEmpty }
    order = order.filter { desktops.contains($0.key) && !$0.value.isEmpty }
  }

  /// WindowServer retains closed windows and inactive native tabs. Its app
  /// leaving one out is proof only on a shown Space. When membership is empty,
  /// use its last listed Desktop: inactive tabs lose their Space membership.
  private static func openWindows(
    in snapshot: Snapshot, previously lists: [UInt64: [WindowIdentity]]
  ) -> [WindowFacts] {
    let shown = Set(snapshot.displays.map(\.currentSpace))
    let previouslyShown = Set(lists.filter { shown.contains($0.key) }.values.joined())
    return snapshot.windows.filter { window in
      guard window.report == .missing, !window.isOnScreen else { return true }
      if window.spaces.isEmpty {
        return !previouslyShown.contains(WindowIdentity(window))
      }
      return shown.isDisjoint(with: window.spaces)
    }
  }

  /// Starts from lists saved by an earlier run. Space numbers come round
  /// again after a restart, so a saved list is believed only when one of its
  /// windows is still open and still on that Desktop. An anchored list gets
  /// the same allowance for a missing window as any other census.
  mutating func restore(
    _ saved: [UInt64: [WindowIdentity]], with snapshot: Snapshot, focused: UInt32?
  ) {
    let census = Dictionary(
      Self.openWindows(in: snapshot, previously: saved).map { (WindowIdentity($0), $0) }
    ) {
      first, _ in first
    }
    let reported = Dictionary(snapshot.windows.map { ($0.id, WindowIdentity($0)) }) {
      first, _ in first
    }
    byDesktop = saved.mapValues { windows in
      var seen = Set<WindowIdentity>()
      // A saved identity must match exactly if its number is in use.
      return windows.filter { window in
        guard window.launched != nil, seen.insert(window).inserted else { return false }
        return reported[window.id].map { $0 == window } ?? true
      }
    }.filter { desktop, windows in
      windows.contains { census[$0]?.spaces.contains(desktop) == true }
    }
    order = byDesktop
    reconcile(with: snapshot, focused: focused)
  }

  /// False when nothing moved: the window is not listed there, or is already
  /// in the slot the move comes to once held within the list.
  mutating func move(_ window: WindowIdentity, on desktop: UInt64, _ move: WindowMove) -> Bool {
    guard var list = byDesktop[desktop], let from = list.firstIndex(of: window) else {
      return false
    }
    // Held within the list before any arithmetic, so no number is too large.
    let last = list.count - 1
    let to =
      switch move {
      case .by(let offset): from + min(max(offset, -from), last - from)
      case .toSlot(let slot): min(max(slot, 1), list.count) - 1
      }
    guard to != from else { return false }
    list.insert(list.remove(at: from), at: to)
    byDesktop[desktop] = list
    // An explicit move supersedes any remembered positions on this Desktop.
    order[desktop] = list
    return true
  }

  mutating func forget(desktop: UInt64) {
    byDesktop[desktop] = nil
    order[desktop] = nil
  }
}
