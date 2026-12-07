/// The Atelier server's version that belongs with a build of the app. A
/// release bundles the Go `atelier` built from the same commit, and
/// mac/scripts/package.sh stamps it from the app's version and build:
/// v0.3.0-dev.20261204120000 in a development release, and v0.3.0 in a
/// stable one, which does not carry the build. The app does not know its
/// channel, so either name of its version is taken for its own.
public enum CoreVersion {
  /// True when `core`, as `atelier version` and `server.status` give it, is
  /// what the app of `version (build)` carries.
  public static func matches(_ core: String, version: String, build: String) -> Bool {
    core == "v\(version)" || core == "v\(version)-dev.\(build)"
  }
}
