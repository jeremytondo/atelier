import Testing

@testable import AtelierSupport

@Suite struct CommandTests {
  @Test func onlyPrivateCallsAndTheSignedHandoffRemain() {
    #expect(Helper.Invocation(["restart"]) == .handoff)
    #expect(Helper.Invocation(["--version"]) == .version)
    #expect(Helper.Invocation(["support", "report"]) == .support(.report))
    #expect(Helper.Invocation(["support", "quit"]) == .support(.quit))
    #expect(Helper.Invocation(["support", "restart"]) == .support(.restart))
    for words in [
      [], ["--help"], ["doctor"], ["quit"], ["restart", "--json"], ["windows", "list"],
      ["spaces", "next"], ["desktops", "new"], ["quick-apps", "list"], ["config", "init"],
      ["support", "config.reload"], ["support", "restart", "extra"],
    ] {
      #expect(Helper.Invocation(words) == nil)
    }
  }
}
