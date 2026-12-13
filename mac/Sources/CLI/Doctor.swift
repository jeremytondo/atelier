import Client
import Foundation

/// An Atelier.app on disk, as far as the helper can tell from outside.
struct InstalledApp: Equatable, Codable {
  var path: String
  var version: String
  var build: String

  var description: String { "\(version) (\(build))" }

  /// The app containing this helper, or
  /// else the one in an Applications folder. Nil when there is none.
  static func find(commandPath: String = Diagnosis.commandPath) -> InstalledApp? {
    let command = URL(filePath: commandPath).resolvingSymlinksInPath()
    // Atelier.app/Contents/Helpers/atelier-mac
    let enclosing = command.deletingLastPathComponent().deletingLastPathComponent()
      .deletingLastPathComponent()
    let candidates =
      (enclosing.pathExtension == "app" ? [enclosing] : [])
      + FileManager.default.urls(
        for: .applicationDirectory, in: [.localDomainMask, .userDomainMask]
      ).map { $0.appending(path: "Atelier.app") }
    return candidates.lazy.compactMap(read).first
  }

  /// Nil for anything that is not this Atelier. The command inside is what
  /// tells it from the app of the Hammerspoon version, which has the same
  /// name, the same identifier, and the same place in Applications.
  static func read(_ app: URL) -> InstalledApp? {
    guard
      FileManager.default.fileExists(
        atPath: app.appending(path: "Contents/Helpers/atelier-mac").path),
      let data = try? Data(contentsOf: app.appending(path: "Contents/Info.plist")),
      let plist = try? PropertyListSerialization.propertyList(from: data, format: nil)
        as? [String: Any],
      let version = plist["CFBundleShortVersionString"] as? String,
      let build = plist["CFBundleVersion"] as? String
    else { return nil }
    return InstalledApp(path: app.path, version: version, build: build)
  }

  /// True when `path` is this app, however either is reached.
  func isAt(_ path: String) -> Bool {
    URL(filePath: self.path).resolvingSymlinksInPath().path
      == URL(filePath: path).resolvingSymlinksInPath().path
  }
}

/// Local evidence for the Go doctor's checks. The core owns server probes.
struct Diagnosis: Equatable {
  enum App: Equatable {
    case running(AppReport)
    case notRunning
    /// Something is there and did not give a report; why, as far as is known.
    case unreachable(String)

    /// Asks whatever is at the socket for its report. `restart` asks the same
    /// way to tell when the app has gone and when it is back.
    static func ask(_ send: (Request) throws(SocketError) -> Reply) -> App {
      do {
        let reply = try send(Request(name: "doctor", json: true))
        guard reply.ok,
          let report = try? JSONDecoder().decode(AppReport.self, from: Data(reply.output.utf8))
        else { return .unreachable(reply.output) }
        return .running(report)
      } catch .notRunning {
        return .notRunning
      } catch {
        return .unreachable(error.description)
      }
    }
  }

  var installed: InstalledApp?
  var app: App
  /// The plist in ~/Library/LaunchAgents with the label of the app's agent,
  /// as `atelier server install` writes on a Mac without the app, when it is
  /// there. The app registers nothing while it is.
  var installedAgent: String? = nil
  /// True when `installedAgent` is not one `atelier server install` wrote,
  /// which install leaves alone.
  var installedAgentIsForeign = false
  /// The bundled Atelier Core version this build carries, as `Build.core`
  /// names it; empty for a build that carries none.
  var core: String = Build.core
  /// The `atelier mac restart` under way, as its marker says: the app it
  /// opens, and how far it has got. Nil when none is under way.
  var restart: RestartMarker.Record? = nil

  /// The helper's executable inside the app.
  static var commandPath: String {
    Bundle.main.executableURL?.path ?? CommandLine.arguments[0]
  }

  static func make() -> Diagnosis {
    let (app, underWay) = ask(
      { request throws(SocketError) in try request.send() },
      restart: { RestartMarker.underWay() }, pause: { usleep(50_000) })
    let installed = InstalledApp.find()
    let agent = FileManager.default.homeDirectoryForCurrentUser
      .appending(path: "Library/LaunchAgents/\(BundledServer.label).plist")
    // What `atelier server install` writes into each plist, to know it again.
    let contents = try? String(contentsOf: agent, encoding: .utf8)
    let foreign = contents.map { !$0.contains("Installed by `atelier server install`") } ?? false
    return Diagnosis(
      installed: installed, app: app,
      installedAgent: FileManager.default.fileExists(atPath: agent.path) ? agent.path : nil,
      installedAgentIsForeign: foreign, restart: underWay)
  }

  /// Asks the app, with the restart's marker read just before and just
  /// after. With no app to ask while a restart was under way, it asks again
  /// shortly, for up to a second and 20 times: the restart may have moved
  /// on meanwhile, as when the old app has just ended and its restart has
  /// not yet said so, or the new one has come up. An app that is there and
  /// answers is taken with the marker as it was after.
  static func ask(
    _ send: (Request) throws(SocketError) -> Reply, restart: () -> RestartMarker.Record?,
    pause: () -> Void
  ) -> (App, RestartMarker.Record?) {
    // By the clock too: an app that does not answer takes the socket's
    // whole timeout each time.
    let deadline = ContinuousClock.now + .seconds(1)
    var before = restart()
    var app = App.ask(send)
    var after = restart()
    for _ in 0..<20 where ContinuousClock.now < deadline {
      if case .running = app { break }
      // Neither app is there to ask: no problem only while one is opened.
      if after?.phase == .opening { break }
      // No restart under way, before or after: the app is simply not there.
      if before == nil && after == nil { break }
      pause()
      before = after
      app = App.ask(send)
      after = restart()
    }
    return (app, after)
  }

  /// The running app's word that it is finishing an update by itself, to
  /// this command's build, and has not waited past its limit: builds that
  /// differ meanwhile are expected, and pass. The target is the update's
  /// version and build, or, when it names none because only the server is
  /// left to reload, the running app's own.
  var isSwitchingToThisBuild: Bool {
    if isRestartingAsThisBuild { return true }
    guard case .running(let report) = app, let update = report.update, update.inProgress else {
      return false
    }
    let target = (update.version ?? report.version, update.build ?? report.build)
    return target == (Build.version, Build.number)
  }

  /// An `atelier mac restart` is under way, to this command's build, and
  /// has seen the old app end: it is opening this build, and for a moment
  /// there is no app, which is no problem. Not while it waits for the old
  /// app to end, which may hang, and is checked as it is.
  var isRestartingAsThisBuild: Bool { isRestarting(as: .opening) }

  /// An `atelier mac restart` to this command's build is under way, at `phase`.
  private func isRestarting(as phase: RestartMarker.Phase) -> Bool {
    guard let restart, restart.phase == phase else { return false }
    return (restart.app.version, restart.app.build) == (Build.version, Build.number)
  }
}
