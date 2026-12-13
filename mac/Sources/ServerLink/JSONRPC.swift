import Foundation

/// Any JSON value, kept exactly: params and results pass through the link
/// without a type of their own, and integers stay integers.
public enum JSONValue: Equatable, Sendable, Codable {
  case null
  case bool(Bool)
  case int(Int)
  case double(Double)
  case string(String)
  case array([JSONValue])
  case object([String: JSONValue])

  public init(from decoder: any Decoder) throws {
    let container = try decoder.singleValueContainer()
    if container.decodeNil() {
      self = .null
    } else if let value = try? container.decode(Bool.self) {
      self = .bool(value)
    } else if let value = try? container.decode(Int.self) {
      self = .int(value)
    } else if let value = try? container.decode(Double.self) {
      self = .double(value)
    } else if let value = try? container.decode(String.self) {
      self = .string(value)
    } else if let value = try? container.decode([JSONValue].self) {
      self = .array(value)
    } else {
      self = .object(try container.decode([String: JSONValue].self))
    }
  }

  public func encode(to encoder: any Encoder) throws {
    var container = encoder.singleValueContainer()
    switch self {
    case .null: try container.encodeNil()
    case .bool(let value): try container.encode(value)
    case .int(let value): try container.encode(value)
    case .double(let value): try container.encode(value)
    case .string(let value): try container.encode(value)
    case .array(let value): try container.encode(value)
    case .object(let value): try container.encode(value)
    }
  }

  public init(parsing data: Data) throws {
    self = try JSONDecoder().decode(JSONValue.self, from: data)
  }

  /// Compact, with sorted keys, so the same value always encodes the same.
  public var encoded: Data {
    let encoder = JSONEncoder()
    encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
    // Every case encodes; nothing here can fail.
    return (try? encoder.encode(self)) ?? Data("null".utf8)
  }

  public subscript(key: String) -> JSONValue? {
    guard case .object(let object) = self else { return nil }
    return object[key]
  }
}

extension JSONValue: ExpressibleByStringLiteral, ExpressibleByIntegerLiteral,
  ExpressibleByBooleanLiteral, ExpressibleByArrayLiteral, ExpressibleByDictionaryLiteral
{
  public init(stringLiteral value: String) { self = .string(value) }
  public init(integerLiteral value: Int) { self = .int(value) }
  public init(booleanLiteral value: Bool) { self = .bool(value) }
  public init(arrayLiteral elements: JSONValue...) { self = .array(elements) }
  public init(dictionaryLiteral elements: (String, JSONValue)...) {
    self = .object(Dictionary(elements, uniquingKeysWith: { $1 }))
  }
}

/// A JSON-RPC error as the Atelier server reads it: the readable string code
/// in `data.code` that callers branch on. The server passes a provider's
/// error through only when `data.code` is one of its codes, so these are the
/// only ones there are, and gives it the numeric code that goes with it.
public struct RPCError: Error, Equatable, Sendable {
  public enum Code: String, Sendable {
    case badRequest = "bad_request"
    case notFound = "not_found"
    case notSupported = "not_supported"
    case refused
    case timeout
    case unavailable
    case `internal`
  }

  public let code: Code
  public let message: String
  /// The param to blame, when one is.
  public let field: String?

  public init(_ code: Code, _ message: String, field: String? = nil) {
    self.code = code
    self.message = message
    self.field = field
  }

  /// Parse and invalid-request errors can precede identification of the
  /// request. They need neither a request ID nor Atelier's readable code.
  init?(response error: JSONValue, nullID: Bool = false) {
    guard case .int(let number)? = error["code"], case .string(let message)? = error["message"] else {
      return nil
    }
    let protocolError = number == -32700 || number == -32600
    var code: Code = protocolError ? .badRequest : .internal
    if case .string(let name)? = error["data"]?["code"], !name.isEmpty {
      code = Code(rawValue: name) ?? .internal
    }
    guard !nullID || (protocolError && code == .badRequest) else { return nil }
    var field: String?
    if case .string(let name)? = error["data"]?["field"] { field = name }
    self.init(code, message, field: field)
  }

  /// The numeric code is JSON-RPC's generic server error: the server reads
  /// `data.code` and gives the caller the number that goes with it.
  var json: JSONValue {
    var data: [String: JSONValue] = ["code": .string(code.rawValue)]
    if let field { data["field"] = .string(field) }
    return ["code": -32000, "message": .string(message), "data": .object(data)]
  }
}

/// One JSON-RPC message from the server.
enum RPCMessage: Equatable {
  /// A call to answer, such as one forwarded with an id like `fwd_42`.
  case request(id: JSONValue, method: String, params: JSONValue?)
  /// A request without an id, which wants no answer, such as an event.
  case notification(method: String, params: JSONValue?)
  /// The answer to a call the link made: a result, or an error object.
  case response(id: JSONValue, outcome: Result<JSONValue, RPCError>)
  /// Only this ID can be failed on a shared connection.
  case invalidResponse(id: Int)

  init?(_ data: Data) {
    // WebSocket text is UTF-8. Avoid Foundation auto-detecting UTF-16 or
    // UTF-32 while the envelope check below reads the original bytes.
    guard !data.prefix(4).contains(0),
      case .object(let object)? = try? JSONValue(parsing: data)
    else { return nil }
    let check = Self.checkEnvelope(object, in: data)
    guard check != .invalidID else { return nil }
    let result = object["result"]
    let error = object["error"]
    if object["method"] != nil, result == nil, error == nil {
      // A reverse call shares no ID space with our own calls. Even a
      // malformed one cannot be an answer to a pending request.
      guard check == .valid, object["jsonrpc"] == "2.0", case .string(let method)? = object["method"],
        !method.isEmpty
      else { return nil }
      guard let id = object["id"] else {
        self = .notification(method: method, params: object["params"])
        return
      }
      switch id {
      case .int, .string: self = .request(id: id, method: method, params: object["params"])
      default: return nil
      }
      return
    }
    guard let id = object["id"] else { return nil }
    switch id {
    case .int, .string, .null: break
    default: return nil
    }
    if check == .valid, object["jsonrpc"] == "2.0", object["method"] == nil {
      if let result, error == nil, id != .null {
        self = .response(id: id, outcome: .success(result))
        return
      }
      if result == nil, let error, let failure = RPCError(response: error, nullID: id == .null) {
        self = .response(id: id, outcome: .failure(failure))
        return
      }
    }
    guard case .int(let number) = id else { return nil }
    self = .invalidResponse(id: number)
  }

  private enum EnvelopeCheck { case valid, malformed, invalidID }

  /// Foundation can collapse repeated keys and round fractions to integers.
  /// Check the original tokens in the envelope, error and error.data only.
  /// A second or inexact ID makes even a malformed reply unassignable.
  private static func checkEnvelope(_ object: [String: JSONValue], in data: Data) -> EnvelopeCheck {
    func matchesInteger(_ number: Int, at start: Int) -> Bool {
      // JSON syntax is already validated. Whitespace, a comma or the end
      // of the object terminates a number in a member value.
      let value = data[start...].drop(while: { $0 <= 0x20 })
      let token = value.prefix { $0 > 0x20 && $0 != UInt8(ascii: ",") && $0 != UInt8(ascii: "}") }
      return token.elementsEqual(String(number).utf8)
    }

    var result = EnvelopeCheck.valid
    // Each checked object has a set. At greater depth, skip opaque values.
    var names = [Set<String>()]
    var inspectChild = false
    var depth = 0
    var index = data.startIndex
    var quoted = index..<index
    let decoder = JSONDecoder()
    while index < data.endIndex {
      let byte = data[index]
      index += 1
      switch byte {
      case UInt8(ascii: "\""):
        let start = index - 1
        while index < data.endIndex {
          let character = data[index]
          index += 1
          if character == UInt8(ascii: "\"") { break }
          if character == UInt8(ascii: "\\") { index += 1 }
        }
        quoted = start..<index
      case UInt8(ascii: ":") where depth > 0 && depth == names.count:
        // Decode the key so escaped spellings count as the same name.
        guard let key = try? decoder.decode(String.self, from: data[quoted]) else { return .invalidID }
        if !names[depth - 1].insert(key).inserted {
          if depth == 1 && key == "id" { return .invalidID }
          result = .malformed
        }
        if depth == 1, key == "id", case .int(let id)? = object["id"],
          !matchesInteger(id, at: index)
        {
          return .invalidID
        }
        if depth == 2, key == "code", case .int(let code)? = object["error"]?["code"],
          !matchesInteger(code, at: index)
        {
          result = .malformed
        }
        inspectChild = (depth == 1 && key == "error") || (depth == 2 && key == "data")
      case UInt8(ascii: "{"), UInt8(ascii: "["):
        if depth == names.count && inspectChild && byte == UInt8(ascii: "{") {
          names.append([])
        }
        depth += 1
      case UInt8(ascii: "}"), UInt8(ascii: "]"):
        depth -= 1
        if depth == 0 { return result }
        if depth < names.count { names.removeLast() }
      default: break
      }
    }
    return result
  }

  /// A call from the link to the server.
  static func encodeRequest(id: Int, method: String, params: JSONValue?) -> Data {
    var object: [String: JSONValue] = ["jsonrpc": "2.0", "id": .int(id), "method": .string(method)]
    if let params { object["params"] = params }
    return JSONValue.object(object).encoded
  }

  /// The answer to a call the server sent, carrying its id.
  static func encodeResponse(id: JSONValue, _ outcome: Result<JSONValue, RPCError>) -> Data {
    var object: [String: JSONValue] = ["jsonrpc": "2.0", "id": id]
    switch outcome {
    case .success(let result): object["result"] = result
    case .failure(let error): object["error"] = error.json
    }
    return JSONValue.object(object).encoded
  }
}
