import Foundation
import TOMLDecoder

struct NavigationSettings: Equatable, Sendable {
  struct Desktop: Equatable, Sendable {
    let name: String
    let fill: Bool
  }

  struct App: Equatable, Sendable {
    let name: String
    let desktop: String?
    let fill: Bool?
  }

  var desktops: [Desktop] = []
  var apps: [App] = []
  var launches: [String] = []
  var invalidApps: Set<String> = []
  var invalidDesktops: Set<String> = []

  mutating func read(_ root: TOMLTable, key: String, problems: inout [Problem]) {
    func report(_ at: String, _ message: String) {
      problems.append(Problem(location: at, message: message))
    }
    func clean(_ value: String?) -> String? {
      guard let name = value?.trimmingCharacters(in: .whitespacesAndNewlines),
        DesktopNames.valid(name)
      else { return nil }
      return name
    }

    if key == "setup" {
      guard let table = try? root.table(forKey: key) else {
        return report(key, "must be a table with an optional apps list")
      }
      for field in table.keys where field != "apps" { report("setup.\(field)", "unknown setting") }
      guard table.keys.contains("apps") else { return }
      guard let list = try? table.array(forKey: "apps") else {
        return report("setup.apps", "must be an array of app names")
      }
      for index in 0..<list.count {
        guard let name = clean(try? list.string(atIndex: index)) else {
          report("setup.apps[\(index)]", "expected a nonempty app name")
          continue
        }
        if !launches.contains(name) { launches.append(name) }
      }
      return
    }

    guard let list = try? root.array(forKey: key) else {
      return report(key, "use one [[\(key)]] table per entry")
    }
    var seen = Set<String>()
    for index in 0..<list.count {
      guard let table = try? list.table(atIndex: index),
        let name = clean(try? table.string(forKey: "name"))
      else {
        report("\(key)[\(index)]", "expected a table with a nonempty name")
        continue
      }
      let location = "\(key) \(name)"
      let isApp = key == "apps"
      let identity = isApp ? name.lowercased() : name
      let before = problems.count
      if !seen.insert(identity).inserted { report(location, "remove the duplicate name") }
      for field in table.keys
      where field != "name" && field != "fill" && !(isApp && field == "desktop") {
        report("\(location).\(field)", "unknown setting")
      }
      let fill = try? table.bool(forKey: "fill")
      if table.keys.contains("fill"), fill == nil { report(location, "fill must be true or false") }
      let desktop = clean(try? table.string(forKey: "desktop"))
      if isApp, table.keys.contains("desktop"), desktop == nil {
        report(location, "desktop must be a nonempty Desktop name")
      }
      if isApp {
        if problems.count > before { invalidApps.insert(identity) }
        apps.append(App(name: name, desktop: desktop, fill: fill))
      } else {
        if problems.count > before { invalidDesktops.insert(identity) }
        desktops.append(Desktop(name: name, fill: fill ?? false))
      }
    }
    apps.removeAll { invalidApps.contains($0.name.lowercased()) }
    desktops.removeAll { invalidDesktops.contains($0.name) }
  }
}
