import Foundation
import MacOS
import Testing

@testable import AtelierKit

@Suite struct AppPlacementTests {
  private let mac = FakeMac()
  private let placement: AppPlacement
  private let rules: [AppPlacement.Rule] = [("Terminal", "Development"), ("Notes", "Reading")]

  init() {
    placement = AppPlacement(mac: mac)
    mac.change {
      $0.installed = ["Terminal", "Notes"].map { name in
        AppReference(
          url: URL(filePath: "/Applications/\(name).app"), bundleID: "com.apple.\(name)", name: name
        )
      }
    }
  }

  private func uuids(_ name: String) -> [String] {
    switch name {
    case "Development": ["dev"]
    case "Reading": [""]
    default: []
    }
  }

  private var submitted: [[String: String]] { mac.state.withLock(\.submittedBindings) }

  @Test func checksAreReadOnlyAndApplyRebuildsTheSessionFromCurrentChoices() {
    mac.change { $0.dockAppBindings = ["other": "AllSpaces"] }
    #expect(placement.check(rules, uuids: uuids).isEmpty)
    #expect(placement.apply([], uuids: uuids).isEmpty)
    #expect(submitted.isEmpty)
    #expect(placement.apply(rules, uuids: uuids).isEmpty)
    #expect(
      submitted == [["other": "AllSpaces", "com.apple.terminal": "dev", "com.apple.notes": ""]])

    mac.change { $0.dockAppBindings = ["new": ""] }
    #expect(placement.check([], uuids: uuids).isEmpty)
    #expect(placement.apply([rules[0]]) { _ in ["replaced"] }.isEmpty)
    #expect(submitted.last == ["new": "", "com.apple.terminal": "replaced"])
    #expect(placement.apply([], uuids: uuids).isEmpty)
    #expect(placement.apply([], uuids: uuids).isEmpty)
    #expect(submitted.count == 3)
    #expect(submitted.last == ["new": ""])
    #expect(mac.requests.isEmpty)
    #expect(mac.state.withLock(\.launches).isEmpty)
  }

  @Test(arguments: ["AllSpaces", "unknown", ""])
  func dockWinsPerAppAndCheckingAgreesWithApplying(_ choice: String) throws {
    mac.change { $0.dockAppBindings = ["com.apple.Terminal": choice, "other": "keep"] }
    let problems = placement.check(rules, uuids: uuids)
    #expect(submitted.isEmpty)
    #expect(problems.count == 1)
    let conflict = try #require(problems.first)
    #expect(conflict.location.contains("Terminal"))
    #expect(conflict.message.contains("Options → Assign To → None"))
    #expect(conflict.message.contains("Development"))
    #expect(placement.apply(rules, uuids: uuids) == problems)
    #expect(submitted == [["com.apple.Terminal": choice, "other": "keep", "com.apple.notes": ""]])
    #expect(mac.dockAppBindings() == ["com.apple.Terminal": choice, "other": "keep"])
  }

  @Test func unchangedRulesAreReappliedAfterDockUpdatesAndNewConflictsWin() {
    #expect(placement.apply(rules, uuids: uuids).isEmpty)
    #expect(placement.apply(rules, uuids: uuids).isEmpty)
    #expect(submitted.count == 2)
    mac.change { $0.dockAppBindings = ["com.apple.terminal": "AllSpaces"] }
    #expect(placement.apply(rules, uuids: uuids).count == 1)
    #expect(submitted.last == ["com.apple.terminal": "AllSpaces", "com.apple.notes": ""])
    mac.change { $0.dockAppBindings = [:] }
    #expect(placement.apply(rules, uuids: uuids).isEmpty)
    #expect(submitted.last == submitted.first)
  }

  @Test func matchingDockChoicesNeedNoSessionSupport() {
    mac.change {
      $0.dockAppBindings = ["com.apple.terminal": "dev", "com.apple.notes": ""]
      $0.supportsAppPlacement = false
    }
    #expect(placement.apply(rules, uuids: uuids).isEmpty)
    #expect(submitted.isEmpty)
  }

  @Test(arguments: [[], ["a", "b"]])
  func missingOrAmbiguousDesktopWithdrawsOnlyThatRule(_ matches: [String]) throws {
    #expect(placement.apply(rules, uuids: uuids).isEmpty)
    let problems = placement.apply(rules) { $0 == "Development" ? matches : uuids($0) }
    #expect(problems.count == 1)
    let problem = try #require(problems.first)
    #expect(problem.text.contains("Terminal"))
    #expect(problem.message.contains("Development"))
    #expect(submitted.last == ["com.apple.notes": ""])
    #expect(placement.apply([rules[0]]) { _ in [] }.count == 1)
    #expect(submitted.last == [:])
  }

  @Test func unresolvedAppsAndDuplicateBundleIDsNeverWinByRuleOrder() {
    mac.change {
      $0.installed.append(
        AppReference(
          url: URL(filePath: "/Applications/Alias.app"), bundleID: "com.apple.terminal",
          name: "Alias"))
    }
    let problems = placement.apply(
      rules + [("Absent", "Reading"), ("Alias", "Reading")], uuids: uuids)
    #expect(problems.count == 3)
    #expect(submitted == [["com.apple.notes": ""]])
  }

  @Test func aConcurrentDockChangePreventsSubmissionAndReloadRespectsIt() {
    let problems = placement.apply(rules) { name in
      mac.change { $0.dockAppBindings = ["com.apple.terminal": "other"] }
      return uuids(name)
    }
    #expect(problems.count == 2)
    #expect(submitted.isEmpty)
    #expect(placement.apply(rules, uuids: uuids).count == 1)
    #expect(submitted == [["com.apple.terminal": "other", "com.apple.notes": ""]])
  }

  @Test func unreadableDockOrMissingSymbolNeverReplacesTheMapAndCleanupCanRetry() {
    mac.change { $0.supportsAppPlacement = false }
    #expect(placement.check(rules, uuids: uuids).count == 2)
    #expect(placement.apply(rules, uuids: uuids).count == 2)
    #expect(submitted.isEmpty)
    mac.change { $0.supportsAppPlacement = true }
    #expect(placement.apply(rules, uuids: uuids).isEmpty)
    mac.change { $0.dockAppBindings = nil }
    #expect(placement.check(rules, uuids: uuids).count == 2)
    #expect(placement.apply([], uuids: uuids).count == 2)
    #expect(submitted.count == 1)
    mac.change { $0.dockAppBindings = ["saved": ""] }
    #expect(placement.apply([], uuids: uuids).isEmpty)
    #expect(submitted.last == ["saved": ""])
  }
}
