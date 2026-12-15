# Atelier

Read [architecture](docs/architecture.md) before changing topology, trust boundaries or API/CLI design. Start server-backed features as RPC methods. Follow the [CLI design rule](docs/architecture.md#cli-design) before adding a subcommand.

Use [setup](docs/setup.md) for machine provisioning and recovery. Keep personal dotfiles in their separate repository.

Keep documentation minimal. Record decisions, constraints and manual steps that are hard to infer from code. Prefer generated references and executable tests to repeated descriptions of behavior. Put breaking changes in release notes.

## Verify

Use a temporary home and a private socket for test servers. Keep the process handle or PID returned at launch and stop only that process during cleanup. Never kill by name or pattern, including with `pkill` or `killall`. A test binary can share its name with the user's running Atelier service.

- Core — run `mise run core:test` for formatting, vet and race tests.
- After changing CLI flags, RPC methods or `mac/Sources/AtelierKit/Provider/provider-register.json`, regenerate [the reference](docs/reference.md) with `mise run core:surface`. `TestSurface` checks it.
- Mac — run `mise run mac:test` on macOS with Xcode 26. Follow [Mac test precautions](mac/AGENTS.md).
- OS — run `mise run os:build` with Podman or Docker.

## Release and credential safeguards

- Only run `mise run *:release:*` or `gh workflow run` when explicitly asked. They dispatch real workflows.
- Release only from `main`. Never move release tags (`core/v*`, `mac/v*`, `os/v*`).
- Never commit secrets, rendered kickstarts or installer ISOs. They can contain password hashes.
