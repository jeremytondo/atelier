import Foundation
import MacOS
import Testing

@testable import AtelierKit

@Suite struct DesktopNamesTests {
  private let folder = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)

  @Test func namingRefreshesTheOptionListWithoutChangingShortcuts() async throws {
    let mac = FakeMac.oneDisplay(notDesktops: [2])
    mac.change { $0.spaceNames = [2: "Safari"] }
    let atelier = Atelier(mac)
    let before = try await atelier.spaces.list()
    var changes = await atelier.spaces.changes().makeAsyncIterator()
    _ = try await atelier.desktops.workspace.nameDesktop(2, name: "Mail")
    await changes.next()
    let after = try await atelier.spaces.list()
    #expect(after.spaces.map(\.id) == before.spaces.map(\.id))
    #expect(after.spaces.map(\.name) == ["Desktop 1", "Safari", "Mail"])
    _ = try await atelier.spaces.select(position: 2)
    #expect(mac.currentSpace == 2)
  }

  @Test func savedNamesFollowUUIDsAcrossReorderAndRenumbering() async throws {
    defer { try? FileManager.default.removeItem(at: folder) }
    let mac = FakeMac.oneDisplay(spaces: 1...4, notDesktops: [2], current: 3)
    mac.change { $0.spaceNames = [2: "Mail & Notes"] }
    let atelier = Atelier(mac, stateFolder: folder)
    let workspace = atelier.desktops.workspace
    #expect(try await workspace.nameDesktop(1, name: "Home") == .changed)
    #expect(try await workspace.nameDesktop(2, name: "Work") == .changed)
    #expect(try await workspace.nameDesktop(2, name: "Work") == .unchanged)
    #expect(mac.requests.isEmpty)
    _ = try await atelier.spaces.move(from: 3, to: 1)
    let list = try await atelier.spaces.list()
    #expect(list.spaces.map(\.name) == ["Work", "Home", "Mail & Notes", "Desktop 3"])
    #expect(list.spaces.map(\.desktopNumber) == [1, 2, nil, 3])
    #expect(list.spaces.first?.isCurrent == true)
    let next = FakeMac(displays: [
      DisplaySpaces(
        id: "new", currentSpace: 1,
        spaces: [
          Space(id: 1, isDesktop: true, uuid: "space-3"),
          Space(id: 3, isDesktop: true, uuid: ""),
        ])
    ])
    let restarted = Atelier(next, stateFolder: folder)
    #expect(try await restarted.spaces.list().spaces.map(\.name) == ["Work", "Home"])
    #expect(try await restarted.desktops.workspace.namedDesktop("Home")?.id == 3)
    #expect(try await restarted.desktops.workspace.createDesktop("Work") == .unchanged)
    #expect(next.requests.isEmpty)
  }

  @Test func batchOnlyCreatesMissingNamesAndKeepsConfirmedDesktops() async throws {
    let mac = FakeMac.oneDisplay(current: 2)
    let workspace = Atelier(mac).desktops.workspace
    _ = try await workspace.nameDesktop(1, name: "Home")
    mac.change { $0.creationLimit = 2 }
    let batch = await workspace.ensureDesktops(["Work", "Home", "Mail", "Extra", "Dup", "Dup"])
    #expect(try batch["Home"]?.get().id == 1)
    #expect(try batch["Work"]?.get().id == 4)
    #expect(try batch["Mail"]?.get().id == 5)
    #expect(batch["Extra"] == .failure(.failed("Desktop limit")))
    guard case .failure(.refused) = batch["Dup"] else {
      Issue.record("Expected a repeated name to be refused")
      return
    }
    #expect(mac.requests == ["create 3"])
    #expect(mac.currentSpace == 2)
    _ = await workspace.ensureDesktops(["Mail", "Work"])
    #expect(mac.requests == ["create 3"])
    mac.change { $0.replaceSpaces { $0.filter { $0.id != 4 } } }
    #expect(try await workspace.namedDesktop("Work") == nil)
    #expect(try await workspace.createDesktop("Work") == .changed)
    #expect(try await workspace.namedDesktop("Work")?.id == 6)
  }

  @Test func missingAndAmbiguousIdentitiesAreNeverGuessed() async throws {
    let mac = FakeMac.oneDisplay()
    let atelier = Atelier(mac)
    let workspace = atelier.desktops.workspace
    _ = try await workspace.nameDesktop(1, name: "Home")
    mac.change { state in
      state.replaceSpaces {
        $0 + [Space(id: 4, isDesktop: true, uuid: ""), Space(id: 5, isDesktop: true)]
      }
    }
    await #expect(throws: AtelierError.self) { try await workspace.createDesktop("Home") }
    await #expect(throws: AtelierError.self) { try await workspace.nameDesktop(4, name: "Other") }
    await #expect(throws: AtelierError.self) { try await workspace.nameDesktop(5, name: "Other") }
    #expect(try await atelier.spaces.list().spaces.first?.name == "Desktop 1")
    #expect(mac.requests.isEmpty)
  }

  @Test func unreadableNamesDoNotCauseExtraDesktops() async throws {
    try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
    defer { try? FileManager.default.removeItem(at: folder) }
    let url = folder.appending(path: "desktop-names.json")
    try Data("broken".utf8).write(to: url)
    let mac = FakeMac.oneDisplay()
    let workspace = Atelier(mac, stateFolder: folder).desktops.workspace
    await #expect(throws: AtelierError.self) { try await workspace.createDesktop("Work") }
    await #expect(throws: AtelierError.self) { try await workspace.nameDesktop(1, name: "Work") }
    #expect(try Data(contentsOf: url) == Data("broken".utf8))
    #expect(mac.requests.isEmpty)
  }

  @Test func aChangedOrderRefusesToNameTheWrongDesktop() async throws {
    let mac = FakeMac.oneDisplay()
    let workspace = Atelier(mac).desktops.workspace
    mac.change { $0.afterSnapshot = { state in state.replaceSpaces { $0.reversed() } } }
    await #expect(throws: AtelierError.self) { try await workspace.nameDesktop(1, name: "Work") }
    #expect(try await workspace.namedDesktop("Work") == nil)
  }

  @Test func creationRequiresOneDisplayAndFullAccess() async throws {
    let mac = FakeMac.oneDisplay()
    mac.change { $0.hasFullAccess = false }
    let workspace = Atelier(mac).desktops.workspace
    await #expect(throws: AtelierError.accessibilityRequired) {
      try await workspace.createDesktop("Work")
    }
    #expect(mac.requests.isEmpty)
    let multiple = FakeMac()
    let other = Atelier(multiple).desktops.workspace
    await #expect(throws: AtelierError.self) { try await other.createDesktop("Work") }
    #expect(multiple.requests.isEmpty)
  }
}
