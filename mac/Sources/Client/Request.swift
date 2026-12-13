import Foundation

/// Private doctor and quit protocol. Keep the original envelope so a
/// replacement helper can coordinate with a running older build.
public struct Request: Codable, Equatable, Sendable {
  /// Only doctor and quit are accepted.
  public var name: String
  /// Must be empty.
  public var arguments: [String]
  /// Asks for JSON in place of text meant for a person.
  public var json: Bool

  public init(name: String, arguments: [String] = [], json: Bool = false) {
    self.name = name
    self.arguments = arguments
    self.json = json
  }
}

public struct Reply: Codable, Equatable, Sendable {
  public var ok: Bool
  public var output: String
  /// True when the request was refused only because another command was
  /// running, or for a quit, because Atelier is quitting already, so asking
  /// again shortly may well work. Absent otherwise, and from an app too old
  /// to say.
  public var busy: Bool?
  /// The app's process, in its agreement to quit, so that whoever asked can
  /// wait for that process to end. Absent otherwise, and from an app too
  /// old to say.
  public var pid: Int32?
  /// In a quit refused as busy, why: true when Atelier is quitting already,
  /// by another road, and false when a command is running. Whoever asked to
  /// quit can then tell an Atelier that goes because it was quitting from
  /// one that ends while busy, as by a crash. Absent otherwise, and from an
  /// app too old to say.
  public var quitting: Bool?

  public init(
    ok: Bool, output: String, busy: Bool? = nil, pid: Int32? = nil, quitting: Bool? = nil
  ) {
    self.ok = ok
    self.output = output
    self.busy = busy
    self.pid = pid
    self.quitting = quitting
  }
}

/// JSON as Atelier prints it for `--json`, the same from the app and the command.
package func encoded(_ payload: some Encodable) -> String {
  let encoder = JSONEncoder()
  encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
  return String(decoding: (try? encoder.encode(payload)) ?? Data(), as: UTF8.self)
}
