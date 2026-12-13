import Darwin
import Foundation
import Synchronization
import os

/// The app's link to the Atelier server on this Mac, the Go `atelier server`
/// listening on `server.sock`: a WebSocket on its `GET /ws` carrying JSON-RPC
/// both ways. The link makes calls of its own with `call`, such as
/// `provider.register` from `onConnect`; answers the calls the server
/// forwards, each a request with an id such as `fwd_42`; and hands on the
/// server's notifications, such as events.
///
/// What a connection set up, such as a registered namespace, lasts only as
/// long as it does, so `onConnect` runs again on each one. When the server
/// is not running, or restarts, the link tries again, waiting longer each
/// time up to `Backoff.ceiling`, until `stop`.
///
/// One thread per link reads, so nothing waits on a busy executor. Each
/// forwarded call is answered in its own task, and every write goes through
/// one serial queue per connection, so frames leave whole, in any order, and
/// no task ever blocks on the socket.
public final class ServerLink: Sendable {
  /// Answers one forwarded call.
  public typealias Answer =
    @Sendable (_ method: String, _ params: JSONValue?) async -> Result<JSONValue, RPCError>
  /// Sets a new connection up; when it throws, the connection ends. When the
  /// connection ends first, its task is cancelled, before `onDisconnect`,
  /// and its calls fail from then on, so it never reaches a later connection.
  public typealias Connected = @Sendable (ServerLink) async throws -> Void
  /// Takes one of the server's notifications, on the link's thread.
  public typealias Notified = @Sendable (_ method: String, _ params: JSONValue?) -> Void
  /// Told, on the link's thread, that a connection whose handshake was done
  /// has ended, after its notifications and its `onConnect` cancelled, and
  /// before the calls it left waiting fail, so whatever it set up can be
  /// forgotten before any of those failures arrives.
  public typealias Disconnected = @Sendable () -> Void

  /// `$ATELIER_SOCKET` when set, as the `atelier` command reads it, and
  /// otherwise `server.sock` in Atelier's Application Support folder.
  public static var defaultPath: String {
    if let path = ProcessInfo.processInfo.environment["ATELIER_SOCKET"], !path.isEmpty {
      return path
    }
    return FileManager.default.homeDirectoryForCurrentUser
      .appending(path: "Library/Application Support/Atelier/server.sock").path
  }

  /// Forwarded calls and results are far smaller; the server's own limit on
  /// a request is lower still.
  static let messageLimit = 4 << 20

  /// Seconds the server has to answer the opening handshake.
  static let handshakeTimeout = 10

  /// Forwarded calls answered at once, as many as the server sends; one
  /// past that is answered unavailable at once rather than run.
  static let answerLimit = 16

  let path: String
  private let state = Mutex(State())
  private let log = Logger(subsystem: "com.elevenideas.Atelier", category: "server-link")

  private struct State {
    var started = false
    var stopped = false
    /// The connection calls go out on, once its handshake is done.
    var connection: Connection?
    var nextID = 1
    /// The link's calls still waiting for an answer, by id.
    var pending: [Int: Waiting] = [:]
    /// Forwarded calls being answered now.
    var answering = 0
  }

  private typealias Waiting = CheckedContinuation<Result<JSONValue, RPCError>, Never>

  private struct Handlers: Sendable {
    let answer: Answer
    let onConnect: Connected
    let onNotification: Notified
    let onDisconnect: Disconnected
  }

  public init(path: String = ServerLink.defaultPath) {
    self.path = path
  }

  /// Connects, and keeps connecting, on a thread of its own, until `stop`.
  /// Only the first call starts anything.
  public func start(
    answer: @escaping Answer, onConnect: @escaping Connected,
    onNotification: @escaping Notified = { _, _ in },
    onDisconnect: @escaping Disconnected = {}
  ) {
    let first: Bool = state.withLock { state in
      defer { state.started = true }
      return !state.started && !state.stopped
    }
    guard first else { return }
    let handlers = Handlers(
      answer: answer, onConnect: onConnect, onNotification: onNotification,
      onDisconnect: onDisconnect)
    Thread.detachNewThread { [self] in
      var backoff = Backoff()
      var reported = false
      while !isStopped {
        if session(handlers, reported: &reported) { backoff.reset() }
        guard !isStopped else { break }
        Thread.sleep(forTimeInterval: backoff.next())
      }
    }
  }

  /// Ends the connection and stops connecting. Calls still waiting fail as
  /// unavailable, and so does every call after.
  public func stop() {
    let (connection, pending): (Connection?, [Int: Waiting]) = state.withLock { state in
      state.stopped = true
      let taken = (state.connection, state.pending)
      state.connection = nil
      state.pending = [:]
      return taken
    }
    connection?.breakOff()
    Self.fail(pending)
  }

  /// Calls `method` on the server over the current connection. Unavailable
  /// when there is none, when it ends before the answer, or when the calling
  /// task is cancelled, such as an ended connection's `onConnect`.
  public func call(_ method: String, params: JSONValue? = nil) async throws(RPCError) -> JSONValue {
    let outcome = await withCheckedContinuation { (continuation: Waiting) in
      let outgoing: (Connection, Int)? = state.withLock { state in
        // Checked under the lock: an ended connection's `onConnect` is
        // cancelled before the next connection is attached.
        guard !state.stopped, !Task.isCancelled, let connection = state.connection else {
          return nil
        }
        let id = state.nextID
        state.nextID += 1
        state.pending[id] = continuation
        return (connection, id)
      }
      guard let outgoing else {
        continuation.resume(returning: .failure(Self.notConnected))
        return
      }
      let (connection, id) = outgoing
      // A send that fails ends the connection, which fails this call.
      connection.send(.text, RPCMessage.encodeRequest(id: id, method: method, params: params))
    }
    return try outcome.get()
  }

  private static let notConnected = RPCError(
    .unavailable, "Atelier is not connected to the Atelier server.")

  private static let busy = RPCError(
    .unavailable, "Atelier is answering too many calls; try again shortly.")

  private var isStopped: Bool { state.withLock { $0.stopped } }

  /// Whether a connection to the server is up now, for calls to go out on.
  public var isConnected: Bool { state.withLock { !$0.stopped && $0.connection != nil } }

  /// One connection, from dialing to its end. True when `onConnect`
  /// finished, so the next attempt need not wait long.
  private func session(_ handlers: Handlers, reported: inout Bool) -> Bool {
    let connection: Connection
    do throws(DialError) {
      connection = try Connection.dial(path)
    } catch .pathTooLong {
      // Never going to work, so said once; the user can fix ATELIER_SOCKET.
      if !reported {
        reported = true
        let at = path
        log.error("The Atelier server's socket path is too long for macOS: \(at, privacy: .public)")
      }
      return false
    } catch .notOurs(let owner) {
      // Another user's server would get this user's Mac to drive; said once.
      if !reported {
        reported = true
        let at = path
        log.error(
          "Not connecting to \(at, privacy: .public), which is user \(owner, privacy: .public)'s."
        )
      }
      return false
    } catch {
      // Routine while the server is not running; not worth a log line each time.
      return false
    }
    defer { connection.close() }
    var decoder = WebSocket.Decoder(limit: Self.messageLimit)
    if let problem = connection.handshake(path: "/ws", into: &decoder) {
      log.error("The Atelier server refused the WebSocket: \(problem, privacy: .public)")
      return false
    }
    let attached: Bool = state.withLock { state in
      guard !state.stopped else { return false }
      state.connection = connection
      return true
    }
    guard attached else { return false }
    let setUp = Task { [self] in
      do {
        try await handlers.onConnect(self)
        connection.markReady()
        let at = path
        log.notice("Connected to the Atelier server at \(at, privacy: .public).")
      } catch {
        let why = String(describing: error)
        log.error("Setting up the link to the Atelier server failed: \(why, privacy: .public)")
        connection.breakOff()
      }
    }
    defer {
      // In this order: `onConnect`'s calls stop going out, the app forgets
      // the connection, and only then do the calls left waiting fail, so no
      // failure is taken for a later sync's.
      setUp.cancel()
      let pending = detach(connection)
      handlers.onDisconnect()
      Self.fail(pending)
    }
    serve(connection, &decoder, handlers)
    return connection.isReady
  }

  /// Reads frames until the connection ends.
  private func serve(
    _ connection: Connection, _ decoder: inout WebSocket.Decoder, _ handlers: Handlers
  ) {
    while true {
      let message: WebSocket.Message?
      do throws(WebSocket.FrameError) {
        message = try decoder.next()
      } catch .tooLarge {
        connection.send(WebSocket.closeFrame(code: 1009, reason: "message too large"))
        return
      } catch {
        let why = String(describing: error)
        log.error("The Atelier server broke the WebSocket protocol: \(why, privacy: .public)")
        connection.send(WebSocket.closeFrame(code: 1002))
        return
      }
      guard let message else {
        guard let bytes = connection.read() else {
          if connection.isReady { log.notice("The link to the Atelier server ended.") }
          return
        }
        decoder.append(bytes)
        continue
      }
      switch message {
      case .ping(let payload):
        connection.send(.pong, payload)
      case .pong:
        break
      case .close(let code, _):
        // Echo the status, as RFC 6455 asks, then end.
        connection.send(WebSocket.closeFrame(code: code ?? 1000))
        if connection.isReady { log.notice("The Atelier server closed the link.") }
        return
      case .binary:
        connection.send(WebSocket.closeFrame(code: 1003, reason: "send JSON-RPC as text"))
        return
      case .text(let data):
        switch RPCMessage(data) {
        case .request(let id, let method, let params)?:
          let admitted: Bool = state.withLock { state in
            guard state.answering < Self.answerLimit else { return false }
            state.answering += 1
            return true
          }
          guard admitted else {
            connection.send(.text, RPCMessage.encodeResponse(id: id, .failure(Self.busy)))
            continue
          }
          let answer = handlers.answer
          Task { [self] in
            let outcome = await answer(method, params)
            state.withLock { $0.answering -= 1 }
            connection.send(.text, RPCMessage.encodeResponse(id: id, outcome))
          }
        case .response(.int(let id), let outcome)?:
          resolve(id, outcome)
        case .invalidResponse(let id)?:
          resolve(id, .failure(RPCError(
            .unavailable, "Invalid JSON-RPC response. The request may have taken effect.")))
        case .notification(let method, let params)?:
          handlers.onNotification(method, params)
        case .response?, nil:
          // A stray reply or a protocol error with a null ID cannot
          // identify any one of the calls still waiting.
          break
        }
      }
    }
  }

  private func resolve(_ id: Int, _ outcome: Result<JSONValue, RPCError>) {
    let continuation: Waiting? = state.withLock { $0.pending.removeValue(forKey: id) }
    continuation?.resume(returning: outcome)
  }

  /// Once a connection has ended, no call goes out on it again. Returns the
  /// calls still waiting on it, for `fail`.
  private func detach(_ connection: Connection) -> [Int: Waiting] {
    state.withLock { state in
      if state.connection === connection { state.connection = nil }
      let taken = state.pending
      state.pending = [:]
      return taken
    }
  }

  private static func fail(_ pending: [Int: Waiting]) {
    let lost = RPCError(
      .unavailable, "The connection ended before an answer arrived. The request may have taken effect.")
    for continuation in pending.values {
      continuation.resume(returning: .failure(lost))
    }
  }
}

/// How long to wait before each attempt to connect: half a second, doubling
/// up to a ceiling, and half a second again once a connection is set up.
struct Backoff {
  static let floor = 0.5
  static let ceiling = 30.0
  private var delay = Backoff.floor

  mutating func next() -> Double {
    defer { delay = min(delay * 2, Self.ceiling) }
    return delay
  }

  mutating func reset() { delay = Self.floor }
}

/// Why the link could not connect.
enum DialError: Error {
  /// Longer than a Unix socket address holds, so it never will.
  case pathTooLong
  /// The socket is another user's, named by its user id.
  case notOurs(String)
  case failed(String)

  /// Names the failed call and reads `errno`, so make it right after the call.
  static func system(_ call: String) -> DialError {
    .failed("\(call) failed: \(String(cString: strerror(errno)))")
  }
}

/// One Unix socket connection. Only the link's thread reads and closes it.
/// Every write goes through `writes`, one serial queue, so callers never
/// block on the socket. A write that fails, partly or by timing out, breaks
/// the connection off both ways, which ends the read and so the session.
final class Connection: Sendable {
  let descriptor: Int32
  private let flags = Mutex(Flags())
  private let writes = DispatchQueue(label: "com.elevenideas.Atelier.server-link.writes")

  private struct Flags {
    /// Shut down both ways; nothing more is written.
    var broken = false
    /// `onConnect` finished.
    var ready = false
  }

  private init(_ descriptor: Int32) {
    self.descriptor = descriptor
  }

  static func dial(_ path: String) throws(DialError) -> Connection {
    let descriptor = socket(AF_UNIX, SOCK_STREAM, 0)
    guard descriptor >= 0 else { throw DialError.system("socket") }
    // Not handed to a program the app starts: a copy would keep the
    // connection, and the app's mac.* with it, alive after the app quit.
    _ = fcntl(descriptor, F_SETFD, FD_CLOEXEC)
    // Reads have no time limit after the handshake: the server may have
    // nothing to say for hours. A write that cannot finish in time means the
    // server is stuck.
    setTimeout(descriptor, SO_SNDTIMEO, seconds: 10)
    var on: Int32 = 1
    setsockopt(descriptor, SOL_SOCKET, SO_NOSIGPIPE, &on, socklen_t(MemoryLayout<Int32>.size))
    var address = sockaddr_un()
    address.sun_family = sa_family_t(AF_UNIX)
    guard path.utf8.count < MemoryLayout.size(ofValue: address.sun_path) else {
      Darwin.close(descriptor)
      throw DialError.pathTooLong
    }
    withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: path.utf8) }
    let connected = withUnsafePointer(to: &address) {
      $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
        connect(descriptor, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
      }
    }
    guard connected == 0 else {
      let error = DialError.system("connect")
      Darwin.close(descriptor)
      throw error
    }
    // Only this user's own server: anyone else's would be handed this Mac.
    var owner = uid_t(0)
    var group = gid_t(0)
    guard getpeereid(descriptor, &owner, &group) == 0 else {
      let error = DialError.system("getpeereid")
      Darwin.close(descriptor)
      throw error
    }
    guard owner == geteuid() else {
      Darwin.close(descriptor)
      throw DialError.notOurs(String(owner))
    }
    return Connection(descriptor)
  }

  /// Zero seconds is no limit.
  private static func setTimeout(_ descriptor: Int32, _ option: Int32, seconds: Int) {
    var interval = timeval(tv_sec: seconds, tv_usec: 0)
    setsockopt(descriptor, SOL_SOCKET, option, &interval, socklen_t(MemoryLayout<timeval>.size))
  }

  /// Sends the opening request and checks the answer, which must come within
  /// `ServerLink.handshakeTimeout`. Bytes after the answer are the first
  /// frames, and go to `decoder`. Nil on success, and otherwise what went
  /// wrong. Nothing else writes until it returns.
  func handshake(path: String, into decoder: inout WebSocket.Decoder) -> String? {
    Self.setTimeout(descriptor, SO_RCVTIMEO, seconds: ServerLink.handshakeTimeout)
    defer { Self.setTimeout(descriptor, SO_RCVTIMEO, seconds: 0) }
    let key = WebSocket.newKey()
    guard write(WebSocket.handshakeRequest(path: path, key: key)) else {
      return "the opening request could not be sent"
    }
    var head: [UInt8] = []
    let end: [UInt8] = Array("\r\n\r\n".utf8)
    while true {
      guard let bytes = read() else {
        return "the server closed the connection or did not answer the handshake in time"
      }
      head.append(contentsOf: bytes)
      if let range = head.firstRange(of: end) {
        decoder.append(head[range.upperBound...])
        return WebSocket.handshakeProblem(
          head: String(decoding: head[..<range.lowerBound], as: UTF8.self), key: key)
      }
      guard head.count < 16 * 1024 else {
        return "the server's answer to the handshake is too long"
      }
    }
  }

  /// What arrived next; nil once the server has closed, the connection was
  /// broken off, or on an error.
  func read() -> [UInt8]? {
    var buffer = [UInt8](repeating: 0, count: 64 * 1024)
    while true {
      let count = Darwin.read(descriptor, &buffer, buffer.count)
      if count < 0 && errno == EINTR { continue }
      guard count > 0 else { return nil }
      return Array(buffer[..<count])
    }
  }

  func send(_ opcode: WebSocket.Opcode, _ payload: Data) {
    send(WebSocket.frame(opcode, payload))
  }

  /// Queues one whole frame. If it cannot all be written, the connection is
  /// broken off.
  func send(_ frame: Data) {
    writes.async { [self] in
      guard !isBroken else { return }
      if !write(frame) { breakOff() }
    }
  }

  var isBroken: Bool { flags.withLock { $0.broken } }
  var isReady: Bool { flags.withLock { $0.ready } }

  func markReady() { flags.withLock { $0.ready = true } }

  /// Shuts the socket down both ways, so the read in progress returns and
  /// any write fails at once. The descriptor stays open until `close`, so
  /// this is safe from any thread.
  func breakOff() {
    flags.withLock { flags in
      guard !flags.broken else { return }
      flags.broken = true
      shutdown(descriptor, SHUT_RDWR)
    }
  }

  /// Only the link's thread, once reading is done: writes queued before go
  /// out first, such as a close frame, and none after reach whatever reuses
  /// the descriptor.
  func close() {
    writes.sync {
      breakOff()
      _ = Darwin.close(descriptor)
    }
  }

  /// Writes all of `data`, or reports false. Only on `writes`, or before the
  /// connection is shared.
  private func write(_ data: Data) -> Bool {
    data.withUnsafeBytes { bytes in
      var sent = 0
      while sent < bytes.count {
        let count = Darwin.write(descriptor, bytes.baseAddress! + sent, bytes.count - sent)
        if count < 0 && errno == EINTR { continue }
        guard count > 0 else { return false }
        sent += count
      }
      return true
    }
  }
}
