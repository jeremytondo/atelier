import ArgumentParser
import Client
import Foundation

/// Quitting and restarting the app from outside it. `atelier-mac restart` is for
/// an Atelier still running the build from before an update, which
/// `atelier-mac doctor` points out: it comes back as the installed build, and an
/// Atelier that was closed stays closed, as does one that quit by another
/// road while it was being asked to. One that ended while busy with a
/// command, without saying it was quitting, as by a crash, is opened again.
/// One restart runs at a time. What these touch is handed in, so they can
/// be tried without an app.
struct Restarting {
  var send: (Request) throws(SocketError) -> Reply
  /// The installed app; nil when there is none.
  var installedApp: () -> InstalledApp?
  /// Opens the app at a path. False when macOS would not.
  var open: (String) -> Bool
  /// Check again after the old process exits. The bundle can change while waiting.
  var verify: (InstalledApp) -> String? = { _ in nil }
  /// A closed socket alone does not prove that an older app without a
  /// reported PID has released its single-instance lock.
  var instanceReleased: () -> Bool = { true }
  /// Waits for the process with this pid to end, for at most so many
  /// seconds; false when it was still running then.
  var waitForExit: (pid_t, Int) -> Bool = { Restarting.waitForExit($0, seconds: $1) }
  /// Marks a restart to the app as under way, for doctor and any other
  /// restart, until the marker is let go: held, held by another restart
  /// already, or not to be had here.
  var mark: (InstalledApp) -> Marking = { _ in .unavailable }
  var pause: () -> Void = { usleep(100_000) }
  /// How many pauses each wait lasts: for a running command, and for the
  /// app to come back.
  var patience = 100
  /// How long, in seconds, an app that agreed to quit is given to end. It
  /// ends once whatever it was doing is put away, which is quick, but it is
  /// never cut short, and it must be gone before the installed app can open.
  var leaving = 600

  /// How taking the restart's marker came out.
  enum Marking {
    case held(any RestartMark)
    /// Another restart is under way, at this, when it says.
    case heldByAnother(RestartMarker.Record?)
    /// There is no marker to be had here, so doctor is not told.
    case unavailable
  }

  /// How asking the app to quit came out.
  enum Asked: Equatable {
    /// It agreed, and ends shortly: the process to wait for, when it said.
    case agreed(pid: pid_t?)
    /// No Atelier was running.
    case notRunning
    /// It was already quitting: another quit, as the person's own, came first. An
    /// older app, which does not say why it is busy, is taken this way too.
    case quitByAnother
    /// It was running, busy with a command, and went without agreeing to
    /// this quit or saying it was quitting: it ended by itself, as by a
    /// crash, and is opened again.
    case endedWhileBusy
  }

  /// Asks the app to quit, asking again while it is only busy with a command,
  /// which is never cut short. Never ask again once another quit has won.
  func askToQuit() throws(Failure) -> Asked {
    // Whether it was refused as busy, and why when it said.
    var wasRunning = false
    var saidWhy = true
    for _ in 0..<patience {
      let reply: Reply
      do {
        reply = try send(Request(name: "quit"))
      } catch .notRunning {
        guard wasRunning else { return .notRunning }
        return saidWhy ? .endedWhileBusy : .quitByAnother
      } catch {
        throw Failure(message: "Atelier could not be asked to quit: \(error.description)")
      }
      if reply.ok { return .agreed(pid: reply.pid) }
      // Anything but busy will not change by asking again: an older Atelier
      // that does not know the request, for one.
      guard reply.busy == true else {
        throw Failure(message: "Atelier would not quit: \(reply.output)")
      }
      wasRunning = true
      if reply.quitting == true { return .quitByAnother }
      if reply.quitting == nil { saidWhy = false }
      pause()
    }
    throw Failure(
      message: "Atelier stayed busy. Wait for the command to finish and try again.", code: "timeout"
    )
  }

  /// What to tell the person. Throws when the app is left in doubt.
  func run() throws(Failure) -> String { try restart().message }

  func restart() throws(Failure) -> Recovery {
    let nothing = Recovery(
      outcome: "not_running", message: "Atelier is not running, so there is nothing to restart.")
    // Looked for first: with no app to open, quitting would only take Atelier away.
    guard let app = installedApp() else {
      if Diagnosis.App.ask(send) == .notRunning { return nothing }
      throw Failure(
        message: "No installed Atelier.app was found to open again, so Atelier was left running.",
        code: "not_found")
    }
    let marker: (any RestartMark)?
    switch mark(app) {
    case .held(let held): marker = held
    case .heldByAnother(let other):
      // Two at once would each take the other's quit for another road's.
      let which = other.map { " as \($0.app.description), \($0.phase.text)" } ?? ""
      throw Failure(
        message:
          "Another atelier mac restart is under way\(which), so Atelier was left to it. Run atelier doctor to see how it stands.",
        code: "refused"
      )
    case .unavailable: marker = nil
    }
    defer { withExtendedLifetime(marker) {} }
    if let problem = verify(app) {
      throw Failure(
        message: "Cannot restart Atelier: \(problem). Reinstall Atelier.app.", code: "refused")
    }
    switch try askToQuit() {
    case .notRunning: return nothing
    case .quitByAnother:
      // Whoever quit it meant it to stay closed.
      return Recovery(
        outcome: "already_quitting", message: "Atelier was already quitting, so it was left closed."
      )
    case .endedWhileBusy:
      // Nobody meant it to close: as the restart would have.
      break
    case .agreed(let pid):
      guard hasEnded(pid) else {
        let later = leaving % 60 == 0 ? "\(leaving / 60) minutes" : "\(leaving) seconds"
        throw Failure(
          message:
            "Atelier agreed to quit and was still running \(later) later. It was not reopened.",
          code: "timeout")
      }
    }
    guard wait(until: instanceReleased) else {
      throw Failure(
        message: "Atelier still holds the app lock. Check atelier doctor before retrying.",
        code: "timeout")
    }
    // The old app has ended: only now is there no app to ask, as doctor is told.
    marker?.move(to: .opening)
    if let problem = verify(app) {
      throw Failure(
        message:
          "Atelier quit, but the replacement could not be verified: \(problem). Reinstall Atelier.app before opening it.",
        code: "refused")
    }
    guard open(app.path) else {
      throw Failure(
        message: "Atelier quit, but macOS would not open \(app.path). Open it yourself.")
    }
    var answer = Diagnosis.App.notRunning
    guard
      wait(until: {
        answer = Diagnosis.App.ask(send)
        if case .running = answer { return true }
        return false
      }), case .running(let report) = answer
    else {
      throw Failure(
        message: "Atelier quit and \(app.path) was opened, but it is not answering properly yet.",
        code: "timeout")
    }
    // Another Atelier may have got in first; then the one opened gave way to it.
    guard report.version == app.version, report.build == app.build, app.isAt(report.path) else {
      throw Failure(
        message:
          "Atelier quit, but what is running now is build \(report.version) (\(report.build)) at \(report.path), not the installed \(app.description) at \(app.path)."
      )
    }
    return Recovery(outcome: "restarted", message: "Atelier restarted as build \(app.description).")
  }

  /// Whether the app that agreed to quit has ended, within `leaving`: its
  /// process, when it said which; otherwise, as from an older app, its
  /// socket no longer answering.
  private func hasEnded(_ pid: pid_t?) -> Bool {
    if let pid { return waitForExit(pid, leaving) }
    let pauses = leaving * 10
    for _ in 0..<pauses {
      if Diagnosis.App.ask(send) == .notRunning { return true }
      pause()
    }
    return Diagnosis.App.ask(send) == .notRunning
  }

  private func wait(until condition: () -> Bool) -> Bool {
    for _ in 0..<patience {
      if condition() { return true }
      pause()
    }
    return condition()
  }

  /// Waits for any process, not only a child, to end: true once it has, or
  /// when there is none by that pid; false when it still runs after
  /// `seconds`.
  static func waitForExit(_ pid: pid_t, seconds: Int) -> Bool {
    let deadline = ContinuousClock.now + .seconds(seconds)
    let queue = kqueue()
    defer { if queue >= 0 { close(queue) } }
    if queue >= 0 {
      var change = kevent(
        ident: UInt(pid), filter: Int16(EVFILT_PROC), flags: UInt16(EV_ADD | EV_ONESHOT),
        fflags: NOTE_EXIT, data: 0, udata: nil)
      var event = kevent()
      while true {
        let left = max(.zero, deadline - ContinuousClock.now).components
        var timeout = timespec(
          tv_sec: Int(left.seconds), tv_nsec: Int(left.attoseconds / 1_000_000_000))
        let count = kevent(queue, &change, 1, &event, 1, &timeout)
        if count < 0 && errno == EINTR { continue }
        // Registering fails with ESRCH when it has ended already.
        if count < 0 { return errno == ESRCH ? true : hasEnded(pid, by: deadline) }
        if count == 0 { return false }
        guard event.flags & UInt16(EV_ERROR) != 0 else { return true }
        return event.data == Int(ESRCH) ? true : hasEnded(pid, by: deadline)
      }
    }
    return hasEnded(pid, by: deadline)
  }

  /// Without kqueue's word: whether `pid` is gone by `deadline`, asked every
  /// tenth of a second.
  private static func hasEnded(_ pid: pid_t, by deadline: ContinuousClock.Instant) -> Bool {
    while true {
      if kill(pid, 0) != 0 && errno == ESRCH { return true }
      guard ContinuousClock.now < deadline else { return false }
      usleep(100_000)
    }
  }
}

extension Restarting {
  /// Against the real app and the real Mac.
  static var live: Restarting {
    Restarting(
      send: { request throws(SocketError) in try request.send() },
      installedApp: { InstalledApp.find() },
      open: { path in
        let process = Process()
        process.executableURL = URL(filePath: "/usr/bin/open")
        process.arguments = [path]
        process.standardInput = FileHandle.nullDevice
        process.standardOutput = FileHandle.nullDevice
        process.standardError = FileHandle.nullDevice
        guard (try? process.run()) != nil else { return false }
        process.waitUntilExit()
        return process.terminationStatus == 0
      },
      verify: { app in
        let url = URL(filePath: app.path)
        guard InstalledApp.read(url) == app else { return "the installed build changed" }
        guard !Build.team.isEmpty else { return nil }
        return InstalledBuild.signingProblem(url, team: Build.team)?.text
      },
      instanceReleased: { RestartMarker.instanceReleased() },
      mark: { app in
        switch RestartMarker.hold(for: app) {
        case .held(let marker): .held(marker)
        case .heldByAnother(let other): .heldByAnother(other)
        case .unavailable: .unavailable
        }
      })
  }
}

struct Quit: ParsableCommand {
  static let configuration = CommandConfiguration(
    abstract: "Quit the running app, once any command in progress is done.")

  func run() throws {
    switch try Restarting.live.askToQuit() {
    case .notRunning: throw Failure(message: SocketError.notRunning.description)
    case .endedWhileBusy: print("Atelier ended while a command was running.")
    case .agreed, .quitByAnother: print("Atelier is quitting.")
    }
  }
}

struct Restart: ParsableCommand {
  static let configuration = CommandConfiguration(
    abstract: "Quit the running app and open the installed one. Nothing when it is not running.",
    discussion: """
      For an Atelier still running the build from before an update, which atelier-mac doctor \
      points out. It is called a restart only when what answers afterwards is the installed \
      build at the installed place.
      """)

  func run() throws {
    print(try Restarting.live.run())
  }
}
