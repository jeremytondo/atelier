import Foundation
import ServerLink
import Synchronization

/// The jobs the Atelier server on this Mac is running, which reloading it
/// would cut short, as `job.list` names them. `service.restart` of atelier
/// counts them the same way: `service.logs` jobs, which only follow a log,
/// do not count.
package struct ServerJobs: Sendable {
  static let recovery =
    "Atelier cannot read the server’s jobs. Check atelier --host @self status --json. If the server is older, update Atelier, confirm all work has finished, then run atelier --host @self server restart and check the revision again. For history errors see docs/setup.md."

  /// How long a server is given to answer.
  static let timeout = Duration.seconds(10)

  /// What asking came to.
  package enum Answer: Equatable, Sendable {
    /// Each running job as "job_id (kind)", empty when there are none.
    case running([String])
    /// No link to the server is up: nothing could be asked.
    case notConnected
    /// A link is up and no answer came within `timeout`, or none that can
    /// be read: the server is there, and may be running anything.
    case unknown
  }

  package let ask: @Sendable () async -> Answer

  /// Over `link`; with no link, never connected. One `job.list` is out at a
  /// time, which every asker meanwhile waits on, each for `timeout` at
  /// most, so asking a server that does not answer piles nothing up.
  init(link: ServerLink?, timeout: Duration = Self.timeout) {
    let flight = Flight()
    ask = {
      guard let link, link.isConnected else { return .notConnected }
      return await flight.answer(within: timeout) {
        do throws(RPCError) {
          let result = try await link.call("job.list", params: ["state": "running"])
          return Self.running(in: result).map { .running($0) } ?? .unknown
        } catch {
          return .unknown
        }
      } ?? .unknown
    }
  }

  package init(ask: @escaping @Sendable () async -> Answer) {
    self.ask = ask
  }

  /// Answers from `running`: nil is an answer that could not be had.
  package init(running: @escaping @Sendable () async -> [String]?) {
    ask = { await running().map { .running($0) } ?? .unknown }
  }

  /// The running jobs; nil when they cannot be known, for whatever reason.
  func running() async -> [String]? {
    if case .running(let jobs) = await ask() { return jobs }
    return nil
  }

  /// What `job.list` answered, as a person reads it; nil for an answer that
  /// cannot be read.
  static func running(in result: JSONValue) -> [String]? {
    guard case .array(let jobs)? = result["jobs"] else { return nil }
    var running: [String] = []
    for job in jobs {
      guard case .string(let id)? = job["job_id"], !id.isEmpty,
        case .string(let kind)? = job["kind"], !kind.isEmpty,
        case .string(let state)? = job["state"]
      else { return nil }
      switch state {
      case "running":
        if kind != "service.logs" { running.append("\(id) (\(kind))") }
      case "succeeded", "failed", "canceled", "unknown": continue
      default: return nil
      }
    }
    return running
  }

  /// The one call out, which askers share until it ends. Each asker waits
  /// on it apart, by an id, and stops waiting when its time is up or it is
  /// cancelled, which takes it off the call: nothing is left behind it while
  /// a call hangs, but the call itself.
  final class Flight: Sendable {
    private struct State {
      var call: Task<Void, Never>?
      var waiters: [Int: Waiter] = [:]
      var next = 0
    }

    private let state = Mutex(State())

    /// Askers waiting on the call now.
    var waiting: Int { state.withLock(\.waiters.count) }

    /// What the call out gives, starting it with `work` when none is out;
    /// nil when that takes longer than `limit` or the asker is cancelled. A
    /// hung server must not hold up whoever asks.
    func answer(
      within limit: Duration, _ work: @escaping @Sendable () async -> Answer
    ) async -> Answer? {
      await withTaskGroup(of: Answer?.self) { group in
        group.addTask { await self.join(work) }
        group.addTask {
          try? await Task.sleep(for: limit)
          return nil
        }
        // The first to end, an answer or the time up; the other is cancelled.
        defer { group.cancelAll() }
        return await group.next() ?? nil
      }
    }

    /// What the call out gives, starting it with `work` when none is out;
    /// nil once the asker is cancelled, which takes it off the call.
    func join(_ work: @escaping @Sendable () async -> Answer) async -> Answer? {
      guard !Task.isCancelled else { return nil }
      let waiter = Waiter()
      let id = state.withLock { state in
        state.next += 1
        state.waiters[state.next] = waiter
        if state.call == nil {
          state.call = Task { [self] in finish(await work()) }
        }
        return state.next
      }
      return await withTaskCancellationHandler {
        await waiter.wait()
      } onCancel: {
        state.withLock { $0.waiters.removeValue(forKey: id) }?.give(nil)
      }
    }

    /// The call ended: everyone on it has its answer, and the next asker
    /// makes a call of its own.
    private func finish(_ answer: Answer) {
      let waiters = state.withLock { state in
        state.call = nil
        defer { state.waiters = [:] }
        return Array(state.waiters.values)
      }
      for waiter in waiters { waiter.give(answer) }
    }
  }

  /// One asker's wait: its continuation once it waits, and its answer once
  /// given, which may come first.
  private final class Waiter: Sendable {
    private enum Stage {
      case before
      case waiting(CheckedContinuation<Answer?, Never>)
      case given(Answer?)
    }

    private let stage = Mutex(Stage.before)

    func wait() async -> Answer? {
      await withCheckedContinuation { continuation in
        let given = stage.withLock { stage -> Answer?? in
          if case .given(let answer) = stage { return .some(answer) }
          stage = .waiting(continuation)
          return .none
        }
        if case .some(let answer) = given { continuation.resume(returning: answer) }
      }
    }

    /// The first answer given is the one; any later one is dropped.
    func give(_ answer: Answer?) {
      let continuation = stage.withLock { stage -> CheckedContinuation<Answer?, Never>? in
        switch stage {
        case .given: return nil
        case .before:
          stage = .given(answer)
          return nil
        case .waiting(let continuation):
          stage = .given(answer)
          return continuation
        }
      }
      continuation?.resume(returning: answer)
    }
  }
}
