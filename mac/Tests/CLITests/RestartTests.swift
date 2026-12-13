import Client
import Foundation
import Synchronization
import Testing

@testable import CLI

/// `atelier-mac quit` and `atelier-mac restart` against an app that is only described:
/// each test says how the app answers each request in turn, and what was
/// opened is recorded.
@Suite struct RestartTests {
  private static let installed = InstalledApp(
    path: "/Applications/Atelier.app", version: Build.version, build: Build.number)

  private final class World: Sendable {
    let answers: Mutex<[Result<Reply, SocketError>]>
    let sent = Mutex<[String]>([])
    let opened = Mutex<[String]>([])
    /// Each wait for a process to end, as pid and seconds.
    let waits = Mutex<[[Int32]]>([])
    /// Whether a process waited for ends in time.
    let ends: Bool
    /// The apps marked as being restarted to, and whether a mark is held.
    let marked = Mutex<[String]>([])
    let held = Mutex(0)
    /// Each phase the mark moved to, in order, with the requests sent by then.
    let phases = Mutex<[(RestartMarker.Phase, Int)]>([])
    /// Another restart holds the marker, at this.
    let other: RestartMarker.Record??

    init(
      _ answers: [Result<Reply, SocketError>], ends: Bool = true,
      other: RestartMarker.Record?? = nil
    ) {
      self.answers = Mutex(answers)
      self.ends = ends
      self.other = other
    }

    /// Held while a restart runs; counted, to tell it is let go.
    final class Mark: RestartMark {
      let world: World
      init(_ world: World) {
        self.world = world
        world.held.withLock { $0 += 1 }
      }
      deinit { world.held.withLock { $0 -= 1 } }

      func move(to phase: RestartMarker.Phase) {
        let sent = world.requests.count
        world.phases.withLock { $0.append((phase, sent)) }
      }
    }

    /// The last answer repeats, so a state that lasts needs saying once.
    func send(_ request: Request) throws(SocketError) -> Reply {
      sent.withLock { $0.append(request.name) }
      return try answers.withLock { $0.count > 1 ? $0.removeFirst() : $0[0] }.get()
    }

    func restarting(
      installed: InstalledApp? = RestartTests.installed, opens: Bool = true, leaving: Int = 600
    ) -> Restarting {
      Restarting(
        send: { request throws(SocketError) in try self.send(request) },
        installedApp: { installed },
        open: { path in
          // The restart's mark is held until the app is back.
          #expect(self.held.withLock { $0 } == 1)
          self.opened.withLock { $0.append(path) }
          return opens
        },
        waitForExit: { pid, seconds in
          self.waits.withLock { $0.append([pid, Int32(seconds)]) }
          return self.ends
        },
        mark: { app in
          if let other = self.other { return .heldByAnother(other) }
          self.marked.withLock { $0.append(app.description) }
          return .held(Mark(self))
        }, pause: {}, patience: 5, leaving: leaving)
    }

    var requests: [String] { sent.withLock { $0 } }
    var openedApps: [String] { opened.withLock { $0 } }
    var waited: [[Int32]] { waits.withLock { $0 } }
    var moves: [RestartMarker.Phase] { phases.withLock { $0.map(\.0) } }
  }

  private typealias Answer = Result<Reply, SocketError>

  private let agreed = Answer.success(Reply(ok: true, output: "Atelier is quitting."))
  /// As an app that says which process will end.
  private let agreedAs = Answer.success(Reply(ok: true, output: "Atelier is quitting.", pid: 4242))
  /// As an app too old to say why it is busy.
  private let busy = Answer.success(Reply(ok: false, output: "Busy.", busy: true))
  /// As an app that says: a command is running.
  private let commandRunning = Answer.success(
    Reply(ok: false, output: "Busy.", busy: true, quitting: false))
  /// As an app that says: it is quitting already.
  private let quitting = Answer.success(
    Reply(ok: false, output: "Quitting.", busy: true, quitting: true))
  private let gone = Answer.failure(.notRunning)

  /// A running app's answer to `doctor`.
  private func app(
    build: String = Build.number, path: String = "/Applications/Atelier.app"
  ) -> Answer {
    let report = AppReport(
      version: Build.version, build: build, path: path, hasAccessibility: true,
      login: AppReport.Login(
        status: "enabled", needsAttention: false, summary: "Atelier opens at login.", advice: nil),
      configurationFile: nil, configurationProblems: [])
    return .success(
      Reply(ok: true, output: String(decoding: try! JSONEncoder().encode(report), as: UTF8.self)))
  }

  private func failure(_ body: () throws -> some Any) -> String? {
    #expect(throws: Failure.self) { _ = try body() }?.description
  }

  @Test func supportReportsOutcomesWithoutReplayingAQuit() throws {
    for action in ["report", "quit", "restart"] {
      let command = try #require(AtelierCommand.parseAsRoot(["support", action]) as? Support)
      #expect(command.action.rawValue == action)
    }
    #expect(try AtelierCommand.parseAsRoot(["restart"]) is Restart)
    let closing = World([quitting, agreed])
    #expect(Recovery.perform(.restart, using: closing.restarting()).outcome == "already_quitting")
    #expect(closing.requests == ["quit"])
    #expect(closing.openedApps.isEmpty)
    #expect(Recovery.perform(.quit, using: World([gone]).restarting()).code == "not_found")
    #expect(Recovery.perform(.restart, using: World([gone]).restarting()).outcome == "not_running")
    #expect(Recovery.perform(.quit, using: World([busy]).restarting()).code == "timeout")
    #expect(
      Recovery.perform(.quit, using: World([busy, agreedAs]).restarting()).outcome == "quitting")
  }

  @Test func refuseAnUntrustedReplacementBeforeQuitAndAgainBeforeOpening() {
    for failAt in [1, 2] {
      let world = World([agreedAs, app()])
      var restart = world.restarting()
      var checks = 0
      restart.verify = { _ in
        checks += 1
        return checks == failAt ? "invalid signature" : nil
      }
      let result = Recovery.perform(.restart, using: restart)
      #expect(result.code == "refused")
      #expect(result.message.contains("invalid signature"))
      #expect(world.requests == (failAt == 1 ? [] : ["quit"]))
      #expect(world.openedApps.isEmpty)
    }
  }

  @Test func aLostSocketDoesNotOverrideTheSingleInstanceLock() throws {
    let path = try folder().appending(path: "atelier.sock.lock").path
    let lock = open(path, O_RDWR | O_CREAT, 0o600)
    try #require(lock >= 0)
    defer { close(lock) }
    try #require(flock(lock, LOCK_EX | LOCK_NB) == 0)
    let world = World([agreed, gone, app()])
    var restart = world.restarting()
    restart.instanceReleased = { RestartMarker.instanceReleased(at: path) }
    #expect(Recovery.perform(.restart, using: restart).code == "timeout")
    #expect(world.openedApps.isEmpty)
    #expect(flock(lock, LOCK_UN) == 0)
    #expect(RestartMarker.instanceReleased(at: path))
  }

  @Test func anAtelierThatWasClosedStaysClosed() throws {
    let world = World([gone])
    #expect(
      try world.restarting().run() == "Atelier is not running, so there is nothing to restart.")
    #expect(world.openedApps.isEmpty)
    #expect(world.requests == ["quit"])
  }

  @Test func aRunningAtelierQuitsAndComesBackAsTheInstalledBuild() throws {
    let world = World([agreed, app(), gone, app()])
    #expect(try world.restarting().run() == "Atelier restarted as build \(Build.description).")
    #expect(world.openedApps == ["/Applications/Atelier.app"])
    // Opened only once the old one had stopped answering.
    #expect(world.requests == ["quit", "doctor", "doctor", "doctor"])
    // Marked as under way for doctor meanwhile, and let go after: as
    // opening only once the old one had stopped answering.
    #expect(world.marked.withLock { $0 } == [Build.description])
    #expect(world.phases.withLock { $0.map(\.1) } == [3])
    #expect(world.moves == [.opening])
    #expect(world.held.withLock { $0 } == 0)
  }

  @Test func theMarkSaysOpeningOnlyOnceTheOldProcessHasEnded() throws {
    let ended = World([agreedAs, app()])
    #expect(try ended.restarting().run().hasPrefix("Atelier restarted"))
    #expect(ended.moves == [.opening])
    // Still running at the end of the wait: never said to be opening, so
    // doctor goes on checking the app that hangs.
    let hung = World([agreedAs], ends: false)
    #expect(failure { try hung.restarting().run() }?.contains("still running") == true)
    #expect(hung.moves.isEmpty)
  }

  @Test func aSecondRestartLeavesTheOneUnderWayToIt() {
    let record = RestartMarker.Record(app: Self.installed, phase: .quitting)
    let world = World([agreed, gone, app()], other: .some(record))
    let message = failure { try world.restarting().run() }
    #expect(
      message
        == "Another atelier mac restart is under way as \(Build.description), waiting for the running Atelier to quit, so Atelier was left to it. Run atelier doctor to see how it stands."
    )
    // The app was not asked anything, so the first restart's quit stands.
    #expect(world.requests.isEmpty)
    #expect(world.openedApps.isEmpty)
    // One that has not yet said what it is at, all the same.
    let unsaid = World([agreed], other: .some(nil))
    let unsaidMessage = failure { try unsaid.restarting().run() }
    #expect(unsaidMessage?.hasPrefix("Another atelier mac restart is under way, so") == true)
  }

  @Test func withNoMarkerToBeHadTheRestartGoesOn() throws {
    let world = World([agreed, gone, app()])
    var restarting = world.restarting()
    restarting.mark = { _ in .unavailable }
    restarting.open = { path in
      world.opened.withLock { $0.append(path) }
      return true
    }
    #expect(try restarting.run().hasPrefix("Atelier restarted"))
    #expect(world.openedApps == ["/Applications/Atelier.app"])
  }

  @Test func anAppThatSaysWhichProcessEndsIsWaitedForByIt() throws {
    let world = World([agreedAs, app()])
    #expect(try world.restarting().run().hasPrefix("Atelier restarted"))
    // Its process, for ten minutes, rather than its socket.
    #expect(world.waited == [[4242, 600]])
    #expect(world.requests == ["quit", "doctor"])
    #expect(world.openedApps == ["/Applications/Atelier.app"])
  }

  @Test func anAppSlowToGoIsWaitedForAndStillOpenedAgain() throws {
    // Far past the waits for a command and for coming back.
    let world = World([agreed] + Array(repeating: app(), count: 40) + [gone, app()])
    #expect(try world.restarting().run().hasPrefix("Atelier restarted"))
    #expect(world.openedApps == ["/Applications/Atelier.app"])
  }

  @Test func aCommandInProgressIsWaitedForNotCutShort() throws {
    let world = World([busy, busy, agreed, gone, app()])
    #expect(try world.restarting().run().hasPrefix("Atelier restarted"))
    #expect(world.requests.prefix(3) == ["quit", "quit", "quit"])
  }

  @Test func anAtelierThatStaysBusyIsLeftRunning() {
    let world = World([busy])
    #expect(failure { try world.restarting().run() }?.contains("stayed busy") == true)
    #expect(world.openedApps.isEmpty)
  }

  @Test func aRefusalThatIsNotBusyIsSaidAtOnceNotRetried() {
    // As from an Atelier too old to know the request.
    let world = World([.success(Reply(ok: false, output: "Atelier has no request quit."))])
    #expect(
      failure { try world.restarting().run() }
        == "Atelier would not quit: Atelier has no request quit.")
    #expect(world.requests == ["quit"])
    #expect(world.openedApps.isEmpty)
  }

  @Test func anAtelierQuitByAnotherRoadWhileBusyStaysClosed() throws {
    // As the person's own Quit, which the app finishes before it goes: it
    // never agreed to this one, and said it was quitting.
    let world = World([commandRunning, quitting, gone, gone, app()])
    #expect(try world.restarting().run().contains("so it was left closed"))
    #expect(world.openedApps.isEmpty)
    #expect(world.moves.isEmpty)
    #expect(try World([quitting, commandRunning, gone]).restarting().askToQuit() == .quitByAnother)
    // An app too old to say why it is busy is taken as quit by another, as
    // before.
    #expect(try World([busy, busy, gone]).restarting().askToQuit() == .quitByAnother)
    #expect(try World([busy, gone, app()]).restarting().run().contains("so it was left closed"))
  }

  @Test func anAtelierThatEndsWhileOnlyBusyIsOpenedAgain() throws {
    // It said only that a command was running, and then was gone: it ended
    // by itself, as by a crash, and nobody meant it to stay closed.
    #expect(
      try World([commandRunning, commandRunning, gone]).restarting().askToQuit()
        == .endedWhileBusy)
    let world = World([commandRunning, gone, app()])
    #expect(try world.restarting().run() == "Atelier restarted as build \(Build.description).")
    #expect(world.openedApps == ["/Applications/Atelier.app"])
    #expect(world.moves == [.opening])
  }

  @Test func anAtelierThatWillNotGoIsNotOpenedASecondTime() {
    let world = World([agreed, app()])
    #expect(
      failure { try world.restarting(leaving: 1).run() }
        == "Atelier agreed to quit and was still running 1 seconds later. It was not reopened.")
    #expect(world.openedApps.isEmpty)
    let byProcess = World([agreedAs], ends: false)
    #expect(
      failure { try byProcess.restarting().run() }?.contains("still running 10 minutes later")
        == true)
    #expect(byProcess.openedApps.isEmpty)
  }

  @Test func failuresToOpenAndToComeBackAreSaidAsTheyAre() {
    let refused = World([agreed, gone])
    #expect(
      failure { try refused.restarting(opens: false).run() }?.contains("macOS would not open")
        == true)
    let silent = World([agreed, gone])
    #expect(failure { try silent.restarting().run() }?.contains("not answering properly") == true)
    #expect(silent.openedApps == ["/Applications/Atelier.app"])
    // Something answers, and not with a report: that is not a restart either.
    let garbled = World([agreed, gone, .success(Reply(ok: true, output: "{}"))])
    #expect(failure { try garbled.restarting().run() }?.contains("not answering properly") == true)
  }

  @Test func anotherBuildOrAnotherAppAnsweringIsNotCalledARestart() {
    let otherBuild = World([agreed, gone, app(build: "older")])
    #expect(
      failure { try otherBuild.restarting().run() }?.contains("what is running now is build")
        == true)
    let otherApp = World([agreed, gone, app(path: "/Users/someone/dev/Atelier.app")])
    #expect(
      failure { try otherApp.restarting().run() }?.contains("/Users/someone/dev/Atelier.app")
        == true)
  }

  @Test func withNoInstalledAppARunningAtelierIsLeftRunning() {
    let world = World([app()])
    #expect(
      failure { try world.restarting(installed: nil).run() }?.contains("was left running") == true)
    // It was never asked to quit.
    #expect(!world.requests.contains("quit"))
    #expect(world.openedApps.isEmpty)
  }

  @Test func withNoInstalledAppAndNothingRunningThereIsNothingToRestart() throws {
    let world = World([gone])
    #expect(
      try world.restarting(installed: nil).run()
        == "Atelier is not running, so there is nothing to restart.")
    #expect(!world.requests.contains("quit"))
  }

  @Test func quitWaitsOutACommandAndSaysWhenNothingWasRunning() throws {
    let waiting = World([busy, agreedAs])
    #expect(try waiting.restarting().askToQuit() == .agreed(pid: 4242))
    #expect(waiting.requests == ["quit", "quit"])
    #expect(try World([gone]).restarting().askToQuit() == .notRunning)
  }

  @Test func theWaitForAProcessEndsWhenItDoes() throws {
    #expect(Restarting.waitForExit(Int32.max - 1, seconds: 5))
    let sleeper = Process()
    sleeper.executableURL = URL(filePath: "/bin/sleep")
    sleeper.arguments = ["30"]
    try sleeper.run()
    defer { sleeper.terminate() }
    let started = ContinuousClock.now
    #expect(!Restarting.waitForExit(sleeper.processIdentifier, seconds: 1))
    #expect(ContinuousClock.now - started >= .milliseconds(900))
    let quick = Process()
    quick.executableURL = URL(filePath: "/bin/sleep")
    quick.arguments = ["0.2"]
    try quick.run()
    #expect(Restarting.waitForExit(quick.processIdentifier, seconds: 10))
    #expect(ContinuousClock.now - started < .seconds(8))
  }

  private func folder() throws -> URL {
    let folder = FileManager.default.temporaryDirectory.appending(
      path: "atelier-marker-\(UUID().uuidString.prefix(8))")
    try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
    return folder
  }

  private func held(_ taking: RestartMarker.Taking) -> RestartMarker? {
    if case .held(let marker) = taking { return marker }
    return nil
  }

  @Test func aRestartUnderWayIsMarkedForAsLongAsItIsHeld() throws {
    let path = try folder().appending(path: "restart.lock").path
    #expect(RestartMarker.underWay(at: path) == nil)
    var marker = held(RestartMarker.hold(for: Self.installed, at: path))
    #expect(marker != nil)
    let quitting = RestartMarker.Record(app: Self.installed, phase: .quitting)
    #expect(RestartMarker.underWay(at: path) == quitting)
    // Another restart meanwhile does not take it, and is told what holds it.
    guard case .heldByAnother(let other) = RestartMarker.hold(for: Self.installed, at: path) else {
      Issue.record("another restart took the marker")
      return
    }
    #expect(other == quitting)
    // Moved on once the old app has ended.
    marker?.move(to: .opening)
    #expect(RestartMarker.underWay(at: path)?.phase == .opening)
    marker = nil
    // The file stays, and says nothing once nobody holds it.
    #expect(FileManager.default.fileExists(atPath: path))
    #expect(RestartMarker.underWay(at: path) == nil)
    #expect(held(RestartMarker.hold(for: Self.installed, at: path)) != nil)
  }

  @Test func theMarkerIsNeverEmptiedOrLeftWithAnOlderRecordsTail() throws {
    let path = try folder().appending(path: "restart.lock").path
    // A longer record left by an earlier restart.
    let long = InstalledApp(
      path: "/Applications/" + String(repeating: "x", count: 300) + "/Atelier.app",
      version: "9.9.9", build: "999")
    _ = held(RestartMarker.hold(for: long, at: path))
    let size = try FileManager.default.attributesOfItem(atPath: path)[.size] as? Int ?? 0
    let marker = held(RestartMarker.hold(for: Self.installed, at: path))
    #expect(marker != nil)
    // Written over in place, padded, never shortened: read whole, it is the
    // new record, at every step.
    #expect(try FileManager.default.attributesOfItem(atPath: path)[.size] as? Int == size)
    #expect(RestartMarker.underWay(at: path)?.app == Self.installed)
    marker?.move(to: .opening)
    #expect(RestartMarker.underWay(at: path) == .init(app: Self.installed, phase: .opening))
    withExtendedLifetime(marker) {}
  }

  @Test func aMarkerThatIsALinkOrNotAFileIsNeitherFollowedNorTrusted() throws {
    let folder = try folder()
    let target = folder.appending(path: "elsewhere")
    try Data("keep".utf8).write(to: target)
    let link = folder.appending(path: "restart.lock").path
    try FileManager.default.createSymbolicLink(atPath: link, withDestinationPath: target.path)
    guard case .unavailable = RestartMarker.hold(for: Self.installed, at: link) else {
      Issue.record("a link was followed")
      return
    }
    #expect(try String(contentsOf: target, encoding: .utf8) == "keep")
    #expect(RestartMarker.underWay(at: link) == nil)
    // A folder where the file should be.
    let notAFile = folder.appending(path: "folder.lock")
    try FileManager.default.createDirectory(at: notAFile, withIntermediateDirectories: true)
    guard case .unavailable = RestartMarker.hold(for: Self.installed, at: notAFile.path) else {
      Issue.record("a folder was taken for the marker")
      return
    }
    // A folder that is a link to one, as one planted where Atelier's is.
    let linked = folder.appending(path: "linked")
    try FileManager.default.createSymbolicLink(
      atPath: linked.path, withDestinationPath: folder.path)
    guard
      case .unavailable = RestartMarker.hold(
        for: Self.installed, at: linked.appending(path: "other.lock").path)
    else {
      Issue.record("a linked folder was used")
      return
    }
    #expect(!FileManager.default.fileExists(atPath: folder.appending(path: "other.lock").path))
  }
}
