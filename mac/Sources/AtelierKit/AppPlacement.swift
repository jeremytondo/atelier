import MacOS
import Synchronization

/// One instance per login-session provider. Only apply can submit a map.
/// Always rebuild from current Dock choices, even on a reload with no edits:
/// the Dock can replace our temporary assignments at any time.
final class AppPlacement: Sendable {
  typealias Rule = (app: String, desktop: String)
  private let mac: any Mac
  private let managed = Mutex<[String]>([])

  init(mac: any Mac) {
    self.mac = mac
  }

  /// All matching ordinary Desktop UUIDs, including "" for the first Desktop.
  func check(_ rules: [Rule], uuids: (String) -> [String]) -> [Problem] {
    var previous: [String] = []
    return evaluate(rules, uuids: uuids, applying: false, previous: &previous)
  }

  func apply(_ rules: [Rule], uuids: (String) -> [String]) -> [Problem] {
    managed.withLock { previous in
      evaluate(rules, uuids: uuids, applying: true, previous: &previous)
    }
  }

  private func evaluate(
    _ rules: [Rule], uuids: (String) -> [String], applying: Bool, previous: inout [String]
  ) -> [Problem] {
    guard !rules.isEmpty || !previous.isEmpty else { return [] }
    let saved = mac.dockAppBindings()
    var bindings = saved ?? [:]
    var problems: [Problem] = []
    func report(_ name: String, _ message: String) {
      problems.append(Problem(location: "apps \"\(name)\".desktop", message: message))
    }

    let ids = rules.map { NavigationSettings.resolve($0.app, mac: mac)?.bundleID?.lowercased() }
    let byID = Dictionary(grouping: ids.compactMap { $0 }, by: { $0 })
    var requested: [String] = []
    for (rule, id) in zip(rules, ids) {
      guard let id, !id.isEmpty else {
        report(
          rule.app, "Could not find a bundle identifier. Check the installed app name and reload.")
        continue
      }
      guard byID[id]?.count == 1 else {
        report(rule.app, "More than one entry names \(id). Keep one Desktop assignment and reload.")
        continue
      }
      let matches = uuids(rule.desktop)
      guard matches.count == 1, let target = matches.first else {
        let reason = matches.isEmpty ? "No Desktop is" : "More than one Desktop is"
        report(
          rule.app, "\(reason) named \"\(rule.desktop)\". Give one Desktop that name and reload.")
        continue
      }
      // Never overwrite a saved value, including an unknown one. An empty
      // string is a real assignment and differs from a missing key.
      let choices = saved?.filter { $0.key.lowercased() == id } ?? [:]
      if !choices.isEmpty {
        if choices.count != 1 || choices.first?.value != target {
          let whereTo = choices.first?.value == "AllSpaces" ? "All Desktops" : "another assignment"
          report(
            rule.app,
            "The Dock has \(whereTo) for \(rule.app). To use \"\(rule.desktop)\", choose Options → Assign To → None in its Dock menu and reload."
          )
        }
        continue
      }
      bindings[id] = target
      requested.append(rule.app)
    }

    // Avoid touching any session without temporary assignments of our own.
    // When the last one goes away, submit just the saved Dock choices once.
    guard !requested.isEmpty || !previous.isEmpty else { return problems }
    let failure: String
    if let saved, mac.supportsAppPlacement {
      guard applying else { return problems }
      if mac.submitAppBindings(bindings, expecting: saved) {
        previous = requested
        return problems
      }
      failure = "Dock assignments changed. Check the Dock and reload."
    } else if saved == nil {
      failure = "Could not read Dock assignments. Check the Dock and reload."
    } else {
      failure = "This macOS lacks session placement. Use the app’s Dock menu to choose a Desktop."
    }
    for name in requested { report(name, failure) }
    for name in previous where !requested.contains(name) {
      report(name, "The previous assignment may still apply. \(failure)")
    }
    return problems
  }
}
