import AppKit
import AtelierKit
import Testing

@testable import UI

/// The menu's configuration section: problems only to read, reloading, and
/// copying the file's path without making the file.
@MainActor
@Suite struct ConfigItemsTests {
  private let reload = NSMenuItem(title: "Reload Configuration", action: nil, keyEquivalent: "")
  private let file = FileManager.default.homeDirectoryForCurrentUser.appending(
    path: ".config/atelier-test-\(UUID().uuidString.prefix(8))/config-next.toml")

  private func lines(_ items: [NSMenuItem]) -> [String] {
    items.map { item in
      [item.title, item.subtitle].compactMap { $0 }.joined(separator: " | ")
    }
  }

  @Test func withNoProblemsThereIsReloadAndCopyConfigurationPath() {
    let items = ConfigItems.items([], file: file, reload: reload)
    let shown = "~/.config/\(file.deletingLastPathComponent().lastPathComponent)/config-next.toml"
    #expect(lines(items) == ["Reload Configuration", "Copy Configuration Path | \(shown)"])
    #expect(items[0] === reload)
    let copy = items[1]
    #expect(copy.isEnabled)
    #expect(copy.representedObject as? String == file.path)
    #expect(copy.target === Clipboard.MenuTarget.shared)
    #expect(copy.action == #selector(Clipboard.MenuTarget.copyRepresentedString))
  }

  @Test func problemsAreOnlyToRead() {
    let problem = Problem(location: "keymap.global \"bad\"", message: "is not a key")
    let items = ConfigItems.items([problem], file: file, reload: reload)
    #expect(items[0].isSectionHeader)
    #expect(items[0].title == "Configuration Problems")
    let row = items[1]
    #expect(row.title == "keymap.global \"bad\"")
    #expect(row.subtitle == "is not a key")
    #expect(row.toolTip == problem.text)
    #expect(row.isEnabled == false)
    #expect(row.action == nil)
    #expect(row.representedObject == nil)
    #expect(items.count == 4)
    #expect(items[2].title == "Reload Configuration")
    #expect(items[3].title == "Copy Configuration Path")
  }

  @Test func withoutAFileThereIsNothingToCopy() {
    #expect(lines(ConfigItems.items([], file: nil, reload: reload)) == ["Reload Configuration"])
  }

  @Test func copyingPutsTheFullPathOnThePasteboardAndMakesNoFile() {
    // A pasteboard of its own, so the test leaves the person's clipboard alone.
    let pasteboard = NSPasteboard.withUniqueName()
    defer { pasteboard.releaseGlobally() }
    Clipboard.copy(file.path, to: pasteboard)
    #expect(pasteboard.string(forType: .string) == file.path)
    #expect(!FileManager.default.fileExists(atPath: file.path))
    #expect(!FileManager.default.fileExists(atPath: file.deletingLastPathComponent().path))
  }
}
