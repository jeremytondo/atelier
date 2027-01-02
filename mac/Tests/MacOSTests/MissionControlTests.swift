import Testing

@testable import MacOS

@Suite struct MissionControlTests {
  private final class Session {
    var shown = false
    var toggles = 0
    var presses = 0
    var available = true
    var display = DisplaySpaces(
      id: "main", currentSpace: 2,
      spaces: [Space(id: 1, isDesktop: true, uuid: ""), Space(id: 2, isDesktop: true, uuid: "two")])

    func create(_ count: Int, pressing: @escaping () -> Bool) -> DesktopCreation {
      MissionControl(
        displays: { [self] in [display] }, visible: { [self] in shown },
        toggle: { [self] in
          toggles += 1
          shown.toggle()
          return true
        },
        addButton: { [self] in
          guard available, shown else { return nil }
          return { [self] in
            presses += 1
            return pressing()
          }
        }, timeout: .zero
      ).create(count, expecting: display)
    }

    func add() {
      let id = UInt64(display.spaces.count + 1)
      display = DisplaySpaces(
        id: display.id, currentSpace: display.currentSpace,
        spaces: display.spaces + [Space(id: id, isDesktop: true, uuid: "new-\(id)")])
    }
  }

  @Test func visitsOnceForTheWholeBatch() {
    let session = Session()
    let result = session.create(3) {
      session.add()
      return true
    }
    #expect(result.status == .sent)
    #expect(result.added.map(\.id) == [3, 4, 5])
    #expect(session.toggles == 2)
    #expect(!session.shown)
    #expect(session.display.currentSpace == 2)
  }

  @Test func noButtonClosesTheVisitAndRetainsEarlierResults() {
    let session = Session()
    let result = session.create(3) {
      session.add()
      session.available = false
      return true
    }
    #expect(result.status != .sent)
    #expect(result.added.map(\.id) == [3])
    #expect(session.presses == 1)
    #expect(!session.shown)
  }

  @Test func anUnconfirmedOrAmbiguousAdditionIsNeverRetriedOrNamed() {
    for additions in [0, 2] {
      let session = Session()
      let result = session.create(3) {
        for _ in 0..<additions { session.add() }
        return true
      }
      #expect(result.status != .sent)
      #expect(result.added.isEmpty)
      #expect(session.presses == 1)
      #expect(!session.shown)
    }
  }

  @Test func leavesTheUsersOwnMissionControlAlone() {
    let session = Session()
    session.shown = true
    #expect(session.create(1) { true }.status != .sent)
    #expect(session.toggles == 0)
    #expect(session.presses == 0)
  }
}
