import ArgumentParser
import Client
import Foundation

/// Private interface for the bundled Go CLI. Older running apps still start
/// the replacement helper with just "restart" after verifying its signature.
struct Support: ParsableCommand {
  static let configuration = CommandConfiguration(shouldDisplay: false)

  enum Action: String, ExpressibleByArgument { case report, quit, restart }
  @Argument var action: Action

  func run() throws {
    switch action {
    case .report:
      // The caller already checks the service and the server socket.
      print(encoded(SupportReport(Diagnosis.make(run: nil))))
    case .quit, .restart:
      print(encoded(Recovery.perform(action, using: .live)))
    }
  }
}

struct Recovery: Codable, Equatable {
  var outcome: String
  var message: String
  var code: String?

  static func perform(_ action: Support.Action, using app: Restarting) -> Recovery {
    do throws(Failure) {
      if action == .restart { return try app.restart() }
      guard action == .quit else {
        throw Failure(message: "Unknown recovery action.", code: "bad_request")
      }
      switch try app.askToQuit() {
      case .notRunning:
        throw Failure(message: SocketError.notRunning.description, code: "not_found")
      case .quitByAnother:
        return Recovery(outcome: "already_quitting", message: "Atelier was already quitting.")
      case .endedWhileBusy:
        return Recovery(outcome: "ended", message: "Atelier ended while a command was running.")
      case .agreed:
        return Recovery(outcome: "quitting", message: "Atelier is quitting.")
      }
    } catch {
      return Recovery(outcome: "failed", message: error.message, code: error.code)
    }
  }
}

/// Only the versions can travel to another machine. All the details about
/// permissions, paths, settings and work holding up an update stay local.
struct SupportReport: Encodable {
  struct Versions: Encodable {
    enum CodingKeys: String, CodingKey {
      case state, installed, running, update
      case restartPhase = "restart_phase"
      case restartingAs = "restarting_as"
    }
    var state: String
    var installed: AppBuild?
    var running: AppBuild?
    var update: String?
    var restartPhase: String?
    var restartingAs: AppBuild?
  }

  struct AppBuild: Encodable {
    var version: String
    var build: String
    var core: String?
  }

  struct Check: Encodable {
    var name: String
    var ok: Bool
    var detail: String
  }

  var versions: Versions
  var checks: [Check] = []

  init(_ d: Diagnosis) {
    versions = Versions(state: "unavailable")
    if let installed = d.installed {
      let matches = (installed.version, installed.build) == (Build.version, Build.number)
      versions.installed = AppBuild(
        version: installed.version, build: installed.build,
        core: matches && !d.core.isEmpty ? d.core : nil)
      check(
        "Installed app", matches,
        "\(installed.description) at \(installed.path)"
          + (matches ? "" : ". Helper build \(Build.description) differs. Reinstall Atelier.app."))
    } else {
      check("Installed app", false, "No installed build found. Reinstall Atelier.app.")
    }
    if let restart = d.restart {
      versions.restartPhase = restart.phase.rawValue
      versions.restartingAs = AppBuild(version: restart.app.version, build: restart.app.build)
      check("Restart", true, "\(restart.app.description), \(restart.phase.text)")
    }
    switch d.app {
    case .notRunning:
      versions.state = "not_running"
      check(
        "Running app", d.isRestartingAsThisBuild,
        d.isRestartingAsThisBuild
          ? "Opening the installed build." : "Not running. Open Atelier.app.")
    case .unreachable(let why):
      check("Running app", false, "Unavailable (\(why)). Quit and reopen Atelier.app.")
    case .running(let app):
      versions.state = "running"
      versions.running = AppBuild(version: app.version, build: app.build, core: app.core)
      let sameBuild = d.installed?.version == app.version && d.installed?.build == app.build
      let matches = d.installed?.isAt(app.path) == true && (sameBuild || d.isSwitchingToThisBuild)
      var advice = ""
      if !matches && app.update == nil && d.restart == nil {
        advice = ". Run atelier mac restart to use the installed build."
        versions.update = "pending"
      }
      check("Running app", matches, "\(app.version) (\(app.build)) at \(app.path)\(advice)")
      if let update = app.update {
        versions.update = update.inProgress ? "in_progress" : "stalled"
        check(
          "Update", update.inProgress,
          update.summary
            + (update.inProgress
              ? ""
              : " Check Update Installed in the Atelier menu. Reinstall Atelier.app if verification failed.")
        )
      }
      check(
        "Accessibility", app.hasAccessibility,
        app.hasAccessibility
          ? "Granted to Atelier.app."
          : "Missing. Enable Atelier in System Settings → Privacy & Security → Accessibility.")
      check("Login Items", !app.login.needsAttention, app.login.summary, app.login.advice)
      if let order = app.spaceOrder {
        check("Space order", !order.rearrangesByUse, order.summary, order.advice)
      } else {
        check(
          "Space order", false,
          "Unavailable. Turn off automatic Space rearranging in Mission Control.")
      }
      if let agent = app.server, d.installedAgent == nil {
        check("Server agent", !agent.needsAttention, agent.summary, agent.advice)
      }
      let problems = app.configurationProblems.map { "\($0.location): \($0.message)" }
      check(
        "Configuration", problems.isEmpty,
        (app.configurationFile ?? "Defaults")
          + (problems.isEmpty
            ? " (valid)"
            : ". \(problems.joined(separator: "; ")). Correct the file and reload from Atelier."))
    }
    if let file = d.installedAgent {
      let fix = d.installedAgentIsForeign ? "Move it aside" : "Run atelier server install"
      check(
        "Server agent", false,
        "\(file) holds the server label. \(fix), then run atelier mac restart.")
    }
    if versions.running == nil {
      for name in ["Accessibility", "Login Items", "Space order", "Configuration", "Update"] {
        check(
          name, d.isRestartingAsThisBuild,
          "Unavailable until Atelier.app answers. Run atelier doctor again after opening it.")
      }
    }
  }

  private mutating func check(_ name: String, _ ok: Bool, _ detail: String, _ advice: String? = nil)
  {
    checks.append(
      Check(
        name: name, ok: ok,
        detail: [detail, ok ? nil : advice].compactMap { $0 }.joined(separator: " ")
          .replacingOccurrences(of: "atelier-mac restart", with: "atelier mac restart")))
  }
}
