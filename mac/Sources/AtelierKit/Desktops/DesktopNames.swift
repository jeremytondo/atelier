import Foundation
import MacOS

/// UUIDs survive a reboot even when numeric IDs change. The original Desktop has an explicit empty
/// UUID, usable only when it identifies exactly one Desktop across the Mac.
struct DesktopNames {
  private let file: URL?
  private var names: [String: String]?
  private static let unreadable = AtelierError.failed(
    "Could not read desktop-names.json. Repair or move it before naming Desktops.")

  init(folder: URL?) {
    file = folder?.appending(path: "desktop-names.json")
    guard let file else {
      names = [:]
      return
    }
    do {
      names = try JSONDecoder().decode([String: String].self, from: Data(contentsOf: file))
    } catch CocoaError.fileReadNoSuchFile {
      names = [:]
    } catch {
      names = nil
    }
  }

  static func valid(_ name: String) -> Bool {
    !name.isEmpty && name == name.trimmingCharacters(in: .whitespacesAndNewlines)
      && name.rangeOfCharacter(from: .controlCharacters.union(.newlines)) == nil
  }

  func lookup(_ name: String, in displays: [DisplaySpaces]) throws(AtelierError) -> Space? {
    guard Self.valid(name) else { throw .refused("Give a nonempty, single-line Desktop name.") }
    guard let names else { throw Self.unreadable }
    guard !displays.isEmpty else { throw .unavailable }
    let desktops = displays.flatMap(\.desktops)
    let matches = desktops.filter { space in
      space.uuid.flatMap { names[$0] } == name
    }
    guard matches.count <= 1 else {
      throw .refused(
        "Several Desktops match “\(name)”. Give them distinct names with mac.desktop.name.")
    }
    if matches.isEmpty, names.values.contains(name), desktops.contains(where: { $0.uuid == nil }) {
      throw .failed("macOS did not report enough Desktop identities to locate “\(name)”.")
    }
    return matches.first
  }

  func label(for space: Space, in displays: [DisplaySpaces]) -> String? {
    guard let uuid = space.uuid, let name = names?[uuid],
      (try? lookup(name, in: displays)) == space
    else { return nil }
    return name
  }

  mutating func assign(_ name: String, to target: Space, in displays: [DisplaySpaces])
    throws(AtelierError) -> Outcome
  {
    guard var updated = names else { throw Self.unreadable }
    guard let uuid = target.uuid,
      displays.flatMap(\.desktops).filter({ $0.uuid == uuid }) == [target]
    else {
      throw .refused("macOS did not identify this Desktop uniquely. Choose another Desktop.")
    }
    if let existing = try lookup(name, in: displays) {
      guard existing == target else {
        throw .refused(
          "Another Desktop is named “\(name)”. Rename it first or choose a different name.")
      }
      return .unchanged
    }
    // A deleted Desktop can leave a stale name. Retire only the name being reused.
    updated = updated.filter { $0.value != name }
    updated[uuid] = name
    if let file {
      do {
        try FileManager.default.createDirectory(
          at: file.deletingLastPathComponent(), withIntermediateDirectories: true)
        try JSONEncoder().encode(updated).write(to: file, options: .atomic)
      } catch {
        throw .failed("Could not save Desktop names to \(file.path).")
      }
    }
    names = updated
    return .changed
  }
}

extension Workspace {
  func spaceList(_ display: DisplaySpaces, in displays: [DisplaySpaces]) -> SpaceList {
    var names = mac.spaceNames()
    for space in display.desktops {
      names[space.id] = desktopNames.label(for: space, in: displays)
    }
    return SpaceList(display, names: names)
  }

  /// Look up the current Space at the point of placement. Never creates one.
  func namedDesktop(_ name: String) throws(AtelierError) -> Space? {
    try desktopNames.lookup(name, in: mac.spaces())
  }

  func nameDesktop(_ number: Int, name: String) async throws(AtelierError) -> Outcome {
    try await run { observation async throws(AtelierError) in
      let desktops = observation.display.desktops
      guard number > 0, desktops.indices.contains(number - 1) else {
        throw .refused("The display has no Desktop \(number). Check mac.space.list.")
      }
      let displays = observation.snapshot.displays
      guard mac.spaces() == displays else {
        throw .targetChanged("The Spaces changed. Check mac.space.list before naming a Desktop.")
      }
      let outcome = try desktopNames.assign(name, to: desktops[number - 1], in: displays)
      if outcome == .changed { announce(.spaces) }
      return outcome
    }
  }

  func createDesktop(_ name: String) async throws(AtelierError) -> Outcome {
    try await run { _ async throws(AtelierError) in
      if try namedDesktop(name) != nil { return .unchanged }
      guard let result = await ensureDesktops([name])[name] else { throw .unavailable }
      _ = try result.get()
      return .changed
    }
  }

  /// Called inside the setup or create command gate. Keep the confirmed
  /// prefix of a partial batch so independent apps can still be opened.
  func ensureDesktops(_ names: [String]) async -> [String: Result<Space, AtelierError>] {
    let displays = mac.spaces()
    var results: [String: Result<Space, AtelierError>] = [:]
    var missing: [String] = []
    let counts = names.reduce(into: [String: Int]()) { $0[$1, default: 0] += 1 }
    for name in names {
      do throws(AtelierError) {
        guard counts[name] == 1 else {
          throw .refused("“\(name)” is listed more than once. Give each Desktop a distinct name.")
        }
        if let space = try desktopNames.lookup(name, in: displays) {
          results[name] = .success(space)
        } else {
          missing.append(name)
        }
      } catch {
        results[name] = .failure(error)
      }
    }
    guard !missing.isEmpty else { return results }
    guard displays.count == 1, let display = displays.first, mac.hasFullAccess else {
      let error: AtelierError =
        !mac.hasFullAccess
        ? .accessibilityRequired
        : .unsupported(
          "Atelier can create Desktops only with one display. Name an existing Desktop instead.")
      for name in missing { results[name] = .failure(error) }
      return results
    }
    let batch = await mac.createDesktops(missing.count, expecting: display)
    let after = mac.spaces()
    let issue: AtelierError?
    do throws(AtelierError) {
      try check(
        batch.status, changed: "The Spaces changed while adding Desktops. Check Mission Control.")
      issue = nil
    } catch {
      issue = error
    }
    for (index, name) in missing.enumerated() {
      guard batch.added.indices.contains(index) else {
        results[name] = .failure(
          issue ?? .uncertain("Could not confirm a new Desktop for “\(name)”."))
        continue
      }
      let space = batch.added[index]
      do throws(AtelierError) {
        _ = try desktopNames.assign(name, to: space, in: after)
        announce(.spaces)
        // An error after every addition means Mission Control did not
        // confirm dismissal or the original Desktop. Keep the names anyway.
        if batch.added.count == missing.count, let issue {
          results[name] = .failure(issue)
        } else {
          results[name] = .success(space)
        }
      } catch {
        results[name] = .failure(
          .uncertain(
            "A Desktop was added for “\(name)”. \(error.message) Check mac.space.list before trying again."
          ))
      }
    }
    return results
  }
}

extension Workspace {
  func namedSpaces() -> [String: [Space]] {
    let displays = mac.spaces()
    var live: [String: [Space]] = [:]
    for space in displays.flatMap(\.desktops) {
      if let label = desktopNames.label(for: space, in: displays) {
        live[label, default: []].append(space)
      }
    }
    return live
  }
}
