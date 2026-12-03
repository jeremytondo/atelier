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

/// A JSON-RPC error as the Atelier server reads it: the numeric code, and
/// the readable string code in `data.code` that callers branch on. The
/// server passes a provider's error through only when `data.code` is one of
/// its codes, so these are the only ones there are.
public struct RPCError: Error, Equatable, Sendable {
  public enum Code: String, Sendable {
    case badRequest = "bad_request"
    case notFound = "not_found"
    case notSupported = "not_supported"
    case refused
    case timeout
    case unavailable
    case `internal`

    /// The JSON-RPC number the server gives each code.
    var number: Int {
      switch self {
      case .badRequest: -32602
      case .notFound: -32004
      case .notSupported: -32005
      case .refused: -32001
      case .timeout: -32002
      case .unavailable: -32003
      case .internal: -32603
      }
    }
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

  /// The error object of an answer to one of the link's own calls. A code
  /// in `data.code` the link does not know is `internal`.
  init(response error: JSONValue) {
    var code = Code.internal
    if case .string(let name)? = error["data"]?["code"], let known = Code(rawValue: name) {
      code = known
    }
    var message = "The Atelier server answered with an error."
    if case .string(let text)? = error["message"] { message = text }
    var field: String?
    if case .string(let name)? = error["data"]?["field"] { field = name }
    self.init(code, message, field: field)
  }

  var json: JSONValue {
    var data: [String: JSONValue] = ["code": .string(code.rawValue)]
    if let field { data["field"] = .string(field) }
    return ["code": .int(code.number), "message": .string(message), "data": .object(data)]
  }
}

/// One JSON-RPC message from the server.
enum RPCMessage: Equatable {
  /// A call to answer, such as one forwarded with an id like `fwd_42`.
  case request(id: JSONValue, method: String, params: JSONValue?)
  /// A request without an id, which wants no answer, such as an event.
  case notification(method: String, params: JSONValue?)
  /// The answer to a call the link made: a result, or an error object.
  case response(id: JSONValue, result: JSONValue?, error: JSONValue?)

  /// Nil for anything that is not a JSON-RPC 2.0 object.
  init?(_ data: Data) {
    guard case .object(let object)? = try? JSONValue(parsing: data),
      object["jsonrpc"] == "2.0"
    else { return nil }
    if case .string(let method)? = object["method"] {
      guard let id = object["id"], id != .null else {
        self = .notification(method: method, params: object["params"])
        return
      }
      self = .request(id: id, method: method, params: object["params"])
    } else if let id = object["id"] {
      self = .response(id: id, result: object["result"], error: object["error"])
    } else {
      return nil
    }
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
