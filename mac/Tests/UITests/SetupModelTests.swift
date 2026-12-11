import AtelierKit
import Testing

@testable import UI

/// What the setup page says of the order of Spaces.
@MainActor
@Suite struct SetupModelTests {
  @Test func theSpaceOrderRowShowsOnlyWhileMacOSRearrangesSpaces() {
    let model = SetupModel()
    #expect(model.spaceOrderText == nil)
    model.spaceOrder = SpaceOrderStatus(rearrangesByUse: false)
    #expect(model.spaceOrderText == nil)
    let rearranging = SpaceOrderStatus(rearrangesByUse: true)
    model.spaceOrder = rearranging
    #expect(model.spaceOrderText == "\(rearranging.summary) \(rearranging.advice ?? "")")
    #expect(model.spaceOrderText?.contains("Desktop & Dock") == true)
  }
}
