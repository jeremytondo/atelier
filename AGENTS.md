# Atelier

Read [architecture](docs/architecture.md) before changing topology, trust boundaries or API/CLI design. Start server-backed features as RPC methods. Follow the [CLI design rule](docs/architecture.md#cli-design) before adding a subcommand.

Use [setup](docs/setup.md) for machine provisioning and recovery. Keep personal dotfiles in their separate repository.

## Verify

- Core — run `mise run core:test` for formatting, vet and race tests.
- After changing CLI flags, RPC methods or `mac/Sources/AtelierKit/Provider/provider-register.json`, regenerate [the reference](docs/surface.md) with `mise run core:surface`. `TestSurface` checks it.
- Mac — run `mise run mac:test` on macOS with Xcode 26. Follow [Mac test precautions](mac/AGENTS.md).
- OS — run `mise run os:build` with Podman or Docker.

## Release and credential safeguards

- Only run `mise run *:release:*` or `gh workflow run` when explicitly asked. They dispatch real workflows.
- Release only from `main`. Never move release tags (`core/v*`, `mac/v*`, `os/v*`).
- Never commit secrets, rendered kickstarts or installer ISOs. They can contain password hashes.
