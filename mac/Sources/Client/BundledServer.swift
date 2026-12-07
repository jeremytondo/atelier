/// The Atelier server a released app carries: the Go `atelier`, and the
/// LaunchAgent that runs it. See "On a Mac with Atelier.app" in
/// docs/operations.md. `Build.core` is its version.
public enum BundledServer {
  /// The agent's label, which `atelier server install` gives its own too.
  public static let label = "dev.atelier.server"
  /// The agent's plist, relative to the app.
  public static let agent = "Contents/Library/LaunchAgents/dev.atelier.server.plist"
  /// The program the agent runs, relative to the app.
  public static let program = "Contents/Helpers/atelier"
}
