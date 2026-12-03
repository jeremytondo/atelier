import Foundation
import Testing

@testable import ServerLink

/// JSON-RPC messages as the Atelier server sends and reads them.
@Suite struct JSONRPCTests {
  private func json(_ text: String) throws -> JSONValue { try JSONValue(parsing: Data(text.utf8)) }

  @Test func valuesKeepTheirKinds() throws {
    let value = try json(#"{"a":1,"b":1.5,"c":true,"d":null,"e":["x"],"f":{"g":-2}}"#)
    let expected: JSONValue = .object([
      "a": .int(1), "b": .double(1.5), "c": .bool(true), "d": .null, "e": .array([.string("x")]),
      "f": .object(["g": .int(-2)]),
    ])
    #expect(value == expected)
    #expect(String(decoding: value.encoded, as: UTF8.self) == #"{"a":1,"b":1.5,"c":true,"d":null,"e":["x"],"f":{"g":-2}}"#)
  }

  @Test func aForwardedCallIsARequest() throws {
    let message = RPCMessage(
      Data(#"{"jsonrpc":"2.0","id":"fwd_42","method":"mac.notify","params":{"title":"hi"}}"#.utf8))
    #expect(message == .request(id: "fwd_42", method: "mac.notify", params: ["title": "hi"]))
    let bare = RPCMessage(Data(#"{"jsonrpc":"2.0","id":"fwd_7","method":"mac.window.list"}"#.utf8))
    #expect(bare == .request(id: "fwd_7", method: "mac.window.list", params: nil))
  }

  @Test func otherMessagesAreToldApart() {
    #expect(
      RPCMessage(Data(#"{"jsonrpc":"2.0","method":"event","params":{}}"#.utf8))
        == .notification(method: "event", params: [:]))
    #expect(
      RPCMessage(Data(#"{"jsonrpc":"2.0","id":1,"result":{"registered":true}}"#.utf8))
        == .response(id: 1, result: ["registered": true], error: nil))
    #expect(RPCMessage(Data(#"{"id":1,"result":{}}"#.utf8)) == nil)
    #expect(RPCMessage(Data("not json".utf8)) == nil)
    #expect(RPCMessage(Data("[1]".utf8)) == nil)
  }

  @Test func answersCarryTheCallsID() throws {
    let result = RPCMessage.encodeResponse(id: "fwd_42", .success(["delivered": true]))
    #expect(try JSONValue(parsing: result) == ["jsonrpc": "2.0", "id": "fwd_42", "result": ["delivered": true]])
  }

  @Test func errorsCarryTheServersCodes() throws {
    let cases: [(RPCError, Int)] = [
      (RPCError(.badRequest, "no", field: "title"), -32602),
      (RPCError(.notFound, "no"), -32004),
      (RPCError(.notSupported, "no"), -32005),
      (RPCError(.refused, "no"), -32001),
      (RPCError(.timeout, "no"), -32002),
      (RPCError(.unavailable, "no"), -32003),
      (RPCError(.internal, "no"), -32603),
    ]
    for (error, number) in cases {
      var data: [String: JSONValue] = ["code": .string(error.code.rawValue)]
      if let field = error.field { data["field"] = .string(field) }
      let encoded = try JSONValue(parsing: RPCMessage.encodeResponse(id: "fwd_1", .failure(error)))
      let expected: JSONValue = .object([
        "jsonrpc": "2.0", "id": "fwd_1",
        "error": .object(["code": .int(number), "message": "no", "data": .object(data)]),
      ])
      #expect(encoded == expected)
    }
  }

  @Test func errorAnswersBecomeTheServersCodes() throws {
    let error = try json(
      #"{"code":-32602,"message":"bad","data":{"code":"bad_request","field":"namespace"}}"#)
    #expect(RPCError(response: error) == RPCError(.badRequest, "bad", field: "namespace"))
    let unknown = try json(#"{"code":-1,"message":"odd","data":{"code":"conflict"}}"#)
    #expect(RPCError(response: unknown) == RPCError(.internal, "odd"))
  }

  @Test func theLinksOwnCallsAreRequests() throws {
    let request = RPCMessage.encodeRequest(id: 1, method: "provider.register", params: ["namespace": "mac"])
    #expect(
      try JSONValue(parsing: request) == [
        "jsonrpc": "2.0", "id": 1, "method": "provider.register", "params": ["namespace": "mac"],
      ])
  }

  @Test func aCallWithoutParamsHasNone() throws {
    let request = RPCMessage.encodeRequest(id: 2, method: "server.status", params: nil)
    #expect(try JSONValue(parsing: request) == ["jsonrpc": "2.0", "id": 2, "method": "server.status"])
  }
}
