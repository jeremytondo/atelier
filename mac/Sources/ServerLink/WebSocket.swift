import CryptoKit
import Foundation

/// The client side of RFC 6455 that the link to the Atelier server needs, with
/// no I/O: the opening handshake, and frames in each direction. Foundation's
/// WebSocket task cannot dial a Unix socket, so `ServerLink` speaks this over
/// one itself. No extension is ever offered, so frames carry no reserved bits.
enum WebSocket {
  /// The GUID every server appends to the client's key, from RFC 6455.
  static let guid = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

  /// A fresh `Sec-WebSocket-Key`: 16 random bytes in base64.
  static func newKey() -> String {
    Data((0..<16).map { _ in UInt8.random(in: .min ... .max) }).base64EncodedString()
  }

  /// The opening request for `path`. The host is a placeholder, since a Unix
  /// socket has none, but HTTP/1.1 requires the header.
  static func handshakeRequest(path: String, key: String) -> Data {
    Data(
      [
        "GET \(path) HTTP/1.1",
        "Host: localhost",
        "Upgrade: websocket",
        "Connection: Upgrade",
        "Sec-WebSocket-Key: \(key)",
        "Sec-WebSocket-Version: 13",
        "", "",
      ].joined(separator: "\r\n").utf8)
  }

  /// The `Sec-WebSocket-Accept` a server must answer `key` with.
  static func accept(for key: String) -> String {
    Data(Insecure.SHA1.hash(data: Data((key + guid).utf8))).base64EncodedString()
  }

  /// Checks the server's answer to the opening request, up to and without
  /// the blank line that ends it. Nil when the server switched protocols as
  /// asked, and otherwise why not.
  static func handshakeProblem(head: String, key: String) -> String? {
    let lines = head.components(separatedBy: "\r\n")
    let status = lines.first?.split(separator: " ", maxSplits: 2) ?? []
    guard status.count >= 2, status[0].hasPrefix("HTTP/1."), status[1] == "101" else {
      return "the server answered \(lines.first ?? "nothing") instead of switching to WebSocket"
    }
    // A header given more than once is one list, as RFC 9110 reads it, so
    // two accept values are not the one expected.
    var headers: [String: String] = [:]
    for line in lines.dropFirst() {
      guard let colon = line.firstIndex(of: ":") else { continue }
      let name = line[..<colon].trimmingCharacters(in: .whitespaces).lowercased()
      let value = line[line.index(after: colon)...].trimmingCharacters(in: .whitespaces)
      headers[name] = headers[name].map { "\($0), \(value)" } ?? value
    }
    guard headers["upgrade"]?.lowercased() == "websocket",
      headers["connection"]?.lowercased().split(separator: ",").contains(where: {
        $0.trimmingCharacters(in: .whitespaces) == "upgrade"
      }) == true
    else { return "the server's answer lacks the Upgrade and Connection headers" }
    guard headers["sec-websocket-accept"] == accept(for: key) else {
      return "the server's Sec-WebSocket-Accept does not match the key"
    }
    guard headers["sec-websocket-extensions"] == nil else {
      return "the server chose an extension that was not offered"
    }
    guard headers["sec-websocket-protocol"] == nil else {
      return "the server chose a subprotocol that was not offered"
    }
    return nil
  }

  enum Opcode: UInt8 {
    case continuation = 0x0
    case text = 0x1
    case binary = 0x2
    case close = 0x8
    case ping = 0x9
    case pong = 0xA

    var isControl: Bool { rawValue >= 0x8 }
  }

  /// One whole, unfragmented frame from the client, which RFC 6455 requires
  /// to be masked.
  static func frame(
    _ opcode: Opcode, _ payload: Data,
    mask: [UInt8] = (0..<4).map { _ in UInt8.random(in: .min ... .max) }
  ) -> Data {
    precondition(mask.count == 4)
    var frame = Data([0x80 | opcode.rawValue])
    let count = payload.count
    switch count {
    case ..<126:
      frame.append(0x80 | UInt8(count))
    case ..<65536:
      frame.append(0x80 | 126)
      frame.append(contentsOf: [UInt8(count >> 8), UInt8(count & 0xFF)])
    default:
      frame.append(0x80 | 127)
      frame.append(contentsOf: (0..<8).reversed().map { UInt8((UInt64(count) >> ($0 * 8)) & 0xFF) })
    }
    frame.append(contentsOf: mask)
    frame.append(contentsOf: payload.enumerated().map { $1 ^ mask[$0 % 4] })
    return frame
  }

  /// A close frame with a status code and a reason.
  static func closeFrame(code: UInt16, reason: String = "") -> Data {
    frame(.close, Data([UInt8(code >> 8), UInt8(code & 0xFF)]) + Data(reason.utf8.prefix(123)))
  }

  /// What the server said: a whole message, or a control frame.
  enum Message: Equatable {
    case text(Data)
    case binary(Data)
    case ping(Data)
    case pong(Data)
    /// The server is closing, with its status code if it gave one.
    case close(code: UInt16?, reason: String)
  }

  enum FrameError: Error, Equatable {
    /// The server broke the protocol; the connection must end with 1002.
    case protocolError(String)
    /// A message over the limit; the connection must end with 1009.
    case tooLarge
  }

  /// Reassembles the server's frames into messages as bytes arrive, however
  /// they are split.
  struct Decoder {
    let limit: Int
    private var buffer: [UInt8] = []
    private var start = 0
    /// The kind of a fragmented message still arriving, its payload so far,
    /// and how many frames it came in.
    private var partial: Opcode?
    private var assembled: [UInt8] = []
    private var fragments = 0

    /// Far more frames than the server ever splits a message into.
    static let fragmentLimit = 1024

    init(limit: Int) { self.limit = limit }

    mutating func append(_ bytes: some Sequence<UInt8>) {
      if start > 0 {
        buffer.removeFirst(start)
        start = 0
      }
      buffer.append(contentsOf: bytes)
    }

    /// The next message, or nil until more bytes arrive.
    mutating func next() throws(FrameError) -> Message? {
      while let frame = try nextFrame() {
        let (fin, opcode, payload) = frame
        if opcode.isControl {
          switch opcode {
          case .ping: return .ping(Data(payload))
          case .pong: return .pong(Data(payload))
          default:
            guard payload.count != 1 else {
              throw .protocolError("a close frame's payload cannot be one byte")
            }
            let code = payload.count >= 2 ? UInt16(payload[0]) << 8 | UInt16(payload[1]) : nil
            return .close(code: code, reason: String(decoding: payload.dropFirst(2), as: UTF8.self))
          }
        }
        switch (opcode, partial) {
        case (.continuation, nil):
          throw .protocolError("a continuation frame with no message to continue")
        case (.continuation, let kind?):
          fragments += 1
          guard fragments <= Self.fragmentLimit else {
            throw .protocolError("a message came in more than \(Self.fragmentLimit) frames")
          }
          guard assembled.count + payload.count <= limit else { throw .tooLarge }
          assembled.append(contentsOf: payload)
          guard fin else { continue }
          let data = assembled
          partial = nil
          assembled = []
          return Self.message(kind, data)
        case (_, nil):
          guard fin else {
            partial = opcode
            assembled = payload
            fragments = 1
            continue
          }
          return Self.message(opcode, payload)
        case (_, .some):
          throw .protocolError("a new message began before the last one ended")
        }
      }
      return nil
    }

    private static func message(_ kind: Opcode, _ bytes: [UInt8]) -> Message {
      kind == .text ? .text(Data(bytes)) : .binary(Data(bytes))
    }

    /// The next whole frame, consumed, or nil when not all of it is here yet.
    private mutating func nextFrame() throws(FrameError) -> (Bool, Opcode, [UInt8])? {
      let available = buffer.count - start
      guard available >= 2 else { return nil }
      let first = buffer[start]
      let second = buffer[start + 1]
      guard first & 0x70 == 0 else { throw .protocolError("a frame set reserved bits") }
      guard let opcode = Opcode(rawValue: first & 0x0F) else {
        throw .protocolError("an unknown opcode \(first & 0x0F)")
      }
      guard second & 0x80 == 0 else { throw .protocolError("the server masked a frame") }
      let fin = first & 0x80 != 0
      var header = 2
      var length = UInt64(second & 0x7F)
      if length == 126 {
        guard available >= 4 else { return nil }
        length = UInt64(buffer[start + 2]) << 8 | UInt64(buffer[start + 3])
        header = 4
      } else if length == 127 {
        guard available >= 10 else { return nil }
        length = (0..<8).reduce(UInt64(0)) { $0 << 8 | UInt64(buffer[start + 2 + $1]) }
        header = 10
        guard length >> 63 == 0 else { throw .protocolError("a frame length's top bit was set") }
      }
      if opcode.isControl {
        guard fin, length <= 125 else {
          throw .protocolError("a control frame was fragmented or over 125 bytes")
        }
      }
      guard length <= UInt64(limit) else { throw .tooLarge }
      guard available >= header + Int(length) else { return nil }
      let from = start + header
      let payload = Array(buffer[from..<from + Int(length)])
      start = from + Int(length)
      return (fin, opcode, payload)
    }
  }
}
