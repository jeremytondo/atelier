import Client
import Foundation
import Testing

@testable import MacOS

@Suite struct AccessibilityTests {
  private let constants = [
    "kAXTrustedCheckOptionTargetBundleIdentifier": "target",
    "kAXTrustedCheckTargetAllApplications": "all",
  ]

  @Test(arguments: [false, true])
  func fullAccessAlwaysTargetsAllAppsAndOnlyPromptsOnRequest(prompt: Bool) {
    for fullAccess in [false, true] {
      let granted = Accessibility.check(
        .protectionOverride, prompt: prompt, constant: { constants[$0] },
        trusted: {
          let options = $0 as NSDictionary
          #expect(options["target"] as? String == "all")
          #expect(options["AXTrustedCheckOptionPrompt"] as? Bool == (prompt ? true : nil))
          // The untargeted check would have returned true for one app.
          return options["target"] == nil || fullAccess
        })
      #expect(granted == fullAccess)
    }
  }

  @Test func missingConstantsNeverProduceAnUntargetedGrant() {
    for missing in constants.keys {
      let granted = Accessibility.check(
        .protectionOverride, prompt: false,
        constant: { $0 == missing ? nil : constants[$0] },
        trusted: { _ in
          Issue.record("Attempted an untargeted check")
          return true
        })
      #expect(!granted)
    }
  }

  @Test func legacyGrantNeedsNoNewConstants() {
    let granted = Accessibility.check(
      .accessibility, prompt: false, constant: { _ in nil },
      trusted: { ($0 as NSDictionary).count == 0 })
    #expect(granted)
  }

  @Test func runtimeCanResolveTheInstalledSystemsOptions() {
    let granted = Accessibility.check(
      .current, prompt: false,
      trusted: { options in
        if #available(macOS 27.3, *) { return (options as NSDictionary).count == 1 }
        return (options as NSDictionary).count == 0
      })
    #expect(granted)
  }
}
