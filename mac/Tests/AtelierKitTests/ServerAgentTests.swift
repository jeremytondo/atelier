import Client
import Foundation
import MacOS
import Synchronization
import Testing

@testable import AtelierKit

/// The Atelier server the installed app runs from a LaunchAgent it carries:
/// loaded when the app opens, never beside the agent an earlier install
/// wrote, and reloaded once when it is another build.
@Suite struct ServerAgentTests {
  private let core = "v0.4.2-dev.8+afc9184"

  /// An installed app that carries the agent, which macOS has as `status`.
  private func installedMac(_ status: LoginItemStatus = .notRegistered, loaded: Bool = false)
    -> FakeMac
  {
    let mac = FakeMac()
    mac.change {
      $0.isInstalled = true
      $0.serverAgentStatus = status
      $0.isServerAgentLoaded = loaded
    }
    return mac
  }

  @Test func anInstalledAppHasItsServerLoaded() async {
    let mac = installedMac()
    let agent = ServerAgent(mac: mac, core: core)
    await agent.begin()
    #expect(mac.requests == ["reload server agent"])
    #expect(agent.status()?.kind == .enabled)
    #expect(agent.status()?.needsAttention == false)
  }

  @Test func aLoadedAgentIsLeftBeAndOneLaunchdLostIsReloaded() async {
    let running = installedMac(.enabled, loaded: true)
    await ServerAgent(mac: running, core: core).begin()
    #expect(running.requests.isEmpty)
    // As after Homebrew took it out of launchd for an upgrade.
    let lost = installedMac(.enabled)
    #expect(ServerAgent(mac: lost, core: core).status()?.kind == .notLoaded)
    await ServerAgent(mac: lost, core: core).begin()
    #expect(lost.requests == ["reload server agent"])
    #expect(lost.isServerAgentLoaded)
  }

  @Test func anAgentSwitchedOffInLoginItemsStaysOff() async {
    let mac = installedMac(.requiresApproval)
    let agent = ServerAgent(mac: mac, core: core)
    await agent.begin()
    #expect(await agent.connected(version: "v0.0.1") == false)
    #expect(mac.requests.isEmpty)
    let status = agent.status()
    #expect(status?.kind == .requiresApproval)
    #expect(status?.needsAttention == true)
    #expect(status?.advice?.contains("Login Items") == true)
  }

  @Test func nothingIsAskedBesideTheAgentAnEarlierInstallWrote() async {
    // Whatever launchd has under the label may be that agent's server.
    let mac = installedMac(.notRegistered, loaded: true)
    mac.change { $0.hasInstalledServerAgent = true }
    let agent = ServerAgent(mac: mac, core: core)
    await agent.begin()
    #expect(await agent.connected(version: "v0.0.1") == false)
    #expect(mac.requests.isEmpty)
    let status = agent.status()
    #expect(status?.kind == .blockedByInstalledAgent)
    #expect(status?.needsAttention == true)
    #expect(status?.advice?.hasPrefix("Run atelier server install, which removes it") == true)
  }

  @Test func aBuildThatCarriesNoServerOrIsNotInstalledAsksNothing() async {
    let development = FakeMac()
    development.change { $0.isInstalled = true }
    let none = ServerAgent(mac: development, core: "")
    await none.begin()
    #expect(await none.connected(version: "v0.0.1") == false)
    #expect(none.status() == nil)
    let elsewhere = FakeMac()
    elsewhere.change { $0.serverAgentStatus = .notRegistered }
    await ServerAgent(mac: elsewhere, core: core).begin()
    #expect(development.requests.isEmpty)
    #expect(elsewhere.requests.isEmpty)
  }

  @Test func aRefusalIsReportedUntilLaunchdHasTheAgent() async {
    let mac = installedMac()
    mac.change { $0.serverAgentRefusal = "Operation not permitted" }
    let agent = ServerAgent(mac: mac, core: core)
    await agent.begin()
    #expect(agent.status()?.kind == .notRegistered)
    #expect(agent.status()?.summary.contains("Operation not permitted") == true)
    mac.change {
      $0.serverAgentStatus = .enabled
      $0.isServerAgentLoaded = true
    }
    #expect(agent.status()?.kind == .enabled)
    #expect(agent.status()?.failure == nil)
  }

  @Test func aServerOfAnotherBuildIsReloadedOnce() async {
    let mac = installedMac(.enabled, loaded: true)
    let agent = ServerAgent(mac: mac, core: core)
    #expect(await agent.connected(version: core) == false)
    // A stable release is another build than a dev core.
    #expect(await agent.connected(version: "v0.4.1") == true)
    #expect(await agent.connected(version: "v0.4.2-dev.7+1234567") == false)
    #expect(mac.requests == ["reload server agent"])
    // And a stable bundled core reloads when a dev server is running.
    let stableMac = installedMac(.enabled, loaded: true)
    let stableAgent = ServerAgent(mac: stableMac, core: "v0.4.1")
    #expect(await stableAgent.connected(version: "v0.4.1") == false)
    #expect(await stableAgent.connected(version: core) == true)
    #expect(stableMac.requests == ["reload server agent"])
  }

  /// A clock the agent's pauses move on, as a real wait would.
  private final class Clock: Sendable {
    let time = Mutex(Date(timeIntervalSince1970: 1_000_000))
    let pauses = Mutex(0)

    var waiting: ServerAgent.Waiting {
      var waiting = ServerAgent.Waiting()
      waiting.now = { self.time.withLock { $0 } }
      waiting.sleep = { pause in
        self.pauses.withLock { $0 += 1 }
        self.time.withLock { $0 += Double(pause.components.seconds) }
        await Task.yield()
      }
      return waiting
    }
  }

  @Test func aReloadWaitsForTheServersJobsInsteadOfCuttingThemShort() async {
    let mac = installedMac(.enabled, loaded: true)
    let clock = Clock()
    // Running until the clock passes the limit and a little more.
    let notices = Notices()
    let posted = notices.changes()
    let agent = ServerAgent(
      mac: mac, core: core,
      jobs: ServerJobs {
        clock.time.withLock { $0 } < Date(timeIntervalSince1970: 1_000_000 + JobWait.limit + 30)
          ? ["job_1 (os.update)"] : []
      }, notices: notices, waiting: clock.waiting)
    #expect(await agent.connected(version: "v0.4.1") == true)
    #expect(mac.requests == ["reload server agent"])
    #expect(agent.pendingReload == nil)
    // Past the limit: one notice, and no reload until they were done.
    var iterator = posted.makeAsyncIterator()
    let notice = await iterator.next()?.text
    #expect(notice?.contains("reloaded once its jobs are done: job_1 (os.update)") == true)
    notices.post("(none)")
    #expect(await iterator.next()?.text == "(none)")
  }

  @Test func jobsKnownToRunAndThenNoAnswerPastTheLimitStillMeanNoReload() async throws {
    // The reload's own wait: a job for longer than the limit, then a server
    // that cannot say. Overdue for the menu and doctor, and never reloaded.
    let mac = installedMac(.enabled, loaded: true)
    let clock = Clock()
    let agent = ServerAgent(
      mac: mac, core: core,
      jobs: ServerJobs {
        clock.time.withLock { $0 } < Date(timeIntervalSince1970: 1_000_000 + JobWait.limit + 30)
          ? ["job_1 (os.update)"] : nil
      }, waiting: clock.waiting)
    let reloading = Task { await agent.connected(version: "v0.4.1") }
    let pauses = Int(2 * JobWait.limit / 10)
    for _ in 0..<2000 where clock.pauses.withLock({ $0 }) < pauses {
      try await Task.sleep(for: .milliseconds(1))
    }
    #expect(clock.pauses.withLock { $0 } >= pauses)
    #expect(agent.pendingReload?.jobs == nil)
    #expect(agent.pendingReload?.isOverdue == true)
    #expect(mac.requests.isEmpty)
    agent.disconnected()
    #expect(await reloading.value == false)
    #expect(mac.requests.isEmpty)
  }

  @Test func aServerThatCannotBeAskedIsNeverReloaded() async throws {
    // As in a reconnect's gap, or a server that does not answer in time:
    // not knowing is no answer, and the agent asks again.
    let mac = installedMac(.enabled, loaded: true)
    let clock = Clock()
    let agent = ServerAgent(mac: mac, core: core, jobs: ServerJobs { nil }, waiting: clock.waiting)
    let reloading = Task { await agent.connected(version: "v0.4.1") }
    for _ in 0..<400 where clock.pauses.withLock({ $0 }) < 50 {
      try await Task.sleep(for: .milliseconds(1))
    }
    #expect(clock.pauses.withLock { $0 } >= 50)
    #expect(agent.pendingReload?.jobs == nil)
    #expect(agent.pendingReload?.summary.contains("atelier --host @self server restart") == true)
    #expect(mac.requests.isEmpty)
    agent.disconnected()
    #expect(await reloading.value == false)
    #expect(mac.requests.isEmpty)
  }

  @Test func theConnectionsEndEndsTheWaitAndTheNextConnectionDecidesAfresh() async throws {
    let mac = installedMac(.enabled, loaded: true)
    let busy = Mutex(true)
    let agent = ServerAgent(
      mac: mac, core: core, jobs: ServerJobs { busy.withLock { $0 } ? ["job_1 (os.update)"] : [] },
      waiting: Clock().waiting)
    // Its own task, as the app runs it, which the connection's end cancels.
    agent.follow(version: "v0.4.1")
    for _ in 0..<400 where agent.pendingReload == nil {
      try await Task.sleep(for: .milliseconds(1))
    }
    #expect(agent.pendingReload?.jobs == ["job_1 (os.update)"])
    agent.disconnected()
    busy.withLock { $0 = false }
    try await Task.sleep(for: .milliseconds(20))
    #expect(agent.pendingReload == nil)
    #expect(mac.requests.isEmpty)
    // The next connection, to the same old server, waits and reloads.
    #expect(await agent.connected(version: "v0.4.1") == true)
    #expect(mac.requests == ["reload server agent"])
  }

  @Test func quittingEndsTheWaitWithNoReload() async throws {
    let mac = installedMac(.enabled, loaded: true)
    let atelier = Atelier(
      mac: mac, patience: .short, core: core, serverJobs: ServerJobs { ["job_1 (os.update)"] })
    let agent = atelier.serverAgent
    agent.follow(version: "v0.4.1")
    for _ in 0..<400 where agent.pendingReload == nil {
      try await Task.sleep(for: .milliseconds(1))
    }
    #expect(agent.pendingReload != nil)
    // The real pause is ten seconds: cancelled, it does not hold the quit up.
    let started = ContinuousClock.now
    await atelier.prepareToQuit()
    #expect(agent.pendingReload == nil)
    #expect(await agent.connected(version: "v0.4.1") == false)
    #expect(ContinuousClock.now - started < .seconds(5))
    #expect(mac.requests.isEmpty)
  }

  @Test func whileAReloadWaitsTheReportSaysSoAndAServerReloadedMeanwhileIsLeftBe() async throws {
    let mac = installedMac(.enabled, loaded: true)
    let release = Mutex(false)
    let atelier = Atelier(
      mac: mac, patience: .short, core: core,
      serverJobs: ServerJobs { release.withLock { $0 } ? [] : ["job_1 (os.update)"] })
    let agent = atelier.serverAgent
    let reloading = Task { await agent.connected(version: "v0.4.1") }
    for _ in 0..<200 where agent.pendingReload == nil {
      try await Task.sleep(for: .milliseconds(5))
    }
    #expect(agent.pendingReload?.jobs == ["job_1 (os.update)"])
    let reply = await atelier.reply(to: Request(name: "doctor"))
    let report = try JSONDecoder().decode(AppReport.self, from: Data(reply.output.utf8))
    #expect(report.update?.version == nil)
    #expect(report.update?.inProgress == true)
    #expect(report.update?.summary.contains("job_1 (os.update)") == true)
    // Someone else restarted it as this build meanwhile.
    #expect(await agent.connected(version: core) == false)
    release.withLock { $0 = true }
    // Cancelled, its pause between askings ends at once.
    reloading.cancel()
    #expect(await reloading.value == false)
    #expect(agent.pendingReload == nil)
    #expect(mac.requests.isEmpty)
  }

  @Test func aCancelledWaitIsClearedAndTheNextConnectionDecidesAfresh() async throws {
    let mac = installedMac(.enabled, loaded: true)
    let busy = Mutex(true)
    let agent = ServerAgent(
      mac: mac, core: core, jobs: ServerJobs { busy.withLock { $0 } ? ["job_1 (os.update)"] : [] })
    let waiting = Task { await agent.connected(version: "v0.4.1") }
    for _ in 0..<400 where agent.pendingReload == nil { try await Task.sleep(for: .milliseconds(1)) }
    waiting.cancel()
    #expect(await waiting.value == false)
    #expect(agent.pendingReload == nil)
    busy.withLock { $0 = false }
    #expect(await agent.connected(version: "v0.4.1") == true)
    #expect(mac.requests == ["reload server agent"])
  }

  @Test func aReconnectDuringAReloadDoesNotCutItShort() async throws {
    let mac = installedMac(.enabled, loaded: true)
    let gate = Gate()
    mac.change { $0.reloadGate = gate }
    let agent = ServerAgent(mac: mac, core: core, jobs: ServerJobs { [] })
    agent.follow(version: "v0.4.1")
    await gate.waitFor()
    // The reload stops the server: the connection ends, and the next one,
    // to the new server, follows it.
    agent.disconnected()
    agent.follow(version: core)
    agent.stop()
    gate.open()
    for _ in 0..<400 where mac.requests.isEmpty { try await Task.sleep(for: .milliseconds(1)) }
    #expect(mac.requests == ["reload server agent"])
  }

  @Test(arguments: ["stop", "disconnected"])
  func anEndAtTheMomentOfTheReloadMeansNoReload(end: String) async {
    let mac = installedMac(.enabled, loaded: true)
    let agent = Mutex<ServerAgent?>(nil)
    // The end lands after the server said it runs no job, before the claim.
    let jobs = ServerJobs {
      let agent = agent.withLock { $0 }
      if end == "stop" { agent?.stop() } else { agent?.disconnected() }
      return []
    }
    let made = ServerAgent(mac: mac, core: core, jobs: jobs)
    agent.withLock { $0 = made }
    #expect(await made.connected(version: "v0.4.1") == false)
    #expect(made.pendingReload == nil)
    #expect(mac.requests.isEmpty)
  }

  @Test func aFollowAfterItsConnectionEndedChangesNothing() async {
    let mac = installedMac(.enabled, loaded: true)
    let agent = ServerAgent(mac: mac, core: core, jobs: ServerJobs { [] })
    // As onConnect would, once the link has cancelled it at the connection's end.
    let late = Task {
      try? await Task.sleep(for: .seconds(30))
      agent.follow(version: "v0.4.1")
    }
    late.cancel()
    await late.value
    #expect(agent.versionText == "Server \(core) included, not connected")
    #expect(mac.requests.isEmpty)
  }

  @Test func theMenuNamesTheRunningServerAgainstTheOneIncluded() async {
    let mac = installedMac(.enabled, loaded: true)
    mac.change { $0.serverAgentRefusal = "no" }
    let agent = ServerAgent(mac: mac, core: core)
    #expect(agent.versionText == "Server \(core) included, not connected")
    _ = await agent.connected(version: core)
    #expect(agent.versionText == "Server \(core)")
    _ = await agent.connected(version: "v0.4.1")
    #expect(agent.versionText == "Server v0.4.1 running, \(core) included")
    agent.disconnected()
    #expect(agent.versionText == "Server \(core) included, not connected")
    let development = ServerAgent(mac: FakeMac(), core: "")
    #expect(development.versionText == "No server included")
    _ = await development.connected(version: "v0.4.1")
    #expect(development.versionText == "Server v0.4.1 running, none included")
  }

  @Test func theReportCarriesTheServerAgent() async throws {
    let mac = installedMac(.requiresApproval)
    let reply = await Atelier(mac).reply(to: Request(name: "doctor"))
    let report = try JSONDecoder().decode(AppReport.self, from: Data(reply.output.utf8))
    #expect(report.server?.status == "requiresApproval")
    #expect(report.server?.needsAttention == true)
  }
}
