# Atelier

## Design constraints

- Every machine runs the same Go server for its user. The Mac presents the fleet but has no special authority; other machines must keep working when the Mac is offline.
- Keep personal tools and configuration in the separate `dotfiles` repository. Rex and T3 Code are optional local integrations; either may be unavailable without taking down Atelier.
- Start server-backed features as RPC methods reachable via `atelier api call`. Add a dedicated CLI subcommand only when people run it frequently by hand, it needs streaming or waiting controls, or it must work locally without a running server.
- Keep documentation minimal: record only decisions, constraints and manual steps that cannot be inferred from code, `--help` or `api describe`. Put breaking changes in GitHub release notes.

## Verify

Use a temporary home and a private socket for test servers. Keep the process handle or PID returned at launch and stop only that process during cleanup. Never kill by name or pattern, including with `pkill` or `killall`. A test binary can share its name with the user's running Atelier service.

- Core — run `mise run core:test` for formatting, vet and tests with the race detector.
- Mac — run `mise run mac:test` on macOS with Xcode 26. Follow [Mac test precautions](mac/AGENTS.md).
- OS — run `mise run os:build` with Podman or Docker.

## Release and credential safeguards

- Only run `mise run *:release:*` or `gh workflow run` when explicitly asked. They dispatch real workflows.
- Release only from `main`. Never move release tags (`core/v*`, `mac/v*`, `os/v*`).
- Never commit secrets, rendered kickstarts or installer ISOs. They can contain password hashes.
