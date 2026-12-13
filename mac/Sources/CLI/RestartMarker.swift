import Client
import Foundation

/// What a restart holds while it runs, and moves on as it goes.
protocol RestartMark: AnyObject {
  /// The restart has moved on to `phase`.
  func move(to phase: RestartMarker.Phase)
}

/// `atelier-mac restart`'s word that it is under way, for `atelier-mac doctor`
/// and for any other restart: a file beside Atelier's socket that names the
/// app it opens and how far it has got, under a lock (`flock`) the restart
/// holds for as long as it runs. The lock goes with the process, however it
/// ends, so a restart that died is never taken for one under way; the file
/// it leaves says nothing by itself.
///
/// The file is only ever this user's own: it is not followed when it is a
/// link, and not used when it is anything but a regular file of theirs, or
/// in a folder that is not theirs, as under `sudo` with `HOME` left as the
/// user's, where a marker of root's would keep the user's restarts from it.
final class RestartMarker: RestartMark {
  /// How far a restart has got.
  enum Phase: String, Codable, Equatable {
    /// Asking the running app to quit, and waiting for it to end. That app
    /// is checked as it is: one that hangs on its way out is a problem.
    case quitting
    /// The old app has ended, and the installed one is being opened, so for
    /// this moment there is no app to ask, which is no problem.
    case opening

    /// As doctor says it.
    var text: String {
      switch self {
      case .quitting: "waiting for the running Atelier to quit"
      case .opening: "opening it"
      }
    }
  }

  /// What the file says.
  struct Record: Codable, Equatable {
    /// The app the restart opens.
    var app: InstalledApp
    var phase: Phase
  }

  /// How taking the marker came out.
  enum Taking {
    case held(RestartMarker)
    /// Another restart holds it, and is at this, when it says.
    case heldByAnother(Record?)
    /// It cannot be used here; the restart goes on without telling doctor.
    case unavailable
  }

  /// Beside the socket, in Atelier's own folder.
  static var defaultPath: String {
    URL(filePath: Socket.defaultPath).deletingLastPathComponent().appending(path: "restart.lock")
      .path
  }

  private let descriptor: Int32
  private var record: Record

  private init(descriptor: Int32, record: Record) {
    self.descriptor = descriptor
    self.record = record
  }

  deinit {
    // Closing the file lets go of the lock.
    close(descriptor)
  }

  /// Older builds may close the socket before they release the instance
  /// lock. Probe without creating a new lock or keeping one across launch.
  static func instanceReleased(at path: String = Socket.defaultPath + ".lock") -> Bool {
    let descriptor = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW | O_NONBLOCK)
    guard descriptor >= 0 else { return errno == ENOENT }
    defer { close(descriptor) }
    return isOwnFile(descriptor) && flock(descriptor, LOCK_SH | LOCK_NB) == 0
  }

  /// Marks a restart to `app` as under way, quitting the running app, until
  /// the marker is let go. A doctor looking at that moment holds the lock
  /// only for an instant, so it is asked for a few times.
  static func hold(for app: InstalledApp, at path: String = defaultPath) -> Taking {
    guard isOwnFolder(URL(filePath: path).deletingLastPathComponent().path) else {
      return .unavailable
    }
    let descriptor = open(path, O_RDWR | O_CREAT | O_CLOEXEC | O_NOFOLLOW, 0o600)
    guard descriptor >= 0 else { return .unavailable }
    guard isOwnFile(descriptor) else {
      close(descriptor)
      return .unavailable
    }
    var heldByAnother = false
    for _ in 0..<10 {
      if flock(descriptor, LOCK_EX | LOCK_NB) == 0 {
        let marker = RestartMarker(
          descriptor: descriptor, record: Record(app: app, phase: .quitting))
        marker.write()
        return .held(marker)
      }
      heldByAnother = errno == EWOULDBLOCK
      guard heldByAnother else { break }
      usleep(10_000)
    }
    defer { close(descriptor) }
    return heldByAnother ? .heldByAnother(read(descriptor)) : .unavailable
  }

  func move(to phase: Phase) {
    record.phase = phase
    write()
  }

  /// Writes the record over what was there, in one write, never shortening
  /// the file: padded with spaces, which JSON allows, so that a reader,
  /// which takes no lock, never sees it emptied or ending in an older
  /// record's tail.
  private func write() {
    guard var data = try? JSONEncoder().encode(record) else { return }
    var info = stat()
    if fstat(descriptor, &info) == 0, Int(info.st_size) > data.count {
      data.append(
        contentsOf: repeatElement(UInt8(ascii: " "), count: Int(info.st_size) - data.count))
    }
    _ = data.withUnsafeBytes { pwrite(descriptor, $0.baseAddress, $0.count, 0) }
  }

  /// The restart under way, and how far it has got; nil when none is, or it
  /// has not yet said.
  static func underWay(at path: String = defaultPath) -> Record? {
    let descriptor = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW)
    guard descriptor >= 0 else { return nil }
    defer { close(descriptor) }
    guard isOwnFile(descriptor) else { return nil }
    // Read as it may be being written: asked again, for as long as the
    // restart holds it.
    for _ in 0..<5 {
      // Free to take: nobody holds it, whatever the file says.
      guard flock(descriptor, LOCK_SH | LOCK_NB) != 0 else {
        flock(descriptor, LOCK_UN)
        return nil
      }
      guard errno == EWOULDBLOCK else { return nil }
      if let record = read(descriptor) { return record }
      usleep(10_000)
    }
    return nil
  }

  private static func read(_ descriptor: Int32) -> Record? {
    var data = Data()
    var buffer = [UInt8](repeating: 0, count: 4096)
    while true {
      let count = pread(descriptor, &buffer, buffer.count, off_t(data.count))
      if count < 0 && errno == EINTR { continue }
      guard count > 0 else { break }
      data.append(buffer, count: count)
    }
    return try? JSONDecoder().decode(Record.self, from: data)
  }

  /// A regular file of this user's.
  private static func isOwnFile(_ descriptor: Int32) -> Bool {
    var info = stat()
    return fstat(descriptor, &info) == 0 && info.st_mode & S_IFMT == S_IFREG
      && info.st_uid == getuid()
  }

  /// A folder of this user's, itself and not a link to one.
  private static func isOwnFolder(_ path: String) -> Bool {
    var info = stat()
    return lstat(path, &info) == 0 && info.st_mode & S_IFMT == S_IFDIR && info.st_uid == getuid()
  }
}
