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

    init(_ answers: [Result<Reply, SocketError>], ends: Bool = true) {
      self.answers = Mutex(answers)
      self.ends = ends
    }

    /// Held while a restart runs; counted, to tell it is let go.
    final class Mark {
      let world: World
      init(_ world: World) {
        self.world = world
        world.held.withLock { $0 += 1 }
      }
      deinit { world.held.withLock { $0 -= 1 } }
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
          self.marked.withLock { $0.append(app.description) }
          return Mark(self)
        }, pause: {}, patience: 5, leaving: leaving)
    }

    var requests: [String] { sent.withLock { $0 } }
    var openedApps: [String] { opened.withLock { $0 } }
    var waited: [[Int32]] { waits.withLock { $0 } }
  }

  private typealias Answer = Result<Reply, SocketError>

  private let agreed = Answer.success(Reply(ok: true, output: "Atelier is quitting."))
  /// As an app that says which process will end.
  private let agreedAs = Answer.success(Reply(ok: true, output: "Atelier is quitting.", pid: 4242))
  private let busy = Answer.success(Reply(ok: false, output: "Busy.", busy: true))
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
    // Marked as under way for doctor meanwhile, and let go after.
    #expect(world.marked.withLock { $0 } == [Build.description])
    #expect(world.held.withLock { $0 } == 0)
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
    // never agreed to this one.
    let world = World([busy, gone, gone, app()])
    #expect(try world.restarting().run().contains("so it was left closed"))
    #expect(world.openedApps.isEmpty)
    #expect(try World([busy, busy, gone]).restarting().askToQuit() == .quitByAnother)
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

  @Test func aRestartUnderWayIsMarkedForAsLongAsItIsHeld() throws {
    let folder = FileManager.default.temporaryDirectory.appending(
      path: "atelier-marker-\(UUID().uuidString.prefix(8))")
    try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
    let path = folder.appending(path: "restart.lock").path
    #expect(RestartMarker.underWay(at: path) == nil)
    var marker = RestartMarker.hold(for: Self.installed, at: path)
    #expect(marker != nil)
    #expect(RestartMarker.underWay(at: path) == Self.installed)
    // Another restart meanwhile does not take it.
    #expect(RestartMarker.hold(for: Self.installed, at: path) == nil)
    marker = nil
    // The file stays, and says nothing once nobody holds it.
    #expect(FileManager.default.fileExists(atPath: path))
    #expect(RestartMarker.underWay(at: path) == nil)
    #expect(RestartMarker.hold(for: Self.installed, at: path) != nil)
  }
}
