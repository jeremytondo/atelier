import Client
import Foundation

/// `atelier-mac restart`'s word that it is under way, for `atelier-mac doctor`:
/// a file beside Atelier's socket that names the app it opens, under a lock
/// (`flock`) the restart holds for as long as it runs. The lock goes with
/// the process, however it ends, so a restart that died is never taken for
/// one under way; the file it leaves says nothing by itself.
final class RestartMarker {
  /// Beside the socket, in Atelier's own folder.
  static var defaultPath: String {
    URL(filePath: Socket.defaultPath).deletingLastPathComponent().appending(path: "restart.lock")
      .path
  }

  private let descriptor: Int32

  private init(descriptor: Int32) {
    self.descriptor = descriptor
  }

  deinit {
    // Closing the file lets go of the lock.
    close(descriptor)
  }

  /// Marks a restart to `app` as under way until the marker is let go;
  /// nil when it cannot be, as while another restart holds it. A doctor
  /// looking at that moment holds it only for an instant, so it is asked
  /// for a few times.
  static func hold(for app: InstalledApp, at path: String = defaultPath) -> RestartMarker? {
    let descriptor = open(path, O_RDWR | O_CREAT | O_CLOEXEC, 0o644)
    guard descriptor >= 0 else { return nil }
    var locked = false
    for _ in 0..<10 {
      if flock(descriptor, LOCK_EX | LOCK_NB) == 0 {
        locked = true
        break
      }
      usleep(10_000)
    }
    guard locked, let data = try? JSONEncoder().encode(app) else {
      close(descriptor)
      return nil
    }
    ftruncate(descriptor, 0)
    _ = data.withUnsafeBytes { pwrite(descriptor, $0.baseAddress, $0.count, 0) }
    return RestartMarker(descriptor: descriptor)
  }

  /// The app a restart under way opens; nil when none is under way, or it
  /// has not yet said which.
  static func underWay(at path: String = defaultPath) -> InstalledApp? {
    let descriptor = open(path, O_RDONLY | O_CLOEXEC)
    guard descriptor >= 0 else { return nil }
    defer { close(descriptor) }
    // Free to take: nobody holds it, whatever the file says.
    guard flock(descriptor, LOCK_SH | LOCK_NB) != 0 else {
      flock(descriptor, LOCK_UN)
      return nil
    }
    guard errno == EWOULDBLOCK else { return nil }
    var data = Data()
    var buffer = [UInt8](repeating: 0, count: 4096)
    while true {
      let count = read(descriptor, &buffer, buffer.count)
      if count < 0 && errno == EINTR { continue }
      guard count > 0 else { break }
      data.append(buffer, count: count)
    }
    return try? JSONDecoder().decode(InstalledApp.self, from: data)
  }
}
