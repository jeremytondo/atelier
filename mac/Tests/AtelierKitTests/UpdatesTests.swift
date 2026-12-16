import Client
import Foundation
import MacOS
import ServerLink
import Synchronization
import Testing

@testable import AtelierKit

/// Finishing an update installed under the running app, as mise's is: it
/// notices the build on disk, and restarts as it once no command and no
/// server job is running, never cutting one short, and never once Atelier
/// is quitting.
@Suite struct UpdatesTests {
  private let core = "v0.4.1"
  private let team = "ABCDE12345"
  private let running = BundleBuild(version: "0.4.0", build: "130")
  private let installed = BundleBuild(version: "0.4.1", build: "131")

  /// What the test changes as it goes: the server's jobs, whether a command
  /// runs, and the time.
  private final class World: Sendable {
    struct State {
      /// Nil when the server is there and cannot say.
      var jobs: [String]? = []
      /// False when no link to the server is up.
      var connected = true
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
      jobs: ServerJobs {
        world.state.withLock { world in
          world.connected ? world.jobs.map { .running($0) } ?? .unknown : .notConnected
        }
      },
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

  @Test func aDoctorRunJustAfterAnUpdateSeesItStartingAndStartsNothing() async throws {
    let (mac, _, updates, _) = setUp(interval: .seconds(3600))
    mac.change { $0.buildOnDisk = installed }
    // Not watching: doctor is told nothing it could not see for itself.
    updates.glance()
    #expect(updates.status == nil)
    // Watching, with its first look taken before the update came.
    mac.change { $0.buildOnDisk = running }
    let reads = mac.buildOnDiskReads
    updates.start()
    defer { updates.stop() }
    // However long a busy Mac keeps the watcher from starting.
    #expect(await eventually { mac.buildOnDiskReads > reads })
    mac.change { $0.buildOnDisk = installed }
    updates.glance()
    #expect(updates.status?.phase == .starting)
    #expect(updates.status?.isInProgress == true)
    // Read from the Info.plist alone: nothing checked, nothing run.
    try await Task.sleep(for: .milliseconds(20))
    #expect(updates.status?.phase == .starting)
    #expect(mac.requests.isEmpty)
    // The update put back: nothing to say.
    mac.change { $0.buildOnDisk = running }
    updates.glance()
    #expect(updates.status == nil)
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

  @Test func itWaitsForTheServersJobsThenRestarts() async {
    let (mac, world, updates, notices) = setUp()
    let posted = notices.changes()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.jobs = ["job_1 (os.update)"] }
    await updates.check()
    #expect(updates.status?.phase == .waitingForJobs(["job_1 (os.update)"]))
    #expect(updates.status?.summary.contains("job_1 (os.update)") == true)
    #expect(updates.status?.canRestartNow == true)
    world.pass(60)
    await updates.check()
    #expect(restarts(mac) == 0)
    world.change { $0.jobs = [] }
    await updates.check()
    #expect(restarts(mac) == 1)
    #expect(updates.status?.canRestartNow == false)
    #expect(await nextNotice(notices, posted) == "(none)")
  }

  @Test func pastItsLimitItLeavesANoticeOnceAndWaitsOnRatherThanCutAnJobShort() async {
    let (mac, world, updates, notices) = setUp()
    let posted = notices.changes()
    mac.change { $0.buildOnDisk = installed }
    // A command first: the jobs' clock starts only when their wait does.
    world.change { $0.commandRunning = true }
    await updates.check()
    world.pass(JobWait.limit - 60)
    world.change {
      $0.commandRunning = false
      $0.jobs = ["job_1 (os.update)"]
    }
    await updates.check()
    #expect(updates.status?.isOverdue == false)
    world.pass(JobWait.limit + 1)
    await updates.check()
    await updates.check()
    #expect(updates.status?.isOverdue == true)
    #expect(updates.status?.isInProgress == false)
    #expect(restarts(mac) == 0)
    let notice = await nextNotice(notices, posted)
    #expect(notice?.contains("still waits for the Atelier server's jobs: job_1 (os.update)") == true)
    // Once only.
    #expect(await nextNotice(notices, posted) == "(none)")
    // It still finishes by itself once they are done.
    world.change { $0.jobs = [] }
    await updates.check()
    #expect(restarts(mac) == 1)
  }

  @Test func restartNowLeavesTheServersJobsToTheNewApp() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.jobs = ["job_1 (os.update)"] }
    await updates.check()
    #expect(restarts(mac) == 0)
    await updates.restartNow()
    #expect(restarts(mac) == 1)
  }

  @Test func restartNowIsForTheBuildItWasChosenForAndNoOther() async {
    // Chosen behind a command, then another build is installed before the
    // next look, whole or halfway through its copy: that one waits for the
    // jobs as any does, and is tried as often as any is.
    for halfway in [false, true] {
      let (mac, world, updates, _) = setUp()
      mac.change { $0.buildOnDisk = installed }
      world.change {
        $0.commandRunning = true
        $0.jobs = ["job_1 (os.update)"]
      }
      await updates.restartNow()
      #expect(updates.status?.phase == .waitingForCommand)
      if halfway {
        mac.change { $0.buildOnDisk = nil }
        await updates.check()
      }
      mac.change { $0.buildOnDisk = BundleBuild(version: "0.4.2", build: "132") }
      world.change { $0.commandRunning = false }
      await updates.check()
      #expect(restarts(mac) == 0)
      #expect(updates.status?.installed == "0.4.2 (132)")
      #expect(updates.status?.phase == .waitingForJobs(["job_1 (os.update)"]))
    }
  }

  @Test func restartNowIsNotCarriedOverByADoctorRunThatSeesAnotherBuild() async throws {
    let (mac, world, updates, _) = setUp(interval: .seconds(3600))
    updates.start()
    defer { updates.stop() }
    // The watcher's first look, taken before the update came, however long
    // a busy Mac keeps it from starting: never one in among those below.
    #expect(await eventually { mac.buildOnDiskReads > 0 })
    mac.change { $0.buildOnDisk = installed }
    world.change {
      $0.commandRunning = true
      $0.jobs = ["job_1 (os.update)"]
    }
    await updates.restartNow()
    mac.change { $0.buildOnDisk = BundleBuild(version: "0.4.2", build: "132") }
    updates.glance()
    #expect(updates.status?.phase == .starting)
    world.change { $0.commandRunning = false }
    await updates.check()
    #expect(restarts(mac) == 0)
    #expect(updates.status?.phase == .waitingForJobs(["job_1 (os.update)"]))
  }

  @Test func noServerToAskHoldsNothingUp() async {
    // The app's restart does not touch the server; the new app's reload
    // waits until it can tell no job is running.
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.connected = false }
    await updates.check()
    #expect(restarts(mac) == 1)
  }

  @Test func anUnreadableJobListNeverAuthorizesRestart() async {
    let (mac, world, updates, notices) = setUp()
    let posted = notices.changes()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.jobs = nil }
    await updates.check()
    #expect(updates.status?.phase == .waitingForJobs([]))
    #expect(updates.status?.summary.contains("atelier --host @self status --json") == true)
    #expect(updates.status?.canRestartNow == false)
    #expect(restarts(mac) == 0)
    world.pass(JobWait.limit)
    await updates.check()
    #expect(restarts(mac) == 0)
    #expect(await nextNotice(notices, posted)?.contains("atelier --host @self server restart") == true)
    await updates.restartNow()
    #expect(restarts(mac) == 0)
    world.change { $0.connected = false }
    await updates.check()
    #expect(restarts(mac) == 0)
    world.change {
      $0.connected = true
      $0.jobs = ["job_1 (os.update)"]
    }
    await updates.check()
    #expect(restarts(mac) == 0)
    world.change { $0.jobs = [] }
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
    // Vetted once for the menu, then just before each restart.
    #expect(count(mac, "check signing on disk") == 3)
  }

  @Test func whileItWaitsTheAppIsNotReadAgainAndAgain() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.jobs = ["job_1 (os.update)"] }
    for _ in 0..<5 {
      await updates.check()
      world.pass(30)
    }
    #expect(count(mac, "check signing on disk") == 1)
  }

  @Test func aQuitWhileTheLastCheckRunsStartsNothing() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.jobs = ["job_1 (os.update)"] }
    await updates.check()
    // Held in the check just before the restart, after the jobs are done.
    let gate = Gate()
    mac.change { $0.signingGate = gate }
    world.change { $0.jobs = [] }
    let look = Task { await updates.check() }
    await gate.waitFor()
    updates.stop()
    gate.open()
    await look.value
    #expect(restarts(mac) == 0)
  }

  @Test func eachStagesClockRunsForTheWholeWait() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.jobs = ["job_1 (os.update)"] }
    await updates.check()
    // A command, then the jobs again: their clock goes on from where it began.
    world.pass(JobWait.limit - 60)
    world.change { $0.commandRunning = true }
    await updates.check()
    #expect(updates.status?.phase == .waitingForCommand)
    world.pass(60)
    world.change { $0.commandRunning = false }
    await updates.check()
    #expect(updates.status?.phase == .waitingForJobs(["job_1 (os.update)"]))
    #expect(updates.status?.isOverdue == true)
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
    #expect(elapsed >= JobWait.limit)
    // As often as it tries by itself: overdue, so doctor calls it stalled,
    // with nothing read again and Restart Now offered.
    let checks = count(mac, "check signing on disk")
    for _ in 0..<3 {
      world.pass(Updates.grace * pow(2, Double(Updates.tries)))
      await updates.check()
    }
    #expect(restarts(mac) == Updates.tries)
    #expect(count(mac, "check signing on disk") == checks)
    #expect(updates.status?.phase == .restarting)
    #expect(updates.status?.isOverdue == true)
    #expect(updates.status?.isInProgress == false)
    #expect(updates.status?.canRestartNow == true)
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
    #expect(updates.status?.phase == .failed("atelier mac restart exited with status 1"))
    #expect(updates.status?.isInProgress == true)
    #expect(updates.status?.canRestartNow == true)
    // Tried again after its grace.
    world.pass(Updates.grace)
    await updates.check()
    #expect(restarts(mac) == 2)
    // One that could not start at all fails the same way.
    mac.change { $0.restartRefusal = "the update helper is missing" }
    world.pass(2 * Updates.grace)
    await updates.check()
    #expect(updates.status?.phase == .failed("the update helper is missing"))
    // A second failure in a row is no longer on its way.
    #expect(updates.status?.isInProgress == false)
  }

  @Test func aRestartThatEndsCleanlyWithTheAppStillHereFailedToo() async {
    let (mac, _, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    await updates.check()
    mac.restartEnds(0)
    #expect(updates.status?.phase == .failed("atelier mac restart ended with this Atelier still running"))
    // Unless the app is quitting, which is what a working restart does.
    let (quitting, _, other, _) = setUp()
    quitting.change { $0.buildOnDisk = installed }
    await other.check()
    other.stop()
    quitting.restartEnds(0)
    #expect(other.status?.phase == .restarting)
  }

  @Test func aRestartThatEndsBeforeItIsReportedStartedStaysFailed() async {
    let (mac, _, updates, _) = setUp()
    mac.change {
      $0.buildOnDisk = installed
      $0.restartEndsAtOnce = 1
    }
    await updates.check()
    #expect(restarts(mac) == 1)
    // Not overwritten by the restart's start, which came after its end.
    #expect(updates.status?.phase == .failed("atelier mac restart exited with status 1"))
    #expect(updates.status?.canRestartNow == true)
  }

  @Test func theEndOfAnEarlierRestartIsNotTakenForTheOneUnderWay() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    await updates.check()
    world.pass(Updates.grace)
    await updates.check()
    #expect(restarts(mac) == 2)
    #expect(updates.status?.phase == .restarting)
    // The first one's end, late: the second goes on.
    mac.restartEnds(1, restart: 0)
    #expect(updates.status?.phase == .restarting)
    #expect(updates.status?.isInProgress == true)
    // Its own end counts, and once only.
    mac.restartEnds(1, restart: 1)
    #expect(updates.status?.phase == .failed("atelier mac restart exited with status 1"))
    #expect(updates.status?.isInProgress == true)
    mac.restartEnds(1, restart: 1)
    #expect(updates.status?.isInProgress == true)
  }

  @Test func restartNowIsTakenBackWhenTheBuildIsRefused() async {
    let (mac, world, updates, _) = setUp()
    mac.change {
      $0.buildOnDisk = installed
      $0.signingProblemOnDisk = "its signature does not check out"
    }
    world.change { $0.jobs = ["job_1 (os.update)"] }
    await updates.restartNow()
    #expect(updates.status?.phase == .refused("its signature does not check out"))
    // A good build after it waits for the jobs as any does.
    mac.change {
      $0.buildOnDisk = BundleBuild(version: "0.4.2", build: "132")
      $0.signingProblemOnDisk = nil
    }
    await updates.check()
    #expect(restarts(mac) == 0)
    #expect(updates.status?.phase == .waitingForJobs(["job_1 (os.update)"]))
  }

  @Test func aRefusalPastTheTriesCapIsCheckedAgainAndLiftsToRestartNow() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    for _ in 0..<Updates.tries {
      await updates.check()
      world.pass(Updates.grace * pow(2, Double(Updates.tries)))
    }
    #expect(restarts(mac) == Updates.tries)
    mac.change { $0.signingProblemOnDisk = "its signature does not check out" }
    await updates.restartNow()
    #expect(updates.status?.phase == .refused("its signature does not check out"))
    #expect(updates.status?.canRestartNow == false)
    // Past the cap it is still checked at every look, so it never sticks;
    // a refusal unchanged is not read in full again, which the real check
    // keeps. Nothing is run by itself.
    let checks = count(mac, "check signing on disk")
    for _ in 0..<3 {
      world.pass(30)
      await updates.check()
    }
    #expect(count(mac, "check signing on disk") == checks + 3)
    #expect(restarts(mac) == Updates.tries)
    // As once the copy is complete: overdue, with Restart Now, still not
    // run by itself.
    mac.change { $0.signingProblemOnDisk = nil }
    world.pass(30)
    await updates.check()
    #expect(updates.status?.isOverdue == true)
    #expect(updates.status?.canRestartNow == true)
    #expect(updates.status?.summary.contains("Choose Restart Now") == true)
    #expect(restarts(mac) == Updates.tries)
    await updates.restartNow()
    #expect(restarts(mac) == Updates.tries + 1)
  }

  @Test func aRefusalDuringTheWaitBetweenTriesIsCheckedAgainAtOnce() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    await updates.check()
    #expect(restarts(mac) == 1)
    // Restart Now meets the app halfway through being written again.
    world.pass(10)
    mac.change { $0.signingProblemOnDisk = "its signature does not check out" }
    await updates.restartNow()
    #expect(updates.status?.phase == .refused("its signature does not check out"))
    #expect(restarts(mac) == 1)
    // Complete well before the first try's grace is up: checked again, and
    // the restart under way shows again, nothing more started.
    mac.change { $0.signingProblemOnDisk = nil }
    world.pass(10)
    await updates.check()
    #expect(updates.status?.phase == .restarting)
    #expect(restarts(mac) == 1)
    world.pass(Updates.grace)
    await updates.check()
    #expect(restarts(mac) == 2)
  }

  @Test func theRestartsClockDoesNotRunOnWhileTheAppIsRefused() async {
    let (mac, world, updates, notices) = setUp()
    mac.change { $0.buildOnDisk = installed }
    await updates.check()
    // Restart Now as often as it tries by itself, at once: the last try's
    // grace is past `JobWait.limit`.
    for _ in 1..<Updates.tries {
      world.pass(1)
      await updates.restartNow()
    }
    #expect(restarts(mac) == Updates.tries)
    let posted = notices.changes()
    mac.change { $0.signingProblemOnDisk = "its signature does not check out" }
    await updates.restartNow()
    world.pass(JobWait.limit)
    await updates.check()
    #expect(updates.status?.phase == .refused("its signature does not check out"))
    // No word that the restart is overdue: it is the refusal that holds it.
    #expect(await nextNotice(notices, posted) == "(none)")
  }

  @Test func aCheckThatCouldNotBeMadeIsNotARefusalAndIsMadeAgain() async {
    let (mac, world, updates, _) = setUp()
    mac.change {
      $0.buildOnDisk = installed
      $0.signingCheckFailure = "its signature could not be checked (trust service)"
    }
    await updates.check()
    #expect(
      updates.status?.phase == .unchecked("its signature could not be checked (trust service)"))
    #expect(updates.status?.isInProgress == true)
    #expect(updates.status?.canRestartNow == true)
    #expect(updates.status?.summary.contains("checks again") == true)
    #expect(restarts(mac) == 0)
    // Made again at the next look, not kept.
    world.pass(30)
    await updates.check()
    #expect(count(mac, "check signing on disk") == 2)
    #expect(restarts(mac) == 0)
    mac.change { $0.signingCheckFailure = nil }
    world.pass(30)
    await updates.check()
    #expect(restarts(mac) == 1)
    #expect(updates.status?.phase == .restarting)
  }

  @Test func restartNowOutlastsACheckThatCouldNotBeMade() async {
    let (mac, world, updates, _) = setUp()
    mac.change {
      $0.buildOnDisk = installed
      $0.signingCheckFailure = "its signature could not be checked (trust service)"
    }
    world.change { $0.jobs = ["job_1 (os.update)"] }
    await updates.restartNow()
    #expect(restarts(mac) == 0)
    #expect(updates.status?.canRestartNow == true)
    // Checked at the next look, and Restart Now still stands: the jobs are
    // left to the new app.
    mac.change { $0.signingCheckFailure = nil }
    await updates.check()
    #expect(restarts(mac) == 1)
  }

  @Test func aCheckThatGoesUnmadePastItsLimitIsOverdueOnce() async {
    let (mac, world, updates, notices) = setUp()
    let posted = notices.changes()
    mac.change {
      $0.buildOnDisk = installed
      $0.signingCheckFailure = "its signature could not be checked (trust service)"
    }
    await updates.check()
    world.pass(JobWait.limit)
    await updates.check()
    #expect(updates.status?.isOverdue == true)
    #expect(updates.status?.isInProgress == false)
    #expect(updates.status?.canRestartNow == true)
    #expect(await nextNotice(notices, posted)?.contains("for too long") == true)
    world.pass(30)
    await updates.check()
    #expect(await nextNotice(notices, posted) == "(none)")
  }

  @Test func jobsKnownToRunAreNeverCutShortByAServerThatThenFallsSilent() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.jobs = ["job_1 (os.update)"] }
    await updates.check()
    world.pass(JobWait.limit + 60)
    await updates.check()
    #expect(updates.status?.isOverdue == true)
    // One slow job.list, seconds after the job was known to run.
    world.pass(10)
    world.change { $0.jobs = nil }
    await updates.check()
    #expect(restarts(mac) == 0)
    // Silent for most of the limit, then an answer: the silence starts over.
    world.pass(JobWait.limit - 60)
    await updates.check()
    #expect(restarts(mac) == 0)
    world.change { $0.jobs = ["job_1 (os.update)"] }
    await updates.check()
    world.change { $0.jobs = nil }
    world.pass(120)
    await updates.check()
    #expect(restarts(mac) == 0)
    world.pass(JobWait.limit)
    await updates.check()
    #expect(restarts(mac) == 0)
    world.change { $0.jobs = [] }
    await updates.check()
    #expect(restarts(mac) == 1)
  }

  @Test func revertingTheUpdateForgetsRestartNow() async {
    let (mac, world, updates, _) = setUp()
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.commandRunning = true }
    await updates.restartNow()
    mac.change { $0.buildOnDisk = running }
    await updates.check()
    // Installed again later, with jobs running: they are waited for.
    mac.change { $0.buildOnDisk = installed }
    world.change {
      $0.commandRunning = false
      $0.jobs = ["job_1 (os.update)"]
    }
    await updates.check()
    #expect(restarts(mac) == 0)
  }

  @Test func onceAtelierIsQuittingNothingIsStarted() async throws {
    let (mac, world, updates, _) = setUp(interval: .milliseconds(10))
    mac.change { $0.buildOnDisk = installed }
    world.change { $0.commandRunning = true }
    updates.start()
    #expect(await eventually { updates.status?.phase == .waitingForCommand })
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
    world.change { $0.jobs = ["job_1 (os.update)"] }
    await updates.check()
    mac.change { $0.buildOnDisk = nil }
    await updates.check()
    #expect(updates.status?.phase == .waitingForJobs(["job_1 (os.update)"]))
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
      mac: mac, patience: patience, core: core, team: team, serverJobs: ServerJobs { [] })
    let command = Task { try? await atelier.perform(.spacesSelect(2)) }
    #expect(await eventually { mac.requests.contains { $0.hasPrefix("switch to") } })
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
      serverJobs: ServerJobs { ["job_1 (os.update)"] })
    await atelier.updates.check()
    let reply = await atelier.reply(to: Request(name: "doctor"))
    let report = try JSONDecoder().decode(AppReport.self, from: Data(reply.output.utf8))
    #expect(report.update?.version == "0.4.1")
    #expect(report.update?.build == "131")
    #expect(report.update?.inProgress == true)
    #expect(report.update?.summary.contains("job_1 (os.update)") == true)
    // None from an app with nothing to finish.
    let idle = try JSONDecoder().decode(
      AppReport.self,
      from: Data(await Atelier(FakeMac()).reply(to: Request(name: "doctor")).output.utf8))
    #expect(idle.update == nil)
  }

  @Test func theServersJobsAreReadFromJobListLeavingOutLogFollowers() throws {
    let result = try JSONValue(
      parsing: Data(
        """
        {"jobs": [
          {"job_id": "job_1", "kind": "os.update", "state": "running"},
          {"job_id": "job_2", "kind": "service.logs", "state": "running"},
          {"job_id": "job_3", "kind": "service.restart", "state": "succeeded"}
        ]}
        """.utf8))
    #expect(ServerJobs.running(in: result) == ["job_1 (os.update)"])
    #expect(ServerJobs.running(in: ["jobs": []]) == [])
    #expect(ServerJobs.running(in: ["nothing": true]) == nil)
    #expect(ServerJobs.running(in: ["jobs": [["state": "running"]]]) == nil)
    #expect(ServerJobs.running(in: ["jobs": [["job_id": "j", "kind": "os.update"]]]) == nil)
  }

  @Test func aServerThatDoesNotAnswerIsNotWaitedOnPastItsTimeout() async {
    let gate = Gate()
    let flight = ServerJobs.Flight()
    let started = ContinuousClock.now
    let hung = await flight.answer(within: .milliseconds(50)) {
      await gate.pass()
      return .running(["job_1 (os.update)"])
    }
    #expect(hung == nil)
    #expect(ContinuousClock.now - started < .seconds(5))
    #expect(flight.waiting == 0)
    gate.open()
    let prompt = await ServerJobs.Flight().answer(within: .seconds(5)) { .running([]) }
    #expect(prompt == .running([]))
    #expect(ServerJobs.timeout == .seconds(10))
  }

  @Test func askersThatGiveUpOnAHungCallLeaveNothingWaitingBehind() async {
    let gate = Gate()
    let flight = ServerJobs.Flight()
    let call: @Sendable () async -> ServerJobs.Answer = {
      await gate.pass()
      return .running([])
    }
    // As a poll every interval while the server never answers.
    for _ in 0..<20 {
      #expect(await flight.answer(within: .milliseconds(5), call) == nil)
    }
    #expect(flight.waiting == 0)
    // Still the one call out, which the next asker shares once it ends.
    #expect(gate.arrived == 1)
    let next = Task { await flight.answer(within: .seconds(30), call) }
    #expect(await eventually { flight.waiting == 1 })
    gate.open()
    #expect(await next.value == .running([]))
    #expect(flight.waiting == 0)
  }

  @Test func anAskerThatIsCancelledStopsWaitingAtOnce() async {
    let gate = Gate()
    let flight = ServerJobs.Flight()
    let started = ContinuousClock.now
    let asker = Task {
      await flight.answer(within: .seconds(30)) {
        await gate.pass()
        return .running(["job_1 (os.update)"])
      }
    }
    await gate.waitFor()
    asker.cancel()
    #expect(await asker.value == nil)
    #expect(ContinuousClock.now - started < .seconds(5))
    #expect(flight.waiting == 0)
    // Cancelled before it asked at all: nothing asked, nothing waiting.
    let late = Task {
      withUnsafeCurrentTask { $0?.cancel() }
      return await ServerJobs.Flight().answer(within: .seconds(30)) {
        await gate.pass()
        return .running([])
      }
    }
    #expect(await late.value == nil)
    #expect(gate.arrived == 1)
    gate.open()
  }

  @Test func askersMeanwhileShareTheOneCallOut() async {
    let gate = Gate()
    let flight = ServerJobs.Flight()
    let call: @Sendable () async -> ServerJobs.Answer = {
      await gate.pass()
      return .running(["job_1 (os.update)"])
    }
    let first = Task { await flight.join(call) }
    await gate.waitFor()
    let second = Task { await flight.join(call) }
    #expect(await eventually { flight.waiting == 2 })
    #expect(gate.arrived == 1)
    gate.open()
    #expect(await first.value == .running(["job_1 (os.update)"]))
    #expect(await second.value == .running(["job_1 (os.update)"]))
    #expect(gate.arrived == 1)
    // Once it ended, the next ask is a call of its own.
    #expect(await flight.join(call) == .running(["job_1 (os.update)"]))
    #expect(gate.arrived == 2)
  }

  @Test func withNoLinkUpNothingIsAskedAndThatIsNotUnknown() async {
    #expect(await ServerJobs(link: nil).ask() == .notConnected)
    let link = ServerLink(path: "/nonexistent/atelier.sock")
    #expect(await ServerJobs(link: link).ask() == .notConnected)
    #expect(await ServerJobs(running: { nil }).ask() == .unknown)
  }

  @Test func buildsCompareByVersionThenBuild() {
    #expect(BundleBuild(version: "0.4.0", build: "200").isOlder(than: installed))
    #expect(BundleBuild(version: "0.4.1", build: "130").isOlder(than: installed))
    #expect(!BundleBuild(version: "0.10.0", build: "1").isOlder(than: installed))
    #expect(!installed.isOlder(than: installed))
  }
}
