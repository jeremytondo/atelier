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
        == .response(id: 1, outcome: .success(["registered": true])))
    #expect(RPCMessage(Data(#"{"id":1,"result":{}}"#.utf8)) == .invalidResponse(id: 1))
    #expect(RPCMessage(Data("not json".utf8)) == nil)
    #expect(RPCMessage(Data("[1]".utf8)) == nil)
  }

  @Test(arguments: [-32700, -32600])
  func protocolErrorsNeedNoData(_ code: Int) {
    for id in [JSONValue.null, 1] {
      let message: JSONValue = [
        "jsonrpc": "2.0", "id": id, "error": ["code": .int(code), "message": "bad"],
      ]
      #expect(RPCMessage(message.encoded) == .response(id: id, outcome: .failure(RPCError(.badRequest, "bad"))))
    }
  }

  @Test(arguments: [
    #"{"jsonrpc":"2.0","id":null,"error":{"code":-32602,"message":"bad","data":{"code":"bad_request"}}}"#,
    #"{"jsonrpc":"2.0","id":2,"id":1,"result":true}"#,
    #"{"jsonrpc":"2.0","id":1,"\u0069d":2,"result":true}"#,
    #"{"jsonrpc":"2.0","id":1,"result":true,"result":false}"#,
    #"{"jsonrpc":"2.0","id":1,"result":true,"res\u0075lt":false}"#,
    #"{"jsonrpc":"2.0","id":true,"result":1}"#,
    #"{"jsonrpc":"2.0","id":{},"result":1}"#,
    #"{"jsonrpc":"2.0","id":[],"error":{"code":-32600,"message":"bad"}}"#,
    #"{"jsonrpc":"2.0","id":1.5,"result":1}"#,
    #"{"jsonrpc":"2.0","id":null,"method":"event"}"#,
    #"{"jsonrpc":"2.0","method":""}"#,
    #"{"jsonrpc":"2.0","id":"fwd_1","method":""}"#,
  ])
  func invalidMessagesAreIgnored(_ text: String) {
    #expect(RPCMessage(Data(text.utf8)) == nil)
  }

  @Test func nestedResultAndQuotedPunctuationArePayload() throws {
    let raw = #"{"id":2,"result":[{"id":3,"text":"}]:,\"id\":1,\\{"},"a:b"]}"#
    let reply = #"{"jsonrpc":"2.0","id":1,"note":"\\\":{,}","result":\#(raw)}"#
    let expected = try json(raw)
    #expect(RPCMessage(Data(reply.utf8)) == .response(id: 1, outcome: .success(expected)))
  }

  @Test func answersCarryTheCallsID() throws {
    let result = RPCMessage.encodeResponse(id: "fwd_42", .success(["delivered": true]))
    #expect(try JSONValue(parsing: result) == ["jsonrpc": "2.0", "id": "fwd_42", "result": ["delivered": true]])
  }

  @Test func errorsCarryTheirCodeInData() throws {
    let error = RPCError(.badRequest, "no", field: "title")
    let encoded = try JSONValue(parsing: RPCMessage.encodeResponse(id: "fwd_1", .failure(error)))
    #expect(
      encoded == [
        "jsonrpc": "2.0", "id": "fwd_1",
        "error": [
          "code": -32000, "message": "no", "data": ["code": "bad_request", "field": "title"],
        ],
      ])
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
