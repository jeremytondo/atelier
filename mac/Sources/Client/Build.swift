/// Which build this is. The app and the `atelier-mac` command both compile this
/// in, so each knows its own build and the two can be compared. A release
/// writes the values below before it builds; anything else is a development build.
public enum Build {
  /// The version, such as 0.1.0.
  public static let version = "0.0.0"
  /// The build within the version, which a dev release advances every time.
  public static let number = "0"
  /// The bundled Atelier server's version, as `atelier version` and
  /// `server.status` name it: v0.3.0-dev.20261204120000 in a development
  /// release, v0.3.0 in a stable one. Empty in a build that carries none.
  public static let core = ""

  /// As shown to a person: 0.1.0 (20260918123456).
  public static let description = "\(version) (\(number))"
}
