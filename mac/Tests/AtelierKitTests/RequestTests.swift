import Client
import Foundation
import Testing

@testable import AtelierKit

@Suite struct RequestTests {
  @Test func legacySocketCannotReachBindingsOrWorkspaceReports() async throws {
    let folder = URL(filePath: "/tmp/atelier-legacy-\(UUID().uuidString)")
    let path = folder.appending(path: "atelier.sock").path
    let file = folder.appending(path: "test.toml")
    let mac = FakeMac.oneDisplay(focusedWindow: 1, windows: [window(1), window(2)])
    let atelier = Atelier(mac, configFile: file)
    await atelier.config.ready()
    try Server.start(path: path) { await atelier.reply(to: $0) }
    defer { try? FileManager.default.removeItem(at: folder) }
    let bindings = mac.hotKeys
    let doctor = try await Request(name: "doctor").sent(to: path)
    #expect(doctor.ok)
    for words in [
      ["windows.list"], ["windows.select", "2"], ["windows.cycle", "next"],
      ["windows.move", "by", "1"], ["windows.arrange", "left"],
      ["spaces.list"], ["spaces.next"], ["spaces.previous"], ["spaces.select", "2"],
      ["spaces.move", "1", "2"], ["spaces.move", "by", "1"], ["spaces.move", "to", "2"],
      ["desktops.new"], ["desktops.select", "2"], ["desktops.delete"],
      ["quick-apps.list"], ["quick-apps.toggle", "Notes"],
      ["config.path"], ["config.show"], ["config.check"], ["config.init"], ["config.reload"],
      ["quit", "extra"], ["doctor", "extra"], ["restart"], ["mac.window.focus", "slot=2"],
    ] {
      for json in [false, true] {
        let request = Request(name: words[0], arguments: Array(words.dropFirst()), json: json)
        let reply = try await request.sent(to: path)
        #expect(!reply.ok && reply.busy == nil && reply.pid == nil)
        #expect(reply.output.contains("atelier mac --help"))
      }
    }
    #expect(mac.requests.isEmpty)
    #expect(mac.hotKeys == bindings)
    #expect(mac.focusedWindow == 1)
    #expect(try await atelier.slots() == [1, 2])
    #expect(!FileManager.default.fileExists(atPath: file.path))
    // The same app has no server connection, yet its shortcuts still work.
    mac.press(chord("cmd+option+2"))
    #expect(await eventually { mac.focusedWindow == 2 })
    #expect(mac.requests == ["raise 2"])
  }

  @Test func nativeBindingsRoundTripIndependentlyOfRPC() throws {
    for words in [
      "windows select 2", "windows cycle previous", "windows move by -1", "windows move to 2",
      "windows arrange top-left", "spaces next", "spaces previous", "spaces select 2",
      "spaces move 1 2", "spaces move by -1", "spaces move to 1", "desktops new",
      "desktops select 1", "desktops delete", "quick-apps toggle Visual Studio Code",
      "config init", "config reload", "quit",
    ] {
      let binding = try #require(Command(words: words))
      #expect(binding.words == words)
      #expect(!binding.isQuery)
    }
    #expect(Command(words: "spaces.next") == .spacesNext)
    #expect(Command(words: "mac window focus slot=2") == nil)
    #expect(Command(words: "mac.window.focus") == nil)
  }
}
