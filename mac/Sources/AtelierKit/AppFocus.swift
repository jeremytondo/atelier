import MacOS

extension Workspace {
  func focusApp(_ app: AppReference) async throws(AtelierError) -> Int32 {
    try await runCommand { [mac, patience] () async throws(AtelierError) in
      try await AppFocus.focus(app, mac: mac, patience: patience)
    }
  }
}

enum AppFocus {
  /// Setup already owns the command slot. It can use the returned process
  /// number to identify the launched app even before its first window exists.
  static func focus(_ app: AppReference, mac: any Mac, patience: Patience)
    async throws(AtelierError) -> Int32
  {
    let pid: Int32
    let running = mac.runningApp(app)
    if let running {
      // Reopening a running app can create a second window. Let macOS
      // return to its existing window on whichever Space it belongs to.
      guard await mac.activate(running) else {
        throw .failed("macOS would not activate \(app.name).")
      }
      pid = running
    } else {
      guard let launched = await mac.launch(app, activating: true) else {
        throw .failed("macOS would not launch \(app.name).")
      }
      pid = launched
    }
    let deadline = ContinuousClock.now + patience.transition
    var awaitingWindow = false
    repeat {
      let focus = await mac.focus()
      if focus.app == pid {
        if focus.window != nil {
          if focus.windowSpaces.isEmpty
            || mac.spaces().contains(where: {
              focus.windowSpaces.contains($0.currentSpace)
            })
          {
            return pid
          }
        } else if !awaitingWindow {
          guard running != nil, await needsWindow(pid, mac: mac) else { return pid }
          awaitingWindow = true
        }
      }
      guard ContinuousClock.now < deadline, !Task.isCancelled else {
        throw .uncertain("Could not confirm keyboard focus in \(app.name).")
      }
      try? await Task.sleep(for: patience.interval)
    } while true
  }

  /// Activation can leave a minimized window without the keyboard. Ask once
  /// for an ordinary window on a shown Desktop, otherwise give macOS time
  /// to switch to the app’s own Space. Windowless apps only need app focus.
  private static func needsWindow(_ pid: Int32, mac: any Mac) async -> Bool {
    guard mac.hasAccessibility, let snapshot = await mac.snapshot() else { return false }
    let shown = Set(snapshot.displays.map(\.currentSpace))
    let windows = snapshot.windows.filter { $0.app == pid }
    if let window = windows.first(where: {
      $0.report == .ordinary && !shown.isDisjoint(with: $0.spaces)
    }) {
      let current = await mac.focus()
      if current.app == pid, current.window == nil {
        _ = await mac.raise(window: window.id, of: pid)
      }
      return true
    }
    return windows.contains { !$0.spaces.isEmpty && shown.isDisjoint(with: $0.spaces) }
  }
}
