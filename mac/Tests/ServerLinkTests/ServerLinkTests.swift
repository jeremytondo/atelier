import Darwin
import Foundation
import Synchronization
import Testing

@testable import ServerLink

/// The link end to end, against a stand-in for the Atelier server's `/ws` on
/// a Unix socket of its own: dialing, the handshake, a call of the link's own
/// on connecting, a notification, forwarded calls answered concurrently,
/// word that the connection ended, connecting again after the server goes,
/// and an ended connection's `onConnect` kept off the next one.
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
      },
      onDisconnect: { _ = eventSink.yield("disconnected") })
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
    // The server hung up, after its notification.
    let ended = await received.next()
    #expect(ended == "disconnected")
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

  @Test(.timeLimit(.minutes(1)), arguments: [
    #""jsonrpc":"1.0","result":true"#,
    #""jsonrpc":"2.0""#,
    #""jsonrpc":"2.0","result":true,"error":null"#,
    #""jsonrpc":"2.0","result":null,"error":{"code":-1,"message":"no"}"#,
    #""jsonrpc":"2.0","error":{}"#,
    #""jsonrpc":"2.0","error":{"code":-1}"#,
    #""jsonrpc":"2.0","error":{"code":null,"message":"no"}"#,
    #""jsonrpc":"2.0","error":{"code":-32001.0,"message":"no","data":{"code":"refused"}}"#,
    #""jsonrpc":"2.0","err\u006fr":{"c\u006fde":-32001e0,"message":"no"}"#,
    #""jsonrpc":"2.0","error":{"code":-32001.000000000000001,"message":"no"}"#,
    #""jsonrpc":"2.0","method":"reverse","result":true"#,
    #""jsonrpc":"2.0","result":true,"result":false"#,
    #""jsonrpc":"2.0","result":true,"res\u0075lt":false"#,
    #""jsonrpc":"2.0","error":null,"error":{"code":-1,"message":"no"}"#,
    #""jsonrpc":"2.0","jsonrpc":"2.0","result":true"#,
    #""jsonrpc":"2.0","error":{"code":null,"code":-1,"message":"no"}"#,
    #""jsonrpc":"2.0","err\u006fr":{"code":-1,"c\u006fde":-32600,"message":"no"}"#,
    #""jsonrpc":"2.0","error":{"code":-1,"message":"no","data":{"code":"refused","code":"timeout"}}"#,
    #""jsonrpc":"2.0","error":{"code":-1,"message":"no","d\u0061ta":{"field":"a","fi\u0065ld":"b"}}"#,
  ])
  func malformedReplyLeavesAMutationUncertain(_ fields: String) async throws {
    let server = try FakeServer()
    defer { server.close() }
    let link = ServerLink(path: server.path)
    let (ready, signal) = AsyncStream.makeStream(of: Void.self)
    link.start(
      answer: { _, _ in
        Issue.record("A reply was dispatched as a reverse call")
        return .success(.null)
      },
      onConnect: { _ in signal.yield(()) })
    defer { link.stop() }
    async let requests = onThread { () throws -> [JSONValue] in
      let peer = try server.accept()
      defer { peer.close() }
      let pending = try [peer.receive(), peer.receive()]
      let change = try #require(pending.first { $0["method"] == "fake.mutate" })
      let other = try #require(pending.first { $0["method"] == "read" })
      guard case .int(let id)? = change["id"] else { throw FakeError("missing integer ID") }
      try peer.sendText(Data(#"{"id":\#(id),\#(fields)}"#.utf8))
      // A second answer cannot turn the rejected reply into success.
      try peer.answer(change, with: true)
      try peer.answer(other, with: "read result")
      let next = try peer.receive()
      try peer.answer(next, with: .null)
      return [change, other, next]
    }
    var connected = ready.makeAsyncIterator()
    _ = await connected.next()
    async let read = link.call("read")
    do throws(RPCError) {
      _ = try await link.call("fake.mutate")
      Issue.record("Accepted a malformed response")
    } catch {
      #expect(error.code == .unavailable)
      #expect(error.message.contains("may have"))
    }
    let value = try await read
    #expect(value == "read result")
    #expect(try await link.call("check") == .null)
    let seen = try await requests
    #expect(seen.map { $0["method"] } == ["fake.mutate", "read", "check"])
  }

  @Test(.timeLimit(.minutes(1)))
  func concurrentRepliesOnlyReachTheirCallers() async throws {
    let server = try FakeServer()
    defer { server.close() }
    let link = ServerLink(path: server.path)
    let (events, signal) = AsyncStream.makeStream(of: String.self)
    link.start(
      answer: { method, _ in .success(.string(method)) },
      onConnect: { _ in signal.yield("ready") },
      onNotification: { method, _ in signal.yield(method) })
    defer { link.stop() }
    async let reverse = onThread { () throws -> JSONValue in
      let peer = try server.accept()
      defer { peer.close() }
      let first = try peer.receive()
      let second = try peer.receive()
      // Both integer IDs are pending. Neither a stray success nor a bad
      // reply with a number that rounds to one of them may finish a call.
      for token in [
        "1.0000000000000001", "0.99999999999999999", "1.0", "1e0", "1e99999",
        "9223372036854775808", "2.0", "2e0", #""2""#,
      ] {
        try peer.sendText(Data(#"{"jsonrpc":"2.0","\u0069d":\#(token),"result":"stray"}"#.utf8))
        try peer.sendText(Data(#"{"jsonrpc":"2.0","id":\#(token)}"#.utf8))
      }
      try peer.sendText(Data(#"{"jsonrpc":"2.0","id":1,"result":"#.utf8))
      try peer.sendText(Data(#"{"jsonrpc":"2.0","id":2,"id":1,"result":"stray"}"#.utf8))
      try peer.sendText(Data(#"{"jsonrpc":"2.0","id":1,"\u0069d":2,"result":"stray"}"#.utf8))
      try peer.sendText(Data(#"{"jsonrpc":"2.0","id":1,"error":{"code":-1,"code":-32600,"message":"no"},"id":2}"#.utf8))
      try peer.sendText(Data(#"{"jsonrpc":"2.0","id":1,"method":"a","method":"b"}"#.utf8))
      try peer.send(["jsonrpc": "2.0", "id": true, "method": "invalid"])
      try peer.send(["jsonrpc": "2.0", "id": true, "result": "stray"])
      try peer.send(["jsonrpc": "2.0", "id": 99, "result": "stray"])
      try peer.send(["jsonrpc": "2.0", "id": "1", "result": "stray"])
      try peer.send(["jsonrpc": "2.0", "result": "stray"])
      try peer.send(["jsonrpc": "2.0", "id": .null, "result": "stray"])
      try peer.send(["jsonrpc": "2.0", "id": .null, "error": ["code": -32600, "message": "bad"]])
      try peer.send(["jsonrpc": "2.0", "id": .null, "error": ["code": -32001, "message": "no"]])
      try peer.send(["jsonrpc": "2.0", "method": ""])
      try peer.send(["jsonrpc": "2.0", "id": 1, "method": ""])
      try peer.send(["jsonrpc": "2.0", "method": "event"])
      try peer.send(["jsonrpc": "2.0", "id": "fwd_1", "method": "reverse"])
      let answer = try peer.receive()
      try peer.answer(second, with: try #require(second["method"]))
      try peer.answer(second, with: "duplicate")
      try peer.answer(first, with: try #require(first["method"]))
      let denied = try peer.receive()
      let id = try #require(denied["id"])
      try peer.send([
        "jsonrpc": "2.0", "id": id,
        "error": ["code": -32001, "message": "no", "data": ["code": "refused"]],
      ])
      return answer
    }
    var received = events.makeAsyncIterator()
    #expect(await received.next() == "ready")
    async let a = link.call("a")
    async let b = link.call("b")
    let answers = try await [a, b]
    #expect(answers == ["a", "b"])
    #expect(await received.next() == "event")
    await #expect(throws: RPCError(.refused, "no")) { try await link.call("denied") }
    let answer = try await reverse
    #expect(answer["id"] == "fwd_1")
    #expect(answer["result"] == "reverse")
  }

  /// The server hangs up right after the handshake, while `onConnect` still
  /// runs: the link cancels it before `onDisconnect`, and a call it makes
  /// once the next connection is up fails rather than reach that one.
  @Test(.timeLimit(.minutes(1)))
  func anEndedConnectionsOnConnectNeverReachesTheNext() async throws {
    let server = try FakeServer()
    defer { server.close() }
    let (events, eventSink) = AsyncStream.makeStream(of: String.self)
    let attempts = Mutex(0)
    let parked = Mutex<CheckedContinuation<Void, Never>?>(nil)
    let link = ServerLink(path: server.path)
    link.start(
      answer: { _, _ in .success(.null) },
      onConnect: { link in
        let attempt = attempts.withLock { count in
          count += 1
          return count
        }
        guard attempt == 1 else {
          _ = eventSink.yield("connected again")
          return
        }
        // Held until the test lets it go; a continuation, as cancelling
        // does not end its wait.
        await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
          parked.withLock { $0 = continuation }
          _ = eventSink.yield("setting up")
        }
        let outcome: String
        do throws(RPCError) {
          _ = try await link.call("stale")
          outcome = "reached the server"
        } catch {
          outcome = error.code == .unavailable ? "unavailable" : error.message
        }
        _ = eventSink.yield("cancelled: \(Task.isCancelled), stale call: \(outcome)")
      },
      onDisconnect: { _ = eventSink.yield("disconnected") })
    defer { link.stop() }

    try await onThread { try server.accept().close() }
    async let next = onThread { () throws -> JSONValue in
      let peer = try server.accept()
      defer { peer.close() }
      let request = try peer.receive()
      try peer.answer(request, with: ["pong": true])
      return request
    }
    var received = events.makeAsyncIterator()
    var seen: Set<String> = []
    while !(seen.contains("setting up") && seen.contains("connected again")),
      let event = await received.next()
    {
      seen.insert(event)
    }
    #expect(seen == ["setting up", "disconnected", "connected again"])

    // The next connection is up; the first's onConnect goes on.
    parked.withLock { $0 }?.resume()
    let stale = await received.next()
    #expect(stale == "cancelled: true, stale call: unavailable")
    #expect(try await link.call("server.ping") == ["pong": true])
    let request = try await next
    #expect(request["method"] == "server.ping")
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

  func send(_ message: JSONValue) throws {
    try sendText(message.encoded)
  }

  /// One unmasked text frame, as a server sends.
  func sendText(_ data: Data) throws {
    let payload = [UInt8](data)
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
