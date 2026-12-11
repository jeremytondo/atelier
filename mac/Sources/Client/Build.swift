/// Which build this is. The app and the `atelier-mac` command both compile this
/// in, so each knows its own build and the two can be compared. A release
/// writes the values below before it builds; anything else is a development build.
public enum Build {
  /// The Mac app version, such as 0.3.0.
  public static let version = "0.0.0"
  /// The monotonic commit-count build number of `main`.
  public static let number = "0"
  /// The bundled Atelier Core version, as `atelier version` and
  /// `server.status` name it: `v0.4.1` in a stable release (or a dev build on
  /// a `core/v*` tag), `v0.4.2-dev.8+afc9184` in an untagged dev build. Empty
  /// in a build that carries none.
  public static let core = ""
  /// The team that signs a release, as its certificate's OU names it. An
  /// update is run only when it is signed by this team; empty in a build
  /// that is not signed for release, which then never restarts by itself.
  public static let team = ""

  /// As shown to a person: 0.3.0 (112).
  public static let description = describe(version: version, build: number)

  /// Any build as shown to a person: 0.3.0 (112).
  public static func describe(version: String, build: String) -> String {
    "\(version) (\(build))"
  }
}
