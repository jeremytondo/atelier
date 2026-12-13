import Client
import Foundation

/// The signed bundle helper has a fixed private protocol. A running older
/// build verifies its path and signing identifier, then spawns ["restart"].
@main
enum Helper {
  enum Invocation: Equatable {
    case version, handoff, support(Support.Action)

    init?(_ arguments: [String]) {
      if arguments == ["--version"] { self = .version }
      else if arguments == ["restart"] { self = .handoff }
      else if arguments.count == 2, arguments[0] == "support",
        let action = Support.Action(rawValue: arguments[1])
      {
        self = .support(action)
      } else {
        return nil
      }
    }
  }

  static func main() {
    guard let invocation = Invocation(Array(CommandLine.arguments.dropFirst())) else {
      FileHandle.standardError.write(Data("Use atelier --help.\n".utf8))
      exit(2)
    }
    switch invocation {
    case .version: print(Build.description)
    case .handoff:
      // Automatic updates use only the exit status, never a second request.
      do { _ = try Restarting.live.restart() } catch { exit(1) }
    case .support(.report): print(encoded(SupportReport(Diagnosis.make())))
    case .support(let action): print(encoded(Recovery.perform(action, using: .live)))
    }
  }
}

struct Failure: Error, CustomStringConvertible {
  var message: String
  var code = "unavailable"
  var description: String { message }
}
