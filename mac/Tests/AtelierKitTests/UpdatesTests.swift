import Client
import Foundation
import MacOS
import ServerLink
import Synchronization
import Testing

@testable import AtelierKit

/// Finishing an update installed under the running app, as mise's is: it
/// notices the build on disk, and restarts as it once no command and no
/// server op is running, never cutting one short, and never once Atelier
/// is quitting.
@Suite struct UpdatesTests {
  private let core = "v0.4.1"
  private let team = "ABCDE12345"
  private let running = BundleBuild(version: "0.4.0", build: "130")
  private let installed = BundleBuild(version: "0.4.1", build: "131")

  /// What the test changes as it goes: the server's ops, whether a command
  /// runs, and the time.
  private final class World: Sendable {
    struct State {
      /// Nil when the server cannot be asked.
      var ops: [String]? = []
      var commandRunning = false
      var now = Date(timeIntervalSince1970: 1_000_000)
    }
    let state = Mutex(State())
    func change(_ body: (inout State) -> Void) { state.withLock { body(&$0) } }
    func pass(_ seconds: TimeInterval) { state.withLock { $0.now += seconds } }
  }

  /// An installed app of `running`, with `running` on disk until a test
  /// installs another.
  private func setUp(
    core: String? = nil, team: String? = nil, installedApp: Bool = true,
    interval: Duration = Updates.interval
  ) -> (FakeMac, World, Updates, Notices) {
    let mac = FakeMac()
    mac.change {
      $0.isInstalled = installedApp
      $0.buildOnDisk = running
    }
    let world = World()
    let notices = Notices()
    let updates = Updates(
      mac: mac, running: running, core: core ?? self.core, team: team ?? self.team,
      ops: ServerOps { world.state.withLock(\.ops) },
      isCommandRunning: { world.state.withLock(\.commandRunning) }, notices: notices,
      now: { world.state.withLock(\.now) }, interval: interval)
    return (mac, world, updates, notices)
  }

  private func count(_ mac: FakeMac, _ request: String) -> Int {
    mac.requests.filter { $0 == request }.count
  }

  private func restarts(_ mac: FakeMac) -> Int { count(mac, "restart as app on disk") }

  /// Takes the next notice, after posting a marker: the marker comes first
  /// when nothing else was posted.
  private func nextNotice(_ notices: Notices, _ stream: AsyncStream<Notice>) async -> String? {
    notices.post("(none)")
    var iterator = stream.makeAsyncIterator()
    return await iterator.next()?.text
  }

  @Test func theSameBuildOnDiskIsNothingToDo() async {
    // As after Homebrew quit and reopened the app itself.
    let (mac, _, updates, _) = setUp()
    await updates.check()
    updates.glance()
    #expect(updates.status == nil)
    #expect(mac.requests.isEmpty)
  }

  @Test func aNewBuildOnDiskIsSeenWithinAMinuteWithoutARestart() async throws {
    #expect(Updates.interval <= .seconds(60))
    let (mac, _, updates, _) = setUp(interval: .milliseconds(10))
    updates.start()
    defer { updates.stop() }
    try await Task.sleep(for: .milliseconds(50))
    #expect(updates.status == nil)
    // Only the version changes: another build.
    mac.change { $0.buildOnDisk = BundleBuild(version: "0.4.1", build: "130") }
    for _ in 0..<200 where restarts(mac) == 0 { try await Task.sleep(for: .milliseconds(10)) }
    #expect(restarts(mac) == 1)
    #expect(updates.status?.phase == .restarting)
    #expect(updates.status?.installed == "0.4.1 (130)")
    // Only the build changes: another build too.
    let (other, _, byBuild, _) = setUp()
    other.change { $0.buildOnDisk = BundleBuild(version: "0.4.0", build: "131") }
    await byBuild.check()
    #expect(byBuild.status?.phase == .restarting)
  }

  @Test func aDoctorRunJustAfterAnUpdateSeesItStartingWithoutWaitingForALook() async throws {
    let (mac, world, updates, _) = setUp()
    world.change { $0.commandRunning = true }
    mac.change { $0.buildOnDisk = installed }
    updates.glance()
    // Read at once, from the Info.plist alone.
    #expect(updates.status?.phase == .starting)
    #expect(updates.status?.isInProgress == true)
    // And the full look follows by itself.
    for _ in 0..<200 where updates.status?.phase == .starting {
      try await Task.sleep(for: .milliseconds(5))
    }
    #expect(updates.status?.phase == .waitingForCommand)
  }

  @Test func itNeverRestartsWhileACommandRuns() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.commandRunning = true }
    await updates.check()
    #expect(updates.status?.phase == .waitingForCommand)
    #expect(updates.status?.isInProgress == true)
    #expect(restarts(mac) == 0)
    // Restart Now waits for the command all the same.
    await updates.restartNow()
    #expect(restarts(mac) == 0)
    world.change { $0.commandRunning = false }
    await updates.check()
    #expect(restarts(mac) == 1)
    #expect(updates.status?.phase == .restarting)
  }

  @Test func itWaitsForTheServersOpsThenRestarts() async {
    let (mac, world, updates, notices) = setUp()
    let posted = notices.changes()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.ops = ["op_1 (os.update)"] }
    await updates.check()
    #expect(updates.status?.phase == .waitingForOps(["op_1 (os.update)"]))
    #expect(updates.status?.summary.contains("op_1 (os.update)") == true)
    #expect(updates.status?.canRestartNow == true)
    world.pass(60)
    await updates.check()
    #expect(restarts(mac) == 0)
    world.change { $0.ops = [] }
    await updates.check()
    #expect(restarts(mac) == 1)
    #expect(updates.status?.canRestartNow == false)
    #expect(await nextNotice(notices, posted) == "(none)")
  }

  @Test func pastItsLimitItLeavesANoticeOnceAndWaitsOnRatherThanCutAnOpShort() async {
    let (mac, world, updates, notices) = setUp()
    let posted = notices.changes()
    mac.change { $0.buildOnDisk = installed }
    // A command first: the ops' clock starts only when their wait does.
    world.change { $0.commandRunning = true }
    await updates.check()
    world.pass(OpWait.limit - 60)
    world.change {
      $0.commandRunning = false
      $0.ops = ["op_1 (os.update)"]
    }
    await updates.check()
    #expect(updates.status?.isOverdue == false)
    world.pass(OpWait.limit + 1)
    await updates.check()
    await updates.check()
    #expect(updates.status?.isOverdue == true)
    #expect(updates.status?.isInProgress == false)
    #expect(restarts(mac) == 0)
    let notice = await nextNotice(notices, posted)
    #expect(notice?.contains("still waits for the Atelier server's ops: op_1 (os.update)") == true)
    // Once only.
    #expect(await nextNotice(notices, posted) == "(none)")
    // It still finishes by itself once they are done.
    world.change { $0.ops = [] }
    await updates.check()
    #expect(restarts(mac) == 1)
  }

  @Test func restartNowLeavesTheServersOpsToTheNewApp() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.ops = ["op_1 (os.update)"] }
    await updates.check()
    #expect(restarts(mac) == 0)
    await updates.restartNow()
    #expect(restarts(mac) == 1)
  }

  @Test func restartNowIsNotLostWhenAnotherBuildIsInstalledMeanwhile() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    world.change {
      $0.commandRunning = true
      $0.ops = ["op_1 (os.update)"]
    }
    await updates.restartNow()
    mac.change { $0.buildOnDisk = BundleBuild(version: "0.4.2", build: "132") }
    world.change { $0.commandRunning = false }
    await updates.check()
    #expect(restarts(mac) == 1)
    #expect(updates.status?.installed == "0.4.2 (132)")
  }

  @Test func aServerThatCannotBeAskedHoldsNothingUp() async {
    // The app's restart does not touch the server; the new app's reload
    // waits until it can tell no op is running.
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.ops = nil }
    await updates.check()
    #expect(restarts(mac) == 1)
  }

  @Test func aBuildThatIsNotSignedByAteliersTeamIsNeverRun() async {
    let (mac, _, updates, _) = setUp()
    mac.change {
      $0.buildOnDisk = installed
      $0.signingProblemOnDisk = "its signature does not check out"
    }
    await updates.check()
    #expect(updates.status?.phase == .refused("its signature does not check out"))
    #expect(updates.status?.isInProgress == false)
    #expect(updates.status?.canRestartNow == false)
    await updates.restartNow()
    #expect(restarts(mac) == 0)
    // As once a copy still being written is complete.
    mac.change { $0.signingProblemOnDisk = nil }
    await updates.check()
    #expect(restarts(mac) == 1)
  }

  @Test func theSignatureIsCheckedAgainJustBeforeEveryRestart() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    await updates.check()
    #expect(restarts(mac) == 1)
    // Written again, unsigned, after the first try.
    mac.change { $0.signingProblemOnDisk = "its signature does not check out" }
    world.pass(Updates.grace + 1)
    await updates.check()
    #expect(restarts(mac) == 1)
    #expect(updates.status?.phase == .refused("its signature does not check out"))
    #expect(count(mac, "check signing on disk") == 2)
  }

  @Test func triesBackOffAreCappedAndBecomeStalledForDoctor() async {
    let (mac, world, updates, notices) = setUp()
    let posted = notices.changes()
    mac.change { $0.buildOnDisk = installed }
    await updates.check()
    #expect(restarts(mac) == 1)
    // Within the first grace nothing is tried again; each grace doubles.
    var elapsed: TimeInterval = 0
    for attempt in 1..<Updates.tries {
      let grace = Updates.grace * pow(2, Double(attempt - 1))
      world.pass(grace - 1)
      await updates.check()
      #expect(restarts(mac) == attempt)
      world.pass(1)
      elapsed += grace
      await updates.check()
      #expect(restarts(mac) == attempt + 1)
    }
    #expect(elapsed >= OpWait.limit)
    // As often as it tries by itself: overdue, so doctor calls it stalled.
    world.pass(Updates.grace * pow(2, Double(Updates.tries)))
    await updates.check()
    #expect(restarts(mac) == Updates.tries)
    #expect(updates.status?.phase == .restarting)
    #expect(updates.status?.isOverdue == true)
    #expect(updates.status?.isInProgress == false)
    #expect(updates.status?.summary.contains("Choose Restart Now") == true)
    #expect(await nextNotice(notices, posted) != "(none)")
    // Restart Now still tries.
    await updates.restartNow()
    #expect(restarts(mac) == Updates.tries + 1)
  }

  @Test func aRestartThatEndsWithTheAppStillRunningIsAFailure() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    await updates.check()
    #expect(updates.status?.phase == .restarting)
    mac.restartEnds(1)
    #expect(updates.status?.phase == .failed("atelier-mac restart exited with status 1"))
    #expect(updates.status?.isInProgress == true)
    // Tried again after its grace.
    world.pass(Updates.grace)
    await updates.check()
    #expect(restarts(mac) == 2)
    // One that could not start at all fails the same way.
    mac.change { $0.restartRefusal = "atelier-mac is not there to run" }
    world.pass(2 * Updates.grace)
    await updates.check()
    #expect(updates.status?.phase == .failed("atelier-mac is not there to run"))
  }

  @Test func onceAtelierIsQuittingNothingIsStarted() async throws {
    let (mac, world, updates, _) = setUp(interval: .milliseconds(10))
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.commandRunning = true }
    updates.start()
    try await Task.sleep(for: .milliseconds(30))
    #expect(updates.status?.phase == .waitingForCommand)
    updates.stop()
    world.change { $0.commandRunning = false }
    try await Task.sleep(for: .milliseconds(50))
    await updates.check()
    await updates.restartNow()
    #expect(restarts(mac) == 0)
  }

  @Test func aCopyHalfwayDoneChangesNothingAndOneUndoneEndsTheWait() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.ops = ["op_1 (os.update)"] }
    await updates.check()
    mac.change { $0.buildOnDisk = nil }
    await updates.check()
    #expect(updates.status?.phase == .waitingForOps(["op_1 (os.update)"]))
    mac.change { $0.buildOnDisk = running }
    await updates.check()
    #expect(updates.status == nil)
    #expect(restarts(mac) == 0)
  }

  @Test func aDevelopmentBuildOrOneNotInstalledNeverRestartsByItself() async {
    // No server, no team to check against, or not in Applications.
    for (core, team, isInstalled) in [("", team, true), (core, "", true), (core, team, false)] {
      let (mac, _, updates, _) = setUp(core: core, team: team, installedApp: isInstalled)
      mac.change { $0.buildOnDisk = installed }
      #expect(!updates.isEnabled)
      await updates.check()
      await updates.restartNow()
      updates.glance()
      await updates.watch()
      #expect(updates.status == nil)
      #expect(mac.requests.isEmpty)
    }
  }

  @Test func aRealCommandInProgressHoldsTheRestartUpAndQuittingStopsIt() async throws {
    // The Atelier's own one-command-at-a-time, with a Space switch that
    // never takes, so the command runs for half a second.
    let mac = FakeMac.oneDisplay(current: 1)
    mac.change {
      $0.ignoresSwitches = true
      $0.isInstalled = true
      $0.buildOnDisk = installed
    }
    var patience = Patience.short
    patience.transition = .milliseconds(500)
    let atelier = Atelier(
      mac: mac, patience: patience, core: core, team: team, serverOps: ServerOps { [] })
    let command = Task { try? await atelier.perform(.spacesSelect(2)) }
    try await Task.sleep(for: .milliseconds(100))
    await atelier.updates.check()
    #expect(atelier.updates.status?.phase == .waitingForCommand)
    #expect(restarts(mac) == 0)
    _ = await command.value
    // The quit's own preparation stops it for good.
    await atelier.prepareToQuit()
    await atelier.updates.check()
    #expect(restarts(mac) == 0)
  }

  @Test func theReportCarriesTheUpdateInProgress() async throws {
    let mac = FakeMac()
    mac.change {
      $0.isInstalled = true
      $0.buildOnDisk = installed
    }
    let atelier = Atelier(
      mac: mac, patience: .short, core: core, team: team,
      serverOps: ServerOps { ["op_1 (os.update)"] })
    await atelier.updates.check()
    let reply = await atelier.reply(to: Request(name: "doctor"))
    let report = try JSONDecoder().decode(AppReport.self, from: Data(reply.output.utf8))
    #expect(report.update?.version == "0.4.1")
    #expect(report.update?.build == "131")
    #expect(report.update?.inProgress == true)
    #expect(report.update?.summary.contains("op_1 (os.update)") == true)
    // None from an app with nothing to finish.
    let idle = try JSONDecoder().decode(
      AppReport.self,
      from: Data(await Atelier(FakeMac()).reply(to: Request(name: "doctor")).output.utf8))
    #expect(idle.update == nil)
  }

  @Test func theServersOpsAreReadFromOpListLeavingOutLogFollowers() throws {
    let result = try JSONValue(
      parsing: Data(
        """
        {"ops": [
          {"op_id": "op_1", "kind": "os.update", "state": "running"},
          {"op_id": "op_2", "kind": "service.logs", "state": "running"},
          {"op_id": "op_3", "kind": "service.restart", "state": "succeeded"}
        ]}
        """.utf8))
    #expect(ServerOps.running(in: result) == ["op_1 (os.update)"])
    #expect(ServerOps.running(in: ["ops": []]) == [])
    #expect(ServerOps.running(in: ["nothing": true]) == nil)
  }

  @Test func aServerThatDoesNotAnswerIsNotWaitedOnPastItsTimeout() async {
    let started = ContinuousClock.now
    let hung: [String]? = await ServerOps.within(.milliseconds(50)) {
      try? await Task.sleep(for: .seconds(30))
      return ["op_1 (os.update)"]
    }
    #expect(hung == nil)
    #expect(ContinuousClock.now - started < .seconds(5))
    let prompt: [String]? = await ServerOps.within(.seconds(5)) { [] }
    #expect(prompt == [])
    #expect(ServerOps.timeout == .seconds(10))
  }

  @Test func buildsCompareByVersionThenBuild() {
    #expect(BundleBuild(version: "0.4.0", build: "200").isOlder(than: installed))
    #expect(BundleBuild(version: "0.4.1", build: "130").isOlder(than: installed))
    #expect(!BundleBuild(version: "0.10.0", build: "1").isOlder(than: installed))
    #expect(!installed.isOlder(than: installed))
  }
}
