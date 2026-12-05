import Foundation
import Synchronization
import UserNotifications

/// Shows notifications in Notification Center, as Atelier.
package protocol Notifier: Sendable {
  /// Posts at once, never waiting on the person. Says why when the
  /// notification was not posted.
  func notify(title: String, subtitle: String?, body: String?) async -> NotificationDelivery
}

package enum NotificationDelivery: Equatable, Sendable {
  case delivered
  case notDelivered(String)
}

/// Notifications through UserNotifications. macOS asks the person once
/// whether Atelier may notify, when `requestAuthorization` first runs; until
/// they allow it, and after they turn it off in System Settings, nothing is
/// posted and the reason is returned at once.
package final class LiveNotifier: NSObject, Notifier, UNUserNotificationCenterDelegate, Sendable {
  /// What Atelier needs of Notification Center, so tests can stand in for it.
  package struct Center: Sendable {
    package var status: @Sendable () async -> UNAuthorizationStatus
    /// Returns once the person has answered macOS's question, which may be never.
    package var requestAuthorization: @Sendable () async throws -> Bool
    package var post:
      @Sendable (_ title: String, _ subtitle: String?, _ body: String?) async throws -> Void

    package init(
      status: @escaping @Sendable () async -> UNAuthorizationStatus,
      requestAuthorization: @escaping @Sendable () async throws -> Bool,
      post: @escaping @Sendable (String, String?, String?) async throws -> Void
    ) {
      self.status = status
      self.requestAuthorization = requestAuthorization
      self.post = post
    }

    /// The app's own.
    static var current: Center {
      Center {
        await UNUserNotificationCenter.current().notificationSettings().authorizationStatus
      } requestAuthorization: {
        try await UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound])
      } post: { title, subtitle, body in
        let content = UNMutableNotificationContent()
        content.title = title
        if let subtitle { content.subtitle = subtitle }
        if let body { content.body = body }
        content.sound = .default
        try await UNUserNotificationCenter.current().add(
          UNNotificationRequest(identifier: UUID().uuidString, content: content, trigger: nil))
      }
    }
  }

  /// Nil without a bundle, as under `swift test`, where the center cannot be had.
  private let center: Center?
  /// Whether macOS is asking the person now.
  private let asking = Mutex(false)

  override package convenience init() {
    self.init(center: Bundle.main.bundleIdentifier == nil ? nil : .current)
    if center != nil { UNUserNotificationCenter.current().delegate = self }
  }

  package init(center: Center?) {
    self.center = center
    super.init()
  }

  /// Has macOS ask whether Atelier may notify, unless it is asking already,
  /// and returns without waiting for the answer. Once answered, macOS does
  /// not ask again, so this is harmless after.
  package func requestAuthorization() {
    guard let center else { return }
    let first = asking.withLock { asking in
      defer { asking = true }
      return !asking
    }
    guard first else { return }
    Task {
      _ = try? await center.requestAuthorization()
      asking.withLock { $0 = false }
    }
  }

  package func notify(title: String, subtitle: String?, body: String?) async
    -> NotificationDelivery
  {
    guard let center else {
      return .notDelivered("Atelier is not running as an app, so it cannot post notifications.")
    }
    switch await center.status() {
    case .denied:
      return .notDelivered(
        "Notifications for Atelier are off. Turn them on in System Settings, under Notifications.")
    case .notDetermined:
      // The answer may be a while coming, or never, and the caller is
      // waiting, perhaps on another host.
      requestAuthorization()
      return .notDelivered("Atelier is waiting for you to allow notifications on this Mac.")
    default:
      break
    }
    do {
      try await center.post(title, subtitle, body)
      return .delivered
    } catch {
      return .notDelivered("macOS did not post the notification: \(error.localizedDescription)")
    }
  }

  /// Shows the banner even while Atelier is the active app, as it is while
  /// its menu or a panel is open.
  package nonisolated func userNotificationCenter(
    _ center: UNUserNotificationCenter, willPresent notification: UNNotification,
    withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void
  ) {
    completionHandler([.banner, .list, .sound])
  }
}
