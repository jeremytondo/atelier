import Client
import Foundation
import MacOS
import Testing

@testable import AtelierKit
@testable import ServerLink

@Suite struct ProviderShutdownTests {
  private struct WaitingNotifier: Notifier {
    let gate: Gate

    func notify(title: String, subtitle: String?, body: String?) async -> NotificationDelivery {
      await gate.pass()
      return .delivered
    }
  }

  private let notes = AppReference(
    url: URL(filePath: "/Applications/Notes.app"), bundleID: "com.apple.Notes", name: "Notes")

  @Test(arguments: ["mac.notify", "mac.app.open", "mac.app.focus", "mac.config.reload"])
  func pendingMutationBlocksQuitAndRestart(method: String) async throws {
    let mac = FakeMac(hasAccessibility: false)
    mac.change {
      $0.installed = [notes]
      $0.isInstalled = true
      $0.buildOnDisk = BundleBuild(version: "0.4.1", build: "131")
    }
    let atelier = Atelier(
      mac: mac, core: "v0.4.1", team: "ABCDE12345", serverJobs: ServerJobs { [] })
    // Only hold a reload, never the installation of bindings at startup.
    await atelier.config.ready()
    let gate = Gate()
    defer { gate.open() }
    mac.change {
      $0.hotKeyGate = gate
      $0.launchGate = gate
    }
    let provider = MacProvider(atelier: atelier, notifier: WaitingNotifier(gate: gate))
    let params: JSONValue? = switch method {
    case "mac.notify": ["title": "Test"]
    case "mac.app.open", "mac.app.focus": ["name": "Notes"]
    default: nil
    }
    let pending = Task { await provider.answer(method, params) }
    await gate.waitFor()
    #expect(gate.arrived == 1)

    let quit = await atelier.reply(to: Request(name: "quit"))
    #expect(quit == Reply(ok: false, output: AtelierError.busy.message, busy: true, quitting: false))
    await atelier.updates.restartNow()
    #expect(atelier.updates.status?.phase == .waitingForCommand)
    #expect(!mac.requests.contains("restart as app on disk"))
    #expect(await provider.answer("mac.config.init", nil) == .failure(MacProvider.rpcError(.busy)))

    gate.open()
    _ = try await pending.value.get()
    await atelier.updates.check()
    #expect(atelier.updates.status?.phase == .restarting)
    #expect(mac.requests.filter { $0 == "restart as app on disk" }.count == 1)
    #expect(await atelier.reply(to: Request(name: "quit")).ok)
  }

  @Test func closingWaitsForReloadAndRejectsFurtherChanges() async throws {
    let folder = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: folder) }
    let file = folder.appending(path: "config.toml")
    let mac = FakeMac(hasAccessibility: false)
    let atelier = Atelier(mac, configFile: file)
    let notifier = FakeNotifier()
    let provider = MacProvider(atelier: atelier, notifier: notifier)
    await atelier.config.ready()
    let gate = Gate()
    defer { gate.open() }
    mac.change {
      $0.hotKeyGate = gate
      $0.installed = [notes]
    }
    let reload = Task { await provider.answer("mac.config.reload", nil) }
    await gate.waitFor()
    #expect(gate.arrived == 1)

    let quitting = Task {
      await atelier.prepareToQuit()
      #expect(await !atelier.runner.workspace.isBusy)
    }
    #expect(await eventually { await atelier.runner.workspace.isClosed })
    #expect(await atelier.reply(to: Request(name: "quit")).quitting == true)
    gate.open()
    _ = try await reload.value.get()
    await quitting.value
    // Even after the running command finishes, the app remains closed.
    await atelier.runner.reopen()
    let refused: Result<JSONValue, RPCError> = .failure(MacProvider.rpcError(.busy))
    #expect(await provider.answer("mac.config.init", nil) == refused)
    #expect(await provider.answer("mac.config.reload", nil) == refused)
    #expect(await provider.answer("mac.notify", ["title": "Test"]) == refused)
    #expect(await provider.answer("mac.app.open", ["name": "Notes"]) == refused)
    #expect(!FileManager.default.fileExists(atPath: file.path))
    #expect(gate.arrived == 1)
    #expect(notifier.posted.isEmpty)
    #expect(mac.state.withLock(\.launches).isEmpty)
  }

  @Test func undeliveredQuitAllowsConfigurationChangesAgain() async throws {
    let folder = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
    defer { try? FileManager.default.removeItem(at: folder) }
    let file = folder.appending(path: "config.toml")
    let atelier = Atelier(FakeMac(hasAccessibility: false), configFile: file)
    let provider = MacProvider(atelier: atelier, notifier: FakeNotifier())
    #expect(await atelier.reply(to: Request(name: "quit")).ok)
    #expect(await provider.answer("mac.config.init", nil) == .failure(MacProvider.rpcError(.busy)))
    #expect(!FileManager.default.fileExists(atPath: file.path))
    await atelier.runner.reopen()
    #expect(try await provider.answer("mac.config.init", nil).get() == ["changed": true])
    #expect(try await atelier.perform(.configReload) == .unchanged)
  }
}
