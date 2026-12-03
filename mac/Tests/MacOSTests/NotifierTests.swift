import Synchronization
import Testing
import UserNotifications

@testable import MacOS

/// `LiveNotifier` against a stand-in Notification Center. Never waiting on the
/// person is the point: a caller on another host gives up after seconds.
@Suite(.timeLimit(.minutes(1))) struct NotifierTests {
  /// A center whose question to the person is answered only on `answer()`.
  private final class Center: Sendable {
    let status = Mutex(UNAuthorizationStatus.notDetermined)
    let requests = Mutex(0)
    let posted = Mutex<[String]>([])
    private let (answers, answered) = AsyncStream.makeStream(of: Void.self)

    var center: LiveNotifier.Center {
      LiveNotifier.Center { [self] in
        status.withLock { $0 }
      } requestAuthorization: { [self] in
        requests.withLock { $0 += 1 }
        for await _ in answers { break }
        return false
      } post: { [self] title, _, _ in
        posted.withLock { $0.append(title) }
      }
    }

    func answer() { answered.yield() }

    /// Until `condition` holds, the notifier's own task having moved on.
    func wait(until condition: () -> Bool) async {
      while !condition() { await Task.yield() }
    }
  }

  @Test func undeterminedAnswersAtOnceAndAsksOnce() async {
    let fake = Center()
    let notifier = LiveNotifier(center: fake.center)
    let waiting = NotificationDelivery.notDelivered(
      "Atelier is waiting for you to allow notifications on this Mac.")
    // The person never answers, and each call still returns.
    #expect(await notifier.notify(title: "a", subtitle: nil, body: nil) == waiting)
    await fake.wait { fake.requests.withLock { $0 } == 1 }
    #expect(await notifier.notify(title: "b", subtitle: nil, body: nil) == waiting)
    notifier.requestAuthorization()
    for _ in 0..<100 { await Task.yield() }
    #expect(fake.requests.withLock { $0 } == 1)
    #expect(fake.posted.withLock { $0 }.isEmpty)

    // Once answered, a later call may ask again, as macOS hasn't recorded
    // an answer this fake never gives.
    fake.answer()
    await fake.wait {
      notifier.requestAuthorization()
      return fake.requests.withLock { $0 } == 2
    }
    fake.answer()
  }

  @Test func postsWhenAllowedAndSaysWhyWhenOff() async {
    let fake = Center()
    let notifier = LiveNotifier(center: fake.center)
    fake.status.withLock { $0 = .authorized }
    #expect(await notifier.notify(title: "hi", subtitle: nil, body: nil) == .delivered)
    #expect(fake.posted.withLock { $0 } == ["hi"])

    fake.status.withLock { $0 = .denied }
    #expect(await notifier.notify(title: "no", subtitle: nil, body: nil) != .delivered)
    #expect(fake.posted.withLock { $0 } == ["hi"])
    #expect(fake.requests.withLock { $0 } == 0)
  }

  @Test func withoutAnAppNothingIsAsked() async {
    let notifier = LiveNotifier(center: nil)
    notifier.requestAuthorization()
    #expect(await notifier.notify(title: "x", subtitle: nil, body: nil) != .delivered)
  }
}
