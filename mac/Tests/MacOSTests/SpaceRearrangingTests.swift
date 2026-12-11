import Foundation
import Testing

@testable import MacOS

/// What Dock makes of `mru-spaces`, as stored in its preferences.
@Suite struct SpaceRearrangingTests {
  @Test func nothingStoredMeansOn() {
    #expect(SpaceRearranging.isOn(stored: nil))
  }

  @Test(arguments: [true, false])
  func aStoredValueSaysWhetherItIsOn(on: Bool) {
    #expect(SpaceRearranging.isOn(stored: on) == on)
    #expect(SpaceRearranging.isOn(stored: NSNumber(value: on)) == on)
    // As CFPreferences hands it over.
    let flag: CFBoolean = on ? kCFBooleanTrue : kCFBooleanFalse
    #expect(SpaceRearranging.isOn(stored: flag) == on)
    #expect(SpaceRearranging.isOn(stored: on ? "YES" : "NO") == on)
  }

  @Test func aValueDockCannotReadLeavesItOn() {
    #expect(SpaceRearranging.isOn(stored: ["not", "a", "flag"]))
  }
}
