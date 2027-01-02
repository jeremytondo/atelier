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
      let names = settings.desktops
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
      if let target = rules.first?.desktop {
        guard !invalidDesktops.contains(target), live[target]?.count == 1 else {
          result.problems.append(
            skip(
              "Desktop \(target) is missing or ambiguous. Give it a unique name and rerun setup."))
          continue
        }
      }
      guard await mac.launch(app, activating: false) != nil else {
        result.problems.append(skip("macOS could not open the app"))
        continue
      }
      result.changed = true
    }
  }
}
