import Client
import Foundation
import MacOS
import ServerLink
import Synchronization
import Testing

@testable import AtelierKit

/// Finishing an update installed under the running app, as mise's is: it
/// notices the build on disk, and restarts as it once no command and no
/// server op is running, never cutting one short.
@Suite struct UpdatesTests {
  private let core = "v0.4.1"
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

  /// An installed app of `running`, with `installed` on disk.
  private func setUp(core: String? = nil, installedApp: Bool = true) -> (
    FakeMac, World, Updates, Notices
  ) {
    let mac = FakeMac()
    mac.change {
      $0.isInstalled = installedApp
      $0.buildOnDisk = running
    }
    let world = World()
    let notices = Notices()
    let updates = Updates(
      mac: mac, running: running, core: core ?? self.core,
      ops: ServerOps { world.state.withLock(\.ops) },
      isCommandRunning: { world.state.withLock(\.commandRunning) }, notices: notices,
      now: { world.state.withLock(\.now) })
    return (mac, world, updates, notices)
  }

  private func restarts(_ mac: FakeMac) -> Int {
    mac.requests.filter { $0 == "restart as app on disk" }.count
  }

  @Test func theSameBuildOnDiskIsNothingToDo() async {
    // As after Homebrew quit and reopened the app itself.
    let (mac, _, updates, _) = setUp()
    await updates.check()
    #expect(updates.status == nil)
    #expect(mac.requests.isEmpty)
  }

  @Test func aNewBuildOnDiskIsSeenWithinAMinuteWithoutARestart() async throws {
    #expect(Updates.Timing().interval <= .seconds(60))
    let (mac, _, _, _) = setUp()
    var timing = Updates.Timing()
    timing.interval = .milliseconds(10)
    let updates = Updates(
      mac: mac, running: running, core: core, ops: ServerOps { [] },
      isCommandRunning: { false }, notices: Notices(), timing: timing)
    let watching = Task { await updates.watch() }
    defer { watching.cancel() }
    try await Task.sleep(for: .milliseconds(50))
    #expect(updates.status == nil)
    // Only the version changes, then only the build: each is another build.
    mac.change { $0.buildOnDisk = BundleBuild(version: "0.4.1", build: "130") }
    for _ in 0..<200 where restarts(mac) == 0 { try await Task.sleep(for: .milliseconds(10)) }
    #expect(restarts(mac) == 1)
    #expect(updates.status?.phase == .restarting)
    #expect(updates.status?.installed == "0.4.1 (130)")

    let (other, _, byBuild, _) = setUp()
    other.change { $0.buildOnDisk = BundleBuild(version: "0.4.0", build: "131") }
    await byBuild.check()
    #expect(byBuild.status?.phase == .restarting)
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
    // No notice for a wait within the limit.
    var iterator = posted.makeAsyncIterator()
    notices.post("end")
    #expect(await iterator.next()?.text == "end")
  }

  @Test func pastItsLimitItLeavesANoticeAndWaitsOnRatherThanCutAnOpShort() async {
    let (mac, world, updates, notices) = setUp()
    let posted = notices.changes()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.ops = ["op_1 (os.update)"] }
    await updates.check()
    world.pass(Updates.Timing().limit + 1)
    await updates.check()
    await updates.check()
    #expect(updates.status?.isOverdue == true)
    #expect(updates.status?.isInProgress == false)
    #expect(restarts(mac) == 0)
    var iterator = posted.makeAsyncIterator()
    let notice = await iterator.next()?.text
    #expect(notice?.contains("still waits for the Atelier server's ops: op_1 (os.update)") == true)
    // Once only.
    notices.post("end")
    #expect(await iterator.next()?.text == "end")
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

  @Test func aServerThatCannotBeAskedHoldsNothingUp() async {
    // The app's restart does not touch the server; the new app's reload
    // waits for ops it can see.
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

  @Test func aRestartIsGivenTimeAndTriedAgainWhenTheAppStays() async {
    let (mac, world, updates, _) = setUp()
    mac.change {
      $0.buildOnDisk = installed
      $0.restartRefusal = "atelier-mac is not there to run"
    }
    await updates.check()
    #expect(updates.status?.phase == .failed("atelier-mac is not there to run"))
    mac.change { $0.restartRefusal = nil }
    await updates.check()
    #expect(restarts(mac) == 2)
    world.pass(10)
    await updates.check()
    #expect(restarts(mac) == 2)
    // Still running a minute later: asked to quit while busy, say.
    world.pass(Updates.Timing().grace)
    await updates.check()
    #expect(restarts(mac) == 3)
    // The signature is checked once for a build.
    #expect(mac.requests.filter { $0 == "check signing on disk" }.count == 1)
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
    for (core, isInstalled) in [("", true), (core, false)] {
      let (mac, _, updates, _) = setUp(core: core, installedApp: isInstalled)
      mac.change { $0.buildOnDisk = installed }
      #expect(!updates.isEnabled)
      await updates.check()
      await updates.restartNow()
      await updates.watch()
      #expect(updates.status == nil)
      #expect(mac.requests.isEmpty)
    }
  }

  @Test func aRealCommandInProgressHoldsTheRestartUp() async throws {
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
    let atelier = Atelier(mac: mac, patience: patience, core: core, serverOps: ServerOps { [] })
    let command = Task { try? await atelier.perform(.spacesSelect(2)) }
    try await Task.sleep(for: .milliseconds(100))
    await atelier.updates.check()
    #expect(atelier.updates.status?.phase == .waitingForCommand)
    #expect(restarts(mac) == 0)
    _ = await command.value
    await atelier.updates.check()
    #expect(restarts(mac) == 1)
  }

  @Test func theReportCarriesTheUpdateInProgress() async throws {
    let mac = FakeMac()
    mac.change {
      $0.isInstalled = true
      $0.buildOnDisk = installed
    }
    let atelier = Atelier(
      mac: mac, patience: .short, core: core, serverOps: ServerOps { ["op_1 (os.update)"] })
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
}
