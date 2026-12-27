/// Select a Desktop by number, skipping full-screen and Split View Spaces.
public struct Desktops: Sendable {
  let workspace: Workspace

  /// `desktops.select`: the Desktop with a one-based number, counting Desktops
  /// only. Nothing to do for a number with no Desktop.
  public func select(number: Int) async throws(AtelierError) -> Outcome {
    try await workspace.selectDesktop(number)
  }
}

extension Workspace {
  func selectDesktop(_ number: Int) async throws(AtelierError) -> Outcome {
    announce(.selection)
    return try await run { observation async throws(AtelierError) in
      let desktops = observation.display.desktops
      guard number >= 1, desktops.indices.contains(number - 1),
        desktops[number - 1] != observation.space
      else { return .unchanged }
      try await go(
        to: desktops[number - 1].id, on: observation.display.id,
        in: observation.snapshot.displays)
      return .changed
    }
  }
}
