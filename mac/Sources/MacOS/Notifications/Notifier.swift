import Foundation
import UserNotifications

/// Shows notifications in Notification Center, as Atelier.
package protocol Notifier: Sendable {
  /// Asks for permission the first time, then posts at once. Says why when
  /// the notification was not posted.
  func notify(title: String, subtitle: String?, body: String?) async -> NotificationDelivery
}

package enum NotificationDelivery: Equatable, Sendable {
  case delivered
  case notDelivered(String)
}

/// Notifications through UserNotifications. macOS asks the person once
/// whether Atelier may notify; until they allow it, and after they turn it
/// off in System Settings, nothing is posted and the reason is returned.
package final class LiveNotifier: NSObject, Notifier, UNUserNotificationCenterDelegate, Sendable {
  override package init() {
    super.init()
    // Without a bundle, as under `swift test`, the center cannot be had.
    if Bundle.main.bundleIdentifier != nil { UNUserNotificationCenter.current().delegate = self }
  }

  package func notify(title: String, subtitle: String?, body: String?) async
    -> NotificationDelivery
  {
    guard Bundle.main.bundleIdentifier != nil else {
      return .notDelivered("Atelier is not running as an app, so it cannot post notifications.")
    }
    let center = UNUserNotificationCenter.current()
    switch await center.notificationSettings().authorizationStatus {
    case .denied:
      return .notDelivered(
        "Notifications for Atelier are off. Turn them on in System Settings, under Notifications.")
    case .notDetermined:
      do {
        guard try await center.requestAuthorization(options: [.alert, .sound]) else {
          return .notDelivered("Notifications for Atelier were not allowed.")
        }
      } catch {
        return .notDelivered(
          "macOS would not ask about notifications: \(error.localizedDescription)")
      }
    default:
      break
    }
    let content = UNMutableNotificationContent()
    content.title = title
    if let subtitle { content.subtitle = subtitle }
    if let body { content.body = body }
    content.sound = .default
    do {
      try await center.add(
        UNNotificationRequest(identifier: UUID().uuidString, content: content, trigger: nil))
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
