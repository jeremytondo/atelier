import Darwin
import Foundation
import Testing

@testable import ServerLink

/// The link end to end, against a stand-in for the Atelier server's `/ws` on
/// a Unix socket of its own: dialing, the handshake, a call of the link's own
/// on connecting, a notification, forwarded calls answered concurrently, and
/// connecting again after the server goes.
@Suite struct EndToEndTests {
  @Test(.timeLimit(.minutes(1)))
  func theLinkRegistersAnswersAndReconnects() async throws {
    let server = try FakeServer()
    defer { server.close() }
    let (events, eventSink) = AsyncStream.makeStream(of: JSONValue.self)
    let link = ServerLink(path: server.path)
    link.start(
      answer: { method, params in
        if method == "slow" { try? await Task.sleep(for: .milliseconds(300)) }
        return .success(["method": .string(method), "params": params ?? .null])
      },
      onConnect: { link in
        _ = try await link.call("provider.register", params: ["namespace": "test"])
      },
      onNotification: { method, params in
        _ = eventSink.yield(["method": .string(method), "params": params ?? .null])
      })
    defer { link.stop() }

    let (register, answers) = try await onThread { () throws -> (JSONValue, [JSONValue]) in
      let peer = try server.accept()
      defer { peer.close() }
      let register = try peer.receive()
      try peer.answer(register, with: ["registered": true])
      try peer.send(["jsonrpc": "2.0", "method": "event", "params": ["topic": "x"]])
      try peer.send(["jsonrpc": "2.0", "id": "fwd_1", "method": "slow", "params": ["n": 1]])
      try peer.send(["jsonrpc": "2.0", "id": "fwd_2", "method": "fast"])
      let first = try peer.receive()
      let second = try peer.receive()
      return (register, [first, second])
    }
    #expect(register["method"] == "provider.register")
    #expect(register["params"] == ["namespace": "test"])
    var received = events.makeAsyncIterator()
    let event = await received.next()
    #expect(event == ["method": "event", "params": ["topic": "x"]])
    // The fast call was answered while the slow one still ran.
    #expect(answers.map { $0["id"] } == ["fwd_2", "fwd_1"])
    #expect(answers[1]["result"] == ["method": "slow", "params": ["n": 1]])
    #expect(answers[0]["result"] == ["method": "fast", "params": .null])

    // The server went; the link comes back, registers again, and calls on
    // the new connection.
    async let second = onThread { () throws -> [String] in
      let peer = try server.accept()
      defer { peer.close() }
      var methods: [String] = []
      while methods.count < 2 {
        let request = try peer.receive()
        guard case .string(let method)? = request["method"] else {
          throw FakeError("not a request: \(request)")
        }
        methods.append(method)
        let result: JSONValue = method == "server.ping" ? ["pong": true] : ["registered": true]
        try peer.answer(request, with: result)
      }
      guard peer.waitForEnd() else { throw FakeError("the link did not hang up") }
      return methods.sorted()
    }
    var pong: JSONValue?
    for _ in 0..<200 where pong == nil {
      pong = try? await link.call("server.ping")
      if pong == nil { try await Task.sleep(for: .milliseconds(50)) }
    }
    #expect(pong == ["pong": true])
    link.stop()
    let methods = try await second
    #expect(methods == ["provider.register", "server.ping"])
    await #expect(throws: RPCError.self) { try await link.call("server.ping") }
  }
}

/// Runs blocking socket work on a thread of its own, off the test's executor.
private func onThread<T: Sendable>(_ body: @escaping @Sendable () throws -> T) async throws -> T {
  try await withCheckedThrowingContinuation { continuation in
    Thread.detachNewThread { continuation.resume(with: Result { try body() }) }
  }
}

struct FakeError: Error, CustomStringConvertible {
  let description: String
  init(_ description: String) { self.description = description }
}

/// A listening Unix socket in /tmp, short enough for a socket address.
struct FakeServer: Sendable {
  let path: String
  let listener: Int32

  init() throws {
    let path = "/tmp/atelier-link-\(UInt32.random(in: .min ... .max)).sock"
    unlink(path)
    let listener = socket(AF_UNIX, SOCK_STREAM, 0)
    guard listener >= 0 else { throw FakeError("socket failed") }
    var address = sockaddr_un()
    address.sun_family = sa_family_t(AF_UNIX)
    withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: path.utf8) }
    let bound = withUnsafePointer(to: &address) {
      $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
        bind(listener, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
      }
    }
    guard bound == 0, listen(listener, 4) == 0 else {
      Darwin.close(listener)
      throw FakeError("bind or listen failed")
    }
    self.path = path
    self.listener = listener
  }

  /// Waits for the link to connect, and switches it to WebSocket.
  func accept() throws -> Peer {
    var waiting = pollfd(fd: listener, events: Int16(POLLIN), revents: 0)
    guard poll(&waiting, 1, 10_000) == 1 else { throw FakeError("the link did not connect") }
    let connection = Darwin.accept(listener, nil, nil)
    guard connection >= 0 else { throw FakeError("accept failed") }
    let peer = Peer(connection)
    do {
      try peer.handshake()
    } catch {
      peer.close()
      throw error
    }
    return peer
  }

  func close() {
    Darwin.close(listener)
    unlink(path)
  }
}

/// One connection the fake server accepted, used from one thread.
final class Peer {
  private let descriptor: Int32
  private var buffer: [UInt8] = []

  init(_ descriptor: Int32) {
    self.descriptor = descriptor
    var interval = timeval(tv_sec: 10, tv_usec: 0)
    let size = socklen_t(MemoryLayout<timeval>.size)
    setsockopt(descriptor, SOL_SOCKET, SO_RCVTIMEO, &interval, size)
    var on: Int32 = 1
    setsockopt(descriptor, SOL_SOCKET, SO_NOSIGPIPE, &on, socklen_t(MemoryLayout<Int32>.size))
  }

  func handshake() throws {
    let end: [UInt8] = Array("\r\n\r\n".utf8)
    while buffer.firstRange(of: end) == nil { try fill() }
    guard let range = buffer.firstRange(of: end) else { throw FakeError("no request") }
    let head = String(decoding: buffer[..<range.lowerBound], as: UTF8.self)
    buffer.removeFirst(range.upperBound)
    let lines = head.components(separatedBy: "\r\n")
    guard lines.first == "GET /ws HTTP/1.1",
      let keyLine = lines.first(where: { $0.lowercased().hasPrefix("sec-websocket-key:") })
    else { throw FakeError("not a WebSocket request: \(head)") }
    let key = keyLine.dropFirst("sec-websocket-key:".count).trimmingCharacters(in: .whitespaces)
    let answer = [
      "HTTP/1.1 101 Switching Protocols", "Upgrade: websocket", "Connection: Upgrade",
      "Sec-WebSocket-Accept: \(WebSocket.accept(for: key))", "", "",
    ].joined(separator: "\r\n")
    try writeAll(Array(answer.utf8))
  }

  /// The next text message, skipping control frames.
  func receive() throws -> JSONValue {
    while true {
      let (opcode, payload) = try frame()
      if opcode == WebSocket.Opcode.text.rawValue { return try JSONValue(parsing: Data(payload)) }
      if opcode == WebSocket.Opcode.close.rawValue { throw FakeError("the link closed") }
    }
  }

  /// Answers a request with its id.
  func answer(_ request: JSONValue, with result: JSONValue) throws {
    guard let id = request["id"] else { throw FakeError("no id: \(request)") }
    try send(["jsonrpc": "2.0", "id": id, "result": result])
  }

  /// One unmasked text frame, as a server sends.
  func send(_ message: JSONValue) throws {
    let payload = [UInt8](message.encoded)
    var frame: [UInt8] = [0x81]
    if payload.count < 126 {
      frame.append(UInt8(payload.count))
    } else {
      frame += [126, UInt8(payload.count >> 8), UInt8(payload.count & 0xFF)]
    }
    try writeAll(frame + payload)
  }

  /// True once the link hangs up.
  func waitForEnd() -> Bool {
    var chunk = [UInt8](repeating: 0, count: 4096)
    while true {
      let count = Darwin.read(descriptor, &chunk, chunk.count)
      if count == 0 { return true }
      if count < 0 && errno != EINTR { return false }
    }
  }

  func close() { Darwin.close(descriptor) }

  /// One whole frame from the link, which masks every frame.
  private func frame() throws -> (UInt8, [UInt8]) {
    try need(2)
    let opcode = buffer[0] & 0x0F
    guard buffer[1] & 0x80 != 0 else { throw FakeError("the link sent an unmasked frame") }
    var length = Int(buffer[1] & 0x7F)
    var offset = 2
    if length == 126 {
      try need(4)
      length = Int(buffer[2]) << 8 | Int(buffer[3])
      offset = 4
    } else if length == 127 {
      try need(10)
      length = (2..<10).reduce(0) { $0 << 8 | Int(buffer[$1]) }
      offset = 10
    }
    try need(offset + 4 + length)
    let mask = Array(buffer[offset..<offset + 4])
    let payload = (0..<length).map { buffer[offset + 4 + $0] ^ mask[$0 % 4] }
    buffer.removeFirst(offset + 4 + length)
    return (opcode, payload)
  }

  private func need(_ count: Int) throws {
    while buffer.count < count { try fill() }
  }

  private func fill() throws {
    var chunk = [UInt8](repeating: 0, count: 64 * 1024)
    let count = Darwin.read(descriptor, &chunk, chunk.count)
    if count < 0 && errno == EINTR { return }
    guard count > 0 else { throw FakeError("the link hung up or went quiet") }
    buffer.append(contentsOf: chunk[..<count])
  }

  private func writeAll(_ bytes: [UInt8]) throws {
    var sent = 0
    while sent < bytes.count {
      let count = bytes[sent...].withUnsafeBytes {
        Darwin.write(descriptor, $0.baseAddress, $0.count)
      }
      if count < 0 && errno == EINTR { continue }
      guard count > 0 else { throw FakeError("write failed") }
      sent += count
    }
  }
}
