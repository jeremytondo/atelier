import Foundation
import Testing

@testable import MacOS

/// What Dock makes of `mru-spaces`, as CFPreferences reads it.
@Suite struct SpaceRearrangingTests {
  /// A read that finds `value`, valid as a boolean or not.
  private func read(_ value: Bool, valid: Bool) -> (inout DarwinBoolean) -> Bool {
    { found in
      found = DarwinBoolean(valid)
      return value
    }
  }

  @Test func aValidValueSaysWhetherItIsOn() {
    #expect(SpaceRearranging.isOn(reading: read(true, valid: true)))
    #expect(!SpaceRearranging.isOn(reading: read(false, valid: true)))
  }

  /// Absent, or no boolean, as `defaults write com.apple.dock mru-spaces on` leaves it.
  @Test func anythingElseLeavesItOn() {
    #expect(SpaceRearranging.isOn(reading: read(false, valid: false)))
  }
}
