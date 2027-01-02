import AppKit
import ApplicationServices

package struct DesktopCreation: Sendable {
  package let added: [Space]
  package let status: SpaceDispatch

  package init(_ added: [Space], _ status: SpaceDispatch) {
    self.added = added
    self.status = status
  }
}

/// A single Mission Control visit. Confirm each press before trying another.
/// All AX reads and waits run on a background thread.
struct MissionControl {
  let displays: () -> [DisplaySpaces]
  let visible: () -> Bool?
  let toggle: () -> Bool
  let addButton: () -> (() -> Bool)?
  var timeout: Duration = .seconds(2)

  func create(_ count: Int, expecting initial: DisplaySpaces) -> DesktopCreation {
    guard displays() == [initial] else { return DesktopCreation([], .changed) }
    guard visible() == false else {
      return DesktopCreation([], .refused("Close Mission Control and check Accessibility access."))
    }
    guard toggle() else {
      return DesktopCreation([], .unavailable("Could not open Mission Control."))
    }
    var added: [Space] = []
    var expected = initial
    var status = SpaceDispatch.sent
    for _ in 0..<count {
      guard let press = wait(for: addButton) else {
        status = .unavailable("Mission Control has no Add Desktop button. Check the Desktop limit.")
        break
      }
      guard displays() == [expected] else {
        status = .changed
        break
      }
      guard press() else {
        status = .uncertain("Mission Control did not acknowledge Add Desktop.")
        break
      }
      guard
        let after = wait(for: { () -> [DisplaySpaces]? in
          let current = displays()
          return current.isEmpty || current == [expected] ? nil : current
        }), after.count == 1, let display = after.first, display.id == initial.id,
        display.currentSpace == initial.currentSpace,
        display.spaces.dropLast().elementsEqual(expected.spaces),
        let space = display.spaces.last, space.isDesktop, let uuid = space.uuid, !uuid.isEmpty,
        !expected.spaces.contains(where: { $0.id == space.id || $0.uuid == uuid })
      else {
        status = .uncertain("Could not identify one new Desktop. Check Mission Control.")
        break
      }
      added.append(space)
      expected = display
    }
    // Never toggle it back open if the user already dismissed it.
    if visible() == true { _ = toggle() }
    guard wait(for: { visible() == false ? true : nil }) != nil,
      displays() == [expected]
    else {
      return DesktopCreation(added, .uncertain("Check Mission Control and the current Desktop."))
    }
    return DesktopCreation(added, status)
  }

  private func wait<T>(for read: () -> T?) -> T? {
    let end = ContinuousClock.now + timeout
    repeat {
      if let value = read() { return value }
      if ContinuousClock.now >= end { return nil }
      Thread.sleep(forTimeInterval: 0.03)
    } while true
  }

  static func create(
    _ count: Int, expecting display: DisplaySpaces, displays: @escaping () -> [DisplaySpaces]
  )
    -> DesktopCreation
  {
    let bundle: String
    if #available(macOS 27, *) {
      bundle = "com.apple.WindowManager"
    } else {
      bundle = "com.apple.dock"
    }
    guard let app = NSRunningApplication.runningApplications(withBundleIdentifier: bundle).first
    else { return DesktopCreation([], .unavailable("Could not find Mission Control.")) }
    let root = AXUIElementCreateApplication(app.processIdentifier)

    func groups() -> [AXUIElement]? {
      guard let children = root.attribute(kAXChildrenAttribute) as? [AXUIElement] else {
        return nil
      }
      // The Dock wraps the displays in "mc". WindowManager exposes them directly.
      let container = children.first { $0.attribute(kAXIdentifierAttribute) as? String == "mc" }
      let elements = container?.attribute(kAXChildrenAttribute) as? [AXUIElement] ?? children
      return elements.filter { $0.attribute(kAXIdentifierAttribute) as? String == "mc.display" }
    }

    func button() -> (() -> Bool)? {
      guard let groups = groups(), groups.count == 1, var element = groups.first else { return nil }
      for identifier in ["mc.spaces", "mc.spaces.add"] {
        guard let children = element.attribute(kAXChildrenAttribute) as? [AXUIElement],
          let child = children.first(where: {
            $0.attribute(kAXIdentifierAttribute) as? String == identifier
          })
        else { return nil }
        element = child
      }
      return { AXUIElementPerformAction(element, kAXPressAction as CFString) == .success }
    }

    return MissionControl(
      displays: displays, visible: { groups().map { !$0.isEmpty } },
      toggle: {
        let process = Process()
        // Launch Services toggles Mission Control. Running the bundle's
        // executable directly can exit successfully without opening it.
        process.executableURL = URL(filePath: "/usr/bin/open")
        process.arguments = ["/System/Applications/Mission Control.app"]
        do {
          try process.run()
          return true
        } catch { return false }
      }, addButton: button
    ).create(count, expecting: display)
  }
}
