import AppKit
import AtelierKit
import Client
import Testing

@testable import UI

/// The menu's word on an update installed under the running app, and on
/// the builds of the app and the server.
@MainActor
@Suite struct UpdateItemsTests {
  private final class Target: NSObject {
    @objc func restart() {}
  }

  private let installed = BundleBuild(version: "0.4.1", build: "131")
  /// Held, as the menu bar holds itself: a menu item's target is weak.
  private let target = Target()

  private func lines(_ items: [NSMenuItem]) -> [String] {
    items.map { item in
      [item.title, item.subtitle].compactMap { $0 }.joined(separator: " | ")
    }
  }

  private func items(_ phase: UpdateStatus.Phase, overdue: Bool = false) -> [NSMenuItem] {
    UpdateItems.items(
      UpdateStatus(installed: installed, phase: phase, isOverdue: overdue), target: target,
      restart: #selector(Target.restart))
  }

  @Test func anUpdateWaitingForJobsOffersRestartNow() {
    let items = items(.waitingForJobs(["job_1 (os.update)"]))
    #expect(
      lines(items) == [
        "Update Installed",
        "Atelier 0.4.1 (131) | Atelier restarts as 0.4.1 (131) once the Atelier server's jobs are done: job_1 (os.update).",
        "Restart Now",
      ])
    #expect(items[1].isEnabled == false)
    #expect(items[2].action == #selector(Target.restart))
    #expect(items[2].target === target)
  }

  @Test func onePastItsLimitStillOffersRestartNowAndSaysItLeavesTheJobs() {
    let items = items(.waitingForJobs(["job_1 (os.update)"]), overdue: true)
    #expect(items.last?.title == "Restart Now")
    #expect(items[1].subtitle?.contains("Restart Now leaves them running") == true)
  }

  @Test func aRestartUnderWayOrARefusedBuildOffersNothingToChoose() {
    #expect(
      lines(items(.restarting)) == [
        "Update Installed", "Atelier 0.4.1 (131) | Atelier is restarting as 0.4.1 (131).",
      ])
    #expect(
      lines(items(.refused("its signature does not check out"))) == [
        "Update Installed",
        "Atelier 0.4.1 (131) | Atelier 0.4.1 (131) is installed, and Atelier does not restart as it: its signature does not check out.",
      ])
    #expect(items(.waitingForCommand).last?.title == "Restart Now")
  }

  @Test func aRestartThatNeverCameOffersRestartNowAsItsSummarySays() {
    let items = items(.restarting, overdue: true)
    #expect(items[1].subtitle?.contains("Choose Restart Now") == true)
    #expect(items.last?.title == "Restart Now")
    #expect(items.last?.action == #selector(Target.restart))
  }

  @Test func aServerReloadThatWaitsNamesItsJobsAndSaysWhenItIsOverdue() {
    let waiting = UpdateItems.items(
      PendingReload(jobs: ["job_1 (os.update)"], isOverdue: false, core: "v0.4.1"))
    #expect(
      lines(waiting) == [
        "Update Installed",
        "Server v0.4.1 | The Atelier server is reloaded as v0.4.1 once its jobs are done: job_1 (os.update).",
      ])
    // Nothing to choose: the reload never cuts a job short.
    #expect(waiting.allSatisfy { !$0.isEnabled || $0.isSectionHeader })
    let overdue = UpdateItems.items(PendingReload(jobs: nil, isOverdue: true, core: "v0.4.1"))
    #expect(overdue[1].title == "Server v0.4.1, overdue")
    #expect(
      overdue[1].subtitle
        == "The Atelier server has waited over 15 minutes to be reloaded as v0.4.1, and is reloaded once it can tell that no job is running. It waits on rather than cut one short."
    )
  }

  @Test func theBuildsAreThereToReadOnly() {
    let items = UpdateItems.versions(
      app: "Atelier 0.4.0 (130)", server: "Server v0.4.0 running, v0.4.1 included")
    #expect(lines(items) == ["Atelier 0.4.0 (130)", "Server v0.4.0 running, v0.4.1 included"])
    #expect(items.allSatisfy { !$0.isEnabled })
  }
}
