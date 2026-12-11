import Client
import Foundation
import MacOS
import Testing

@testable import AtelierKit

/// macOS's rearranging of Spaces by most recent use, which Atelier requires
/// off: what is said of it, where, and that Setup opens for it at launch.
@Suite struct SpaceOrderTests {
  private func report(_ atelier: Atelier) async throws -> AppReport {
    let reply = await atelier.reply(to: Request(name: "doctor"))
    #expect(reply.ok)
    return try JSONDecoder().decode(AppReport.self, from: Data(reply.output.utf8))
  }

  @Test func rearrangingNeedsAttentionAndSaysHowToTurnItOff() {
    let mac = FakeMac()
    mac.change { $0.rearrangesSpaces = true }
    let status = SpaceOrder(mac: mac).status()
    #expect(status.rearrangesByUse)
    #expect(status.needsAttention)
    #expect(
      status.advice
        == "Turn off \"Automatically rearrange Spaces based on most recent use\" under Desktop & Dock in System Settings."
    )
  }

  @Test func spacesKeptInOrderNeedNothing() {
    let status = SpaceOrder(mac: FakeMac()).status()
    #expect(!status.rearrangesByUse)
    #expect(!status.needsAttention)
    #expect(status.advice == nil)
    #expect(status.summary == "macOS keeps your Spaces in the order you put them.")
  }

  @Test func eachLookReadsMacOSAgain() {
    let mac = FakeMac()
    let order = SpaceOrder(mac: mac)
    #expect(!order.status().needsAttention)
    mac.change { $0.rearrangesSpaces = true }
    #expect(order.status().needsAttention)
    mac.change { $0.rearrangesSpaces = false }
    #expect(!order.status().needsAttention)
  }

  @Test func settingsOpenAtDesktopAndDock() {
    let mac = FakeMac()
    SpaceOrder(mac: mac).openSettings()
    #expect(mac.requests == ["open desktop and dock settings"])
  }

  @Test func theAppReportsItForDoctor() async throws {
    let mac = FakeMac()
    let atelier = Atelier(mac)
    let kept = try await report(atelier).spaceOrder
    #expect(kept?.rearrangesByUse == false)
    #expect(kept?.advice == nil)
    mac.change { $0.rearrangesSpaces = true }
    let rearranged = try await report(atelier).spaceOrder
    #expect(rearranged?.rearrangesByUse == true)
    #expect(rearranged?.summary == atelier.spaceOrder.status().summary)
    #expect(rearranged?.advice == atelier.spaceOrder.status().advice)
  }

  /// As a missing permission does, and an item the user took out of Login
  /// Items does not.
  @Test func setupOpensAtLaunchWhileSpacesAreRearranged() {
    let mac = FakeMac()
    let atelier = Atelier(mac)
    #expect(!atelier.needsSetupAtLaunch)
    mac.change { $0.rearrangesSpaces = true }
    #expect(atelier.needsSetupAtLaunch)
    mac.change {
      $0.rearrangesSpaces = false
      $0.hasAccessibility = false
    }
    #expect(atelier.needsSetupAtLaunch)
  }
}
