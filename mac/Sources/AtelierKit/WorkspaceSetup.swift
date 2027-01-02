import Foundation
import MacOS

struct SetupResult: Sendable {
  var changed = false
  var problems: [Problem] = []
}

extension CommandRunner {
  func runSetup() async throws(AtelierError) -> SetupResult {
    await config.ready()
    return try await workspace.runCommand { () async throws(AtelierError) in
      let settings = await config.store.current.navigation
      var result = SetupResult()
      let names = settings.desktops.map(\.name)
      let before = await workspace.namedSpaces()
      var failed = Set<String>()
      let ensured = await workspace.ensureDesktops(names)
      for name in names {
        switch ensured[name] {
        case .success:
          if before[name] == nil { result.changed = true }
        case .failure(let error):
          failed.insert(name)
          result.problems.append(Problem(location: "Desktop \(name)", message: error.message))
        case nil: break
        }
      }
      let placement = await config.store.refreshPlacement()
      result.problems += placement.problems
      await settings.openApps(
        mac: mac,
        desktops: placement.live.filter { !failed.contains($0.key) }.mapValues { $0.map(\.id) },
        result: &result)
      return result
    }
  }
}

extension NavigationSettings {
  var rules: [AppPlacement.Rule] {
    apps.compactMap { app in app.desktop.map { (app.name, $0) } }
  }

  static func resolve(_ name: String, mac: any Mac) -> AppReference? {
    guard MacProvider.isPlainAppName(name) else { return nil }
    if let app = mac.findApp(named: name) { return app }
    guard let app = mac.findApp(bundleID: name), app.isInAppFolder || mac.runningApp(app) != nil
    else { return nil }
    return app
  }

  func openApps(mac: any Mac, desktops live: [String: [UInt64]], result: inout SetupResult) async {
    let defaults = Set(
      desktops.filter(\.fill).compactMap { desktop -> UInt64? in
        guard let ids = live[desktop.name], ids.count == 1 else { return nil }
        return ids.first
      })
    var visited = Set<URL>()
    for name in launches {
      func skip(_ reason: String) -> Problem {
        Problem(location: "setup.apps \(name)", message: reason)
      }
      guard let app = Self.resolve(name, mac: mac) else {
        result.problems.append(skip("app not found, check the name or bundle ID"))
        continue
      }
      guard visited.insert(app.url).inserted, mac.runningApp(app) == nil else { continue }
      let rules = apps.filter { Self.resolve($0.name, mac: mac)?.url == app.url }
      guard rules.count <= 1, !invalidApps.contains(name.lowercased()),
        !invalidApps.contains(app.name.lowercased()),
        !invalidApps.contains(app.bundleID?.lowercased() ?? "")
      else {
        result.problems.append(skip("fix invalid or duplicate app settings before running setup"))
        continue
      }
      let rule = rules.first
      if let target = rule?.desktop {
        guard !invalidDesktops.contains(target), live[target]?.count == 1 else {
          result.problems.append(
            skip(
              "Desktop \(target) is missing or ambiguous. Give it a unique name and rerun setup."))
          continue
        }
      }
      let mayFill = rule?.fill ?? !defaults.isEmpty
      let baseline = mayFill ? await mac.snapshot() : nil
      guard mac.runningApp(app) == nil else { continue }
      guard let pid = await mac.launch(app, activating: false) else {
        result.problems.append(skip("macOS could not open the app"))
        continue
      }
      result.changed = true
      if mayFill {
        guard let baseline else {
          result.problems.append(skip("could not identify existing windows safely for Fill"))
          continue
        }
        if let reason = await fillNewWindows(
          mac: mac, pid: pid, baseline: baseline,
          override: rule?.fill, defaults: defaults)
        {
          result.problems.append(skip(reason))
        }
      }
    }
  }

  // Observe only the initial window batch of a process this run started. Never
  // register a focus observer or wait for another window after the batch.
  private func fillNewWindows(
    mac: any Mac, pid: Int32, baseline: Snapshot,
    override: Bool?, defaults: Set<UInt64>
  ) async -> String? {
    let deadline = ContinuousClock.now + .seconds(2)
    let existing = Set(baseline.windows.map(\.id))
    repeat {
      if let snapshot = await mac.snapshot() {
        let batch = snapshot.windows.filter { $0.app == pid && !existing.contains($0.id) }
        if batch.contains(where: { $0.report == .ordinary || $0.report == .other }) {
          var failure: String?
          for window in batch where window.report == .ordinary {
            guard override ?? (window.spaces.count == 1 && defaults.contains(window.spaces[0]))
            else { continue }
            // Pressing a background menu item can activate the app and
            // switch Spaces. The normal arrangement guard rechecks focus.
            if !window.isOnScreen {
              failure = "Window → Fill requires a visible launch window"
            } else if await mac.arrange(.fill, in: pid, window: window.id) != .pressed {
              failure = "Window → Fill was unavailable without changing focus"
            }
          }
          return failure
        }
      }
      do { try await Task.sleep(for: .milliseconds(80)) } catch { break }
    } while ContinuousClock.now < deadline
    return "no standard launch window was available for Fill"
  }
}
