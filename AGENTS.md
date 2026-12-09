# Atelier

Read `docs/architecture.md` before changing topology, trust boundaries, or API/CLI design.

## Verify

- Core (Go): `mise run core:test` (`gofmt`, `go vet`, `go test -race`).
- After changing CLI flags, RPC methods, or `mac/Sources/AtelierKit/Provider/provider-register.json`: run `mise run core:surface` (checked by `TestSurface`).
- Mac (`mac/`): `mise run mac:test` (macOS with Xcode 26 only).
- OS (`os/`): `mise run os:build` (requires `podman` or `docker`).

## Conventions & Boundaries

- **API-first, thin CLI:** new server-backed capabilities start as RPC methods (`atelier api call`), not dedicated subcommands unless they meet the rule in `docs/architecture.md#cli-design`.
- Dotfiles live in a separate repository; do not add or edit dotfile configs here.

## Never Do Without Being Asked

- Never run `mise run *:release:*` or `gh workflow run` (they dispatch real releases).
- Never move release tags (`core/v*`, `mac/v*`, `os/v*`); releases only come from `main`.
- Never commit secrets, rendered kickstarts, or installer ISOs (they contain password hashes).
