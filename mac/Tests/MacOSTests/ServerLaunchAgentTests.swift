import Foundation
import Testing

@testable import MacOS

@Suite struct ServerLaunchAgentTests {
  /// `launchctl print`'s output for the server run by the app's agent,
  /// trimmed. Its nested dictionaries have keys of their own.
  private let output = """
    gui/501/dev.atelier.server = {
    \tactive count = 1
    \tpath = /Applications/Atelier.app/Contents/Library/LaunchAgents/dev.atelier.server.plist
    \ttype = LaunchAgent
    \tstate = running

    \tprogram = /Applications/Atelier.app/Contents/Helpers/atelier
    \targuments = {
    \t\tatelier
    \t\tserver
    \t\trun
    \t}

    \tjetsam coalition = {
    \t\tpath = /elsewhere
    \t\tpid = 1
    \t}

    \tpid = 4242
    }
    """

  @Test func readsOnlyTheServicesOwnPathAndPid() {
    let loaded = LoadedServerAgent(print: output)
    #expect(
      loaded.definition
        == "/Applications/Atelier.app/Contents/Library/LaunchAgents/dev.atelier.server.plist")
    #expect(loaded.pid == 4242)
    let stopped = LoadedServerAgent(print: "gui/501/dev.atelier.server = {\n\tstate = waiting\n}")
    #expect(stopped == LoadedServerAgent(definition: nil, pid: nil))
  }

  @Test func onlyABundleWithTheAgentAndItsProgramCarriesTheServer() throws {
    let folder = FileManager.default.temporaryDirectory.appending(
      path: "atelier-agent-\(UUID().uuidString.prefix(8))")
    let app = folder.appending(path: "Atelier.app")
    let agent = app.appending(path: ServerLaunchAgent.plist)
    let program = app.appending(path: "Contents/Helpers/atelier")
    try FileManager.default.createDirectory(
      at: agent.deletingLastPathComponent(), withIntermediateDirectories: true)
    try FileManager.default.createDirectory(
      at: program.deletingLastPathComponent(), withIntermediateDirectories: true)
    try Data().write(to: agent)
    #expect(!ServerLaunchAgent.carries(bundle: app))
    try Data().write(to: program)
    try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: program.path)
    #expect(ServerLaunchAgent.carries(bundle: app))
  }
}
