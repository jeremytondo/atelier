import Client
import Foundation
import MacOS
import Synchronization
import Testing

@testable import AtelierKit

/// What the running app says of itself to `atelier doctor`, and quitting when asked.
@Suite struct DoctorAndQuitTests {
  private func report(_ atelier: Atelier) async throws -> AppReport {
    let reply = await atelier.reply(to: Request(name: "doctor"))
    #expect(reply.ok)
    return try JSONDecoder().decode(AppReport.self, from: Data(reply.output.utf8))
  }

  /// A Mac whose Space switches never take, with an Atelier that gives one
  /// half a second before giving up: a command that is running for long
  /// enough that a slow machine cannot arrive after it has ended, as it can
  /// with the 30 ms the other tests allow.
  private func withACommandThatStaysRunning() -> (FakeMac, Atelier) {
    let mac = FakeMac.oneDisplay(current: 1)
    mac.change { $0.ignoresSwitches = true }
    var patience = Patience.short
    patience.transition = .milliseconds(500)
    return (mac, Atelier(mac: mac, patience: patience))
  }

  @Test func theAppReportsItsBuildPermissionLoginAndConfiguration() async throws {
    let report = try await report(Atelier(FakeMac()))
    #expect(report.version == Build.version)
    #expect(report.build == Build.number)
    #expect(report.core == (Build.core.isEmpty ? nil : Build.core))
    #expect(report.path == "/Applications/Atelier.app")
    #expect(report.hasAccessibility)
    #expect(report.login.status == "notRegistered")
    #expect(!report.login.needsAttention)
    #expect(report.configurationProblems.isEmpty)
  }

  @Test func aMissingPermissionAndAnUnapprovedLoginItemAreReportedAsTheyAre() async throws {
    let mac = FakeMac(hasAccessibility: false)
    mac.change { $0.loginItemStatus = .requiresApproval }
    let report = try await report(Atelier(mac))
    #expect(!report.hasAccessibility)
    #expect(report.login.status == "requiresApproval")
    #expect(report.login.needsAttention)
    #expect(report.login.advice != nil)
  }

  @Test func setupAndDoctorFollowFullAccessEvenWhenOneAppRemainsAllowed() async throws {
    let mac = FakeMac()
    let atelier = Atelier(mac)
    // Start with an existing full grant, then revoke and restore it.
    for granted in [true, false, true] {
      mac.change { $0.hasFullAccess = granted }
      #expect(mac.hasAccessibility)
      #expect(atelier.permissions.hasFullAccess == granted)
      #expect(atelier.needsSetupAtLaunch == !granted)
      let current = try await report(atelier)
      #expect(current.permission == Permissions.pane)
      #expect(current.hasAccessibility == granted)
    }
  }

  @Test func configurationProblemsInEffectAreReported() async throws {
    let folder = FileManager.default.temporaryDirectory.appending(
      path: "atelier-doctor-\(UUID().uuidString.prefix(8))")
    try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
    let file = folder.appending(path: "config.toml")
    try "theme = \"sepia\"\n".write(to: file, atomically: true, encoding: .utf8)
    let report = try await report(Atelier(FakeMac(), configFile: file))
    #expect(report.configurationProblems.map(\.location) == ["theme"])
    #expect(report.configurationFile?.hasSuffix("config.toml") == true)
  }

  @Test func doctorIsAQueryAndQuitStandsAlone() {
    #expect(Command(words: "doctor") == .doctor)
    #expect(Command.doctor.isQuery)
    #expect(Command(words: "config path") == .configPath)
    #expect(Command.configPath.isQuery)
    #expect(Command(words: "config init") == .configInit)
    #expect(Command(words: "config open") == nil)
    #expect(Command(words: "quit") == .quit)
    #expect(Command.quit.words == "quit")
    #expect(Command(words: "quit now") == nil)
    #expect(Command(words: "") == nil)
  }

  @Test func askedOverTheSocketItAgreesAndLeavesTheEndingToWhoeverSendsTheReply() async {
    let mac = FakeMac.oneDisplay()
    let atelier = Atelier(mac)
    let reply = await atelier.reply(to: Request(name: "quit"))
    // With its process, for the asker to wait for.
    #expect(reply == Reply(ok: true, output: "Atelier is quitting.", pid: getpid()))
    #expect(mac.requests.isEmpty)
    // Nothing starts once Atelier is leaving.
    await #expect(throws: AtelierError.busy) { try await atelier.perform(.spacesNext) }
    #expect(mac.requests.isEmpty)
  }

  @Test func onlyBusyIsMarkedAsWorthAskingAgain() async {
    let reply = await Atelier(FakeMac()).reply(to: Request(name: "windows.close"))
    #expect(!reply.ok)
    #expect(reply.busy == nil)
  }

  @Test func anAskerThatNeverHeardBackFindsAtelierStillWorking() async {
    let mac = FakeMac.oneDisplay()
    let atelier = Atelier(mac)
    #expect(await atelier.reply(to: Request(name: "quit")).ok)
    await atelier.runner.reopen()
    #expect((try? await atelier.perform(.desktopsSelect(2))) == .changed)
    #expect(mac.requests == ["switch to 2"])
  }

  @Test func aQuitThatCannotBeRefusedWaitsForTheCommandAndThenNothingStarts() async {
    let (mac, atelier) = withACommandThatStaysRunning()
    let command = Task {
      try? await atelier.perform(.desktopsSelect(2))
    }
    #expect(await eventually { mac.requests == ["switch to 2"] })
    await atelier.prepareToQuit()
    // The command had its whole time, and ended as it would have anyway.
    #expect(await command.value == nil)
    await #expect(throws: AtelierError.busy) { try await atelier.perform(.desktopsSelect(3)) }
    #expect(mac.requests == ["switch to 2"])
    // Asked again, as when `atelier mac quit` leads to the app's own ending, it returns at once.
    await atelier.prepareToQuit()
  }

  @Test func commandsThatKeepArrivingCannotPutTheEndingOff() async throws {
    // Closed from the moment the quit is asked for, not from when the wait ends:
    // otherwise a command arriving just as the running one finished could get
    // in ahead of the quit, and then another, without end.
    let workspace = Workspace(mac: FakeMac.oneDisplay(), stateFolder: nil, patience: .short)
    // The command says when it has the gate, and keeps it until told to go on.
    let started = AsyncStream.makeStream(of: Void.self)
    let gate = AsyncStream.makeStream(of: Void.self)
    let running = Task {
      try await workspace.run { _ throws(AtelierError) in
        started.continuation.yield()
        for await _ in gate.stream { break }
        return .changed
      }
    }
    for await _ in started.stream { break }
    let quitting = Task {
      await workspace.beginClosing()
      await workspace.waitUntilIdle()
    }
    // The quit is waiting on the running command. Let that finish, and try
    // at once to start another: the gate is already shut.
    #expect(await eventually { await workspace.isClosed })
    gate.continuation.yield()
    #expect(try await running.value == .changed)
    await #expect(throws: AtelierError.busy) { try await workspace.run { _ in .changed } }
    await quitting.value
    await #expect(throws: AtelierError.busy) { try await workspace.run { _ in .changed } }
  }

  @Test func fromAKeyOrTheMenuItEndsAtOnce() async throws {
    let mac = FakeMac.oneDisplay()
    #expect(try await Atelier(mac).perform(.quit) == .changed)
    #expect(mac.requests == ["terminate"])
  }

  @Test func aRunningCommandIsNotCutShort() async {
    let (mac, atelier) = withACommandThatStaysRunning()
    Task { _ = try? await atelier.perform(.desktopsSelect(2)) }
    #expect(await eventually { mac.requests == ["switch to 2"] })
    let reply = await atelier.reply(to: Request(name: "quit"))
    // Busy, and saying so: not quitting already.
    #expect(
      reply == Reply(ok: false, output: AtelierError.busy.message, busy: true, quitting: false))
    #expect(!mac.requests.contains("terminate"))
  }

  @Test func aQuitAskedForOnceAtelierIsQuittingSaysSo() async {
    let (mac, atelier) = withACommandThatStaysRunning()
    let command = Task {
      try? await atelier.perform(.desktopsSelect(2))
    }
    #expect(await eventually { mac.requests == ["switch to 2"] })
    // The person's Quit, waiting on the command: from its first moment, a
    // quit asked for hears that Atelier is quitting, as busy for an older
    // `atelier-mac`.
    let quitting = Task { await atelier.prepareToQuit() }
    #expect(await eventually { await atelier.runner.workspace.isClosed })
    let reply = await atelier.reply(to: Request(name: "quit"))
    #expect(
      reply
        == Reply(ok: false, output: AtelierError.quitting.message, busy: true, quitting: true))
    // Other requests say only busy, as before.
    await #expect(throws: AtelierError.busy) { try await atelier.perform(.desktopsSelect(3)) }
    _ = await command.value
    await quitting.value
    // An asker that never heard back does not take that quit back.
    await atelier.runner.reopen()
    #expect(await atelier.runner.workspace.isClosed)
  }

  @Test func aRestartLetRunWhileAtelierBeginsToQuitHearsThatItIsQuitting() async {
    // The restart's `atelier-mac` is let run under the lock the quit's
    // stopping of updates waits on: the quit has closed Atelier already, so
    // its quit cannot be agreed to and then undo the person's.
    let mac = FakeMac()
    mac.change {
      $0.isInstalled = true
      $0.buildOnDisk = BundleBuild(version: "0.4.1", build: "131")
    }
    let atelier = Atelier(
      mac: mac, patience: .short, core: "v0.4.1", team: "ABCDE12345", serverJobs: ServerJobs { [] })
    // The restart is held open, its thread blocked, until the quit has
    // closed Atelier; a quit that stopped updates first would wait on it,
    // and close nothing until it let go. The look, the quit and the watch
    // for it each run on a thread of their own: none waits for one of
    // Swift's shared threads, which other tests may hold every one of.
    let (looking, quitter, watching) = (OwnThread("look"), OwnThread("quit"), OwnThread("watch"))
    let closedFirst = Mutex<Bool?>(nil)
    let quitting = Mutex<Task<Void, Never>?>(nil)
    mac.change {
      $0.whileRestartStarts = {
        quitting.withLock {
          $0 = Task(executorPreference: quitter) { await atelier.prepareToQuit() }
        }
        let seen = DispatchSemaphore(value: 0)
        let watcher = Task(executorPreference: watching) {
          while !Task.isCancelled, !(await atelier.runner.workspace.isClosed) {
            try? await Task.sleep(for: .milliseconds(1))
          }
          seen.signal()
        }
        // Long, as only a quit that never closes Atelier first waits it out.
        closedFirst.withLock { $0 = seen.wait(timeout: .now() + 10) == .success }
        watcher.cancel()
      }
    }
    await withTaskExecutorPreference(looking) { await atelier.updates.check() }
    #expect(closedFirst.withLock { $0 } == true)
    let reply = await atelier.reply(to: Request(name: "quit"))
    #expect(reply.quitting == true)
    #expect(!reply.ok)
    await quitting.withLock { $0 }?.value
  }

  @Test func aQuitAskerRefusedAsBusyIsGivenAMomentToHearThatAtelierIsQuitting() async throws {
    let workspace = Workspace(mac: FakeMac.oneDisplay(), stateFolder: nil, patience: .short)
    // Nobody asked: nothing to wait for.
    var started = ContinuousClock.now
    await workspace.letQuitAskersHear()
    #expect(ContinuousClock.now - started < .milliseconds(300))
    let gate = AsyncStream.makeStream(of: Void.self)
    let begun = AsyncStream.makeStream(of: Void.self)
    let running = Task {
      try await workspace.run { _ throws(AtelierError) in
        begun.continuation.yield()
        for await _ in gate.stream { break }
        return .changed
      }
    }
    for await _ in begun.stream { break }
    await #expect(throws: AtelierError.busy) { try await workspace.close() }
    await workspace.beginClosing()
    gate.continuation.yield()
    _ = try await running.value
    await workspace.waitUntilIdle()
    // Refused as busy and not asked since: waited for, up to a limit.
    started = ContinuousClock.now
    await workspace.letQuitAskersHear(within: .milliseconds(300))
    #expect(ContinuousClock.now - started >= .milliseconds(250))
    // Once it has heard, at once.
    await #expect(throws: AtelierError.quitting) { try await workspace.close() }
    started = ContinuousClock.now
    await workspace.letQuitAskersHear()
    #expect(ContinuousClock.now - started < .milliseconds(300))
  }

  /// That the hook follows the reply is how `serve` is written, one line after
  /// the other; this shows the hook runs, and with what.
  @Test func theServerHandsEachRequestAndReplyToItsHook() async throws {
    let path = "/tmp/atelier-tests-\(UUID().uuidString.prefix(8))/atelier.sock"
    let after = Mutex<[String]>([])
    try Server.start(path: path) { request in
      Reply(ok: true, output: "reply to \(request.name)")
    } afterReply: { request, reply, delivered in
      after.withLock { $0.append("\(request.name): \(reply.output), delivered: \(delivered)") }
    }
    #expect(try await Request(name: "quit").sent(to: path).output == "reply to quit")
    #expect(await eventually { !after.withLock(\.isEmpty) })
    #expect(after.withLock { $0 } == ["quit: reply to quit, delivered: true"])
  }
}
