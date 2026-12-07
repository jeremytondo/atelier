import Client
import Foundation
import MacOS
import Testing

@testable import AtelierKit

/// The Atelier server the installed app runs from inside itself: asked of
/// macOS when the app opens, never against another agent with its label,
/// and restarted once when it is another build.
@Suite struct ServerAgentTests {
  /// An installed app that carries the agent, which macOS has as `status`.
  private func installedMac(_ status: LoginItemStatus = .notRegistered) -> FakeMac {
    let mac = FakeMac()
    mac.change {
      $0.isInstalled = true
      $0.serverAgentStatus = status
    }
    return mac
  }

  private let carried = LoadedServerAgent(definition: FakeMac.carriedServerAgent, pid: 4242)

  /// The bundled server's version that goes with this build.
  private var matching: String { "v\(Build.version)-dev.\(Build.number)" }

  @Test func anInstalledAppAsksMacOSToRunItsServer() {
    let mac = installedMac()
    let agent = ServerAgent(mac: mac)
    agent.begin()
    #expect(mac.requests == ["register server agent"])
    #expect(agent.status().kind == .enabled)
    #expect(!agent.status().needsAttention)
  }

  @Test func aServerLaunchdRunsIsLeftBeAndOneItLostIsLoadedAgain() {
    let running = installedMac(.enabled)
    running.change { $0.loadedServerAgent = carried }
    ServerAgent(mac: running).begin()
    #expect(running.requests.isEmpty)
    // As after Homebrew took it out of launchd for an upgrade.
    let lost = installedMac(.enabled)
    ServerAgent(mac: lost).begin()
    #expect(lost.requests == ["register server agent again"])
    #expect(lost.loadedServerAgent() == carried)
  }

  @Test func anAgentSwitchedOffInLoginItemsStaysOff() {
    let mac = installedMac(.requiresApproval)
    let agent = ServerAgent(mac: mac)
    agent.begin()
    #expect(mac.requests.isEmpty)
    let status = agent.status()
    #expect(status.kind == .requiresApproval)
    #expect(status.needsAttention)
    #expect(status.advice?.contains("Login Items") == true)
  }

  @Test func theAgentAnEarlierInstallWroteIsNeverCompetedWith() {
    let mac = installedMac()
    let handWritten = "/Users/someone/Library/LaunchAgents/dev.atelier.server.plist"
    mac.change {
      $0.handWrittenServerAgent = handWritten
      $0.loadedServerAgent = LoadedServerAgent(definition: handWritten, pid: 77)
    }
    let agent = ServerAgent(mac: mac)
    agent.begin()
    #expect(!agent.connected(version: "v0.0.1"))
    #expect(mac.requests.isEmpty)
    let status = agent.status()
    #expect(status.kind == .conflict)
    #expect(status.summary.hasPrefix(handWritten))
    #expect(status.advice?.contains("atelier server uninstall --no-serve") == true)
  }

  @Test func aBuildThatCarriesNoServerOrIsNotInstalledAsksNothing() {
    let development = FakeMac()
    development.change { $0.isInstalled = true }
    let none = ServerAgent(mac: development)
    none.begin()
    #expect(!none.connected(version: "v0.0.1"))
    #expect(none.status().kind == .notCarried)
    #expect(!none.status().needsAttention)
    let elsewhere = FakeMac()
    elsewhere.change { $0.serverAgentStatus = .notRegistered }
    ServerAgent(mac: elsewhere).begin()
    #expect(development.requests.isEmpty)
    #expect(elsewhere.requests.isEmpty)
  }

  @Test func aRefusalIsReportedUntilMacOSHasTheAgent() {
    let mac = installedMac()
    mac.change { $0.serverAgentRefusal = "Operation not permitted" }
    let agent = ServerAgent(mac: mac)
    agent.begin()
    #expect(agent.status().kind == .notRegistered)
    #expect(agent.status().summary.contains("Operation not permitted"))
    mac.change {
      $0.serverAgentStatus = .enabled
      $0.loadedServerAgent = carried
    }
    #expect(agent.status().kind == .enabled)
  }

  @Test func aServerRunFromAnotherAppIsNamed() {
    let mac = installedMac(.enabled)
    let other = "/Users/someone/Applications/Atelier.app/Contents/Library/LaunchAgents/dev.atelier.server.plist"
    mac.change { $0.loadedServerAgent = LoadedServerAgent(definition: other, pid: 9) }
    let agent = ServerAgent(mac: mac)
    agent.begin()
    #expect(mac.requests.isEmpty)
    #expect(agent.status().kind == .elsewhere)
    #expect(agent.status().summary.contains(other))
    #expect(!agent.connected(version: "v0.0.1"))
  }

  @Test func aServerOfAnotherBuildIsRestartedOnce() {
    let mac = installedMac(.enabled)
    mac.change { $0.loadedServerAgent = carried }
    let agent = ServerAgent(mac: mac)
    #expect(!agent.connected(version: matching))
    #expect(!agent.connected(version: "v\(Build.version)"))
    #expect(mac.requests.isEmpty)
    #expect(agent.connected(version: "v0.0.1-dev.1"))
    #expect(!agent.connected(version: "v0.0.1-dev.1"))
    #expect(mac.requests == ["restart server agent"])
  }

  @Test func theReportCarriesTheServerAgent() async throws {
    let mac = installedMac(.requiresApproval)
    let reply = await Atelier(mac).reply(to: Request(name: "doctor"))
    let report = try JSONDecoder().decode(AppReport.self, from: Data(reply.output.utf8))
    #expect(report.server?.status == "requiresApproval")
    #expect(report.server?.needsAttention == true)
  }

  @Test func coreVersionsGoWithTheirAppBuild() {
    #expect(CoreVersion.matches("v0.3.0-dev.42", version: "0.3.0", build: "42"))
    #expect(CoreVersion.matches("v0.3.0", version: "0.3.0", build: "42"))
    #expect(!CoreVersion.matches("v0.3.0-dev.41", version: "0.3.0", build: "42"))
    #expect(!CoreVersion.matches("v0.2.1", version: "0.3.0", build: "42"))
    #expect(!CoreVersion.matches("devel-abc123", version: "0.3.0", build: "42"))
  }
}
