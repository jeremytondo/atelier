import AppKit
import AtelierKit

/// Atelier's menu-bar item and its menu: an update waiting to be finished,
/// what is wrong, if anything, with the means to put it right, reloading or
/// opening the configuration, the fleet's peers as the Atelier server follows
/// them, the way to the setup window, and the builds of the app and server.
/// The icon says when there is something to read.
@MainActor
public final class MenuBar: NSObject, NSMenuDelegate {
  private let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
  private let menu = NSMenu()
  private let atelier: Atelier
  private let showSetup: @MainActor () -> Void
  private var config: ConfigModel!
  /// Between `menuWillOpen` and `menuDidClose`.
  private var isOpen = false
  /// The one Fleet item, changed in place, so its submenus stay open as the
  /// fleet changes.
  private let fleetItem = NSMenuItem(title: "Fleet", action: nil, keyEquivalent: "")

  public init(atelier: Atelier, showSetup: @escaping @MainActor () -> Void) {
    self.atelier = atelier
    self.showSetup = showSetup
    super.init()
    config = ConfigModel(atelier: atelier) { [unowned self] in render() }
    menu.delegate = self
    item.menu = menu
    // Made before the first render, so no change after it is missed.
    let changes = atelier.fleet.changes()
    render()
    // The fleet changes only by the server's events, so an open menu
    // follows them as they come, its Fleet submenus too; a closed one
    // renders on opening.
    Task { [weak self] in
      for await _ in changes {
        guard let self else { break }
        if isOpen { FleetItems.refresh(fleetItem, atelier.fleet.current) }
      }
    }
  }

  /// macOS does not say when the permission is granted, so each opening asks.
  public func menuNeedsUpdate(_ menu: NSMenu) {
    render()
  }

  public func menuWillOpen(_ menu: NSMenu) {
    isOpen = true
  }

  public func menuDidClose(_ menu: NSMenu) {
    isOpen = false
  }

  private func render() {
    let missing = !atelier.permissions.hasAccessibility
    let troubled = missing || !config.problems.isEmpty
    item.button?.image = NSImage(
      systemSymbolName: troubled ? "exclamationmark.triangle" : "macwindow.on.rectangle",
      accessibilityDescription: missing
        ? "Atelier needs Accessibility permission"
        : troubled ? "Atelier has configuration problems" : "Atelier")
    var items: [NSMenuItem] = missing ? accessibilityItems + [.separator()] : []
    // The app's own restart first: the new app reloads the server.
    if let update = atelier.updates.status {
      items += UpdateItems.items(update, target: self, restart: #selector(restartNow))
      items.append(.separator())
    } else if let reload = atelier.serverAgent.pendingReload {
      items += UpdateItems.items(reload)
      items.append(.separator())
    }
    items += configItems
    items.append(.separator())
    FleetItems.refresh(fleetItem, atelier.fleet.current)
    items.append(fleetItem)
    items += [
      .separator(), setupItem, .separator(),
    ]
    items += UpdateItems.versions(
      app: "Atelier \(Atelier.build)", server: atelier.serverAgent.versionText)
    items += [
      .separator(),
      NSMenuItem(
        title: "Quit Atelier", action: #selector(NSApplication.terminate), keyEquivalent: "q"),
    ]
    // The Fleet item is in the menu already, and an item can be in one only.
    menu.removeAllItems()
    menu.items = items
  }

  private var accessibilityItems: [NSMenuItem] {
    let open = NSMenuItem(
      title: "Open Accessibility Settings…", action: #selector(requestAccessibility),
      keyEquivalent: "")
    open.target = self
    open.subtitle = "Atelier reads other apps' windows through Accessibility."
    return [.sectionHeader(title: "Accessibility Permission Needed"), open]
  }

  private var setupItem: NSMenuItem {
    let item = NSMenuItem(title: "Setup…", action: #selector(openSetup), keyEquivalent: "")
    item.target = self
    return item
  }

  private var configItems: [NSMenuItem] {
    // Choosing a problem opens the file it is in.
    let problems = config.problems.map { problem in
      let row = item(problem.location, .configOpen)
      row.subtitle = problem.message
      row.toolTip = problem.text
      return row
    }
    return (problems.isEmpty ? [] : [.sectionHeader(title: "Configuration Problems")] + problems)
      + [item(.configReload), item(.configOpen)]
  }

  private func item(_ command: Command) -> NSMenuItem {
    item(command.label, command)
  }

  private func item(_ title: String, _ command: Command) -> NSMenuItem {
    let item = NSMenuItem(title: title, action: #selector(run), keyEquivalent: "")
    item.target = self
    item.representedObject = command
    return item
  }

  /// The menu has closed by now, so a failure is a notice.
  @objc private func run(_ sender: NSMenuItem) {
    guard let command = sender.representedObject as? Command else { return }
    Task { await atelier.attempt(command) }
  }

  @objc private func restartNow() {
    let updates = atelier.updates
    Task.detached { await updates.restartNow() }
  }

  @objc private func openSetup() {
    showSetup()
  }

  @objc private func requestAccessibility() {
    atelier.permissions.requestAccessibility()
  }
}
