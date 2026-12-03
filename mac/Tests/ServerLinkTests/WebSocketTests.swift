import Foundation
import Testing

@testable import ServerLink

/// The opening handshake and frames, against RFC 6455's own examples where
/// it gives them.
@Suite struct WebSocketTests {
  private let key = "dGhlIHNhbXBsZSBub25jZQ=="
  private let accept = "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="

  private func head(_ lines: String...) -> String { lines.joined(separator: "\r\n") }

  @Test func theAcceptValueIsTheRFCs() {
    #expect(WebSocket.accept(for: key) == accept)
  }

  @Test func theRequestAsksForThePathAndAnUpgrade() {
    let request = String(decoding: WebSocket.handshakeRequest(path: "/ws", key: key), as: UTF8.self)
    #expect(request.hasPrefix("GET /ws HTTP/1.1\r\n"))
    #expect(request.hasSuffix("\r\n\r\n"))
    for line in [
      "Host: localhost", "Upgrade: websocket", "Connection: Upgrade", "Sec-WebSocket-Key: \(key)",
      "Sec-WebSocket-Version: 13",
    ] {
      #expect(request.contains("\r\n\(line)\r\n"))
    }
  }

  @Test func aNewKeyIsSixteenRandomBytes() {
    let one = WebSocket.newKey()
    #expect(Data(base64Encoded: one)?.count == 16)
    #expect(one != WebSocket.newKey())
  }

  @Test func theServersSwitchIsAccepted() {
    let answer = head(
      "HTTP/1.1 101 Switching Protocols", "Upgrade: websocket", "Connection: Upgrade",
      "Sec-WebSocket-Accept: \(accept)")
    #expect(WebSocket.handshakeProblem(head: answer, key: key) == nil)
    // Header names and the Connection list are case-insensitive.
    let shouted = head(
      "HTTP/1.1 101 Switching Protocols", "UPGRADE: WebSocket", "connection: keep-alive, upgrade",
      "sec-websocket-accept: \(accept)")
    #expect(WebSocket.handshakeProblem(head: shouted, key: key) == nil)
    // A header given twice is one list.
    let split = head(
      "HTTP/1.1 101 Switching Protocols", "Upgrade: websocket", "Connection: keep-alive",
      "Connection: Upgrade", "Sec-WebSocket-Accept: \(accept)")
    #expect(WebSocket.handshakeProblem(head: split, key: key) == nil)
  }

  @Test(arguments: [
    "HTTP/1.1 403 Forbidden\r\nContent-Type: application/json",
    "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=",
    "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: wrong",
    "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\nSec-WebSocket-Extensions: permessage-deflate",
    "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\nSec-WebSocket-Protocol: jsonrpc",
    "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=",
    "",
  ])
  func anythingElseIsRefused(answer: String) {
    #expect(WebSocket.handshakeProblem(head: answer, key: key) != nil)
  }

  @Test func clientFramesAreMasked() {
    // RFC 6455, section 5.7: a masked "Hello".
    let frame = WebSocket.frame(.text, Data("Hello".utf8), mask: [0x37, 0xFA, 0x21, 0x3D])
    #expect(
      [UInt8](frame) == [0x81, 0x85, 0x37, 0xFA, 0x21, 0x3D, 0x7F, 0x9F, 0x4D, 0x51, 0x58])
  }

  @Test(arguments: [(125, 2), (126, 4), (65535, 4), (65536, 10)])
  func lengthsTakeTheShortestForm(count: Int, header: Int) {
    let frame = [UInt8](WebSocket.frame(.binary, Data(count: count), mask: [0, 0, 0, 0]))
    #expect(frame.count == header + 4 + count)
    switch header {
    case 2: #expect(frame[1] == 0x80 | UInt8(count))
    case 4:
      #expect(frame[1] == 0x80 | 126)
      #expect(Int(frame[2]) << 8 | Int(frame[3]) == count)
    default:
      #expect(frame[1] == 0x80 | 127)
      #expect(frame[2..<10].reduce(0) { $0 << 8 | Int($1) } == count)
    }
  }

  @Test func aCloseFrameCarriesItsCode() {
    let frame = [UInt8](WebSocket.closeFrame(code: 1002))
    #expect(frame[0] == 0x88)
    #expect(frame[1] == 0x82)
    let mask = Array(frame[2..<6])
    #expect([frame[6] ^ mask[0], frame[7] ^ mask[1]] == [0x03, 0xEA])
  }

  @Test func serverFramesBecomeMessagesHoweverTheyArrive() throws {
    // A text message in two fragments with a ping between them, then a
    // binary message with a 16-bit length, then a close.
    var bytes: [UInt8] = [0x01, 0x03] + Array("Hel".utf8)
    bytes += [0x89, 0x02] + Array("hi".utf8)
    bytes += [0x80, 0x02] + Array("lo".utf8)
    bytes += [0x82, 126, 0x01, 0x00] + [UInt8](repeating: 7, count: 256)
    bytes += [0x88, 0x05, 0x03, 0xE8] + Array("bye".utf8)
    let expected: [WebSocket.Message] = [
      .ping(Data("hi".utf8)), .text(Data("Hello".utf8)),
      .binary(Data(repeating: 7, count: 256)), .close(code: 1000, reason: "bye"),
    ]

    for chunk in [1, 3, bytes.count] {
      var decoder = WebSocket.Decoder(limit: 1024)
      var messages: [WebSocket.Message] = []
      for start in stride(from: 0, to: bytes.count, by: chunk) {
        decoder.append(bytes[start..<min(start + chunk, bytes.count)])
        while let message = try decoder.next() { messages.append(message) }
      }
      #expect(messages == expected, "in chunks of \(chunk)")
    }
  }

  @Test func aCloseWithoutACodeHasNone() throws {
    var decoder = WebSocket.Decoder(limit: 1024)
    decoder.append([0x88, 0x00])
    #expect(try decoder.next() == .close(code: nil, reason: ""))
  }

  private static let oversizedPing: [UInt8] =
    [0x89, 126, 0x00, 0x7E] + [UInt8](repeating: 0, count: 126)
  private static let protocolErrors: [[UInt8]] = [
    [0x81, 0x81, 0, 0, 0, 0, 0x41],  // masked by the server
    [0xC1, 0x00],  // a reserved bit
    [0x83, 0x00],  // an unknown opcode
    [0x80, 0x00],  // a continuation of nothing
    [0x01, 0x00, 0x01, 0x00],  // a new message inside another
    [0x09, 0x00],  // a fragmented ping
    oversizedPing,  // a ping over 125 bytes
    [0x88, 0x01, 0x03],  // a one-byte close payload
  ]

  @Test(arguments: protocolErrors)
  func protocolErrorsAreReported(bytes: [UInt8]) {
    var decoder = WebSocket.Decoder(limit: 1024)
    decoder.append(bytes)
    let error = #expect(throws: WebSocket.FrameError.self) {
      while try decoder.next() != nil {}
    }
    guard case .protocolError? = error else {
      Issue.record("got \(String(describing: error)), want a protocol error")
      return
    }
  }

  @Test func aMessageOverTheLimitIsRefused() {
    var single = WebSocket.Decoder(limit: 4)
    single.append([0x81, 0x05] + Array("Hello".utf8))
    #expect(throws: WebSocket.FrameError.tooLarge) { try single.next() }

    var fragmented = WebSocket.Decoder(limit: 4)
    fragmented.append([0x01, 0x03] + Array("Hel".utf8) + [0x80, 0x02] + Array("lo".utf8))
    #expect(throws: WebSocket.FrameError.tooLarge) { try fragmented.next() }
  }

  @Test func aMessageInTooManyFramesIsRefused() {
    // A text frame that isn't the last, then empty continuations past the limit.
    var decoder = WebSocket.Decoder(limit: 1 << 20)
    decoder.append([0x01, 0x00] + [UInt8](repeating: 0, count: 2 * WebSocket.Decoder.fragmentLimit))
    #expect(throws: WebSocket.FrameError.protocolError("a message came in more than 1024 frames")) {
      try decoder.next()
    }
  }

  @Test func reconnectingWaitsLongerEachTimeUpToACeiling() {
    var backoff = Backoff()
    #expect((0..<9).map { _ in backoff.next() } == [0.5, 1, 2, 4, 8, 16, 30, 30, 30])
    backoff.reset()
    #expect(backoff.next() == 0.5)
  }
}
