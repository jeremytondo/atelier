# Atelier

Atelier connects a Mac, Linux workstations and VMs into one development environment. Use the Mac menu, the `atelier` CLI or the same API from an agent to check the fleet and work on individual machines.

[Set up a machine](docs/setup.md) · [Architecture and trust](docs/architecture.md) · [API and CLI reference](docs/reference.md)

## The Atelier core

The Go binary contains both the CLI and the per-user server. [Atelier for Mac](mac/README.md) bundles it with the native app. [Atelier OS](os/README.md) installs it through mise at first login. Personal dotfiles live in a separate repository.

Select one server with `-S` or `--server` before or after the command. The CLI uses `ATELIER_SERVER` when you omit the flag and defaults to `local` when neither is set. A failed connection never falls back to another server.

```sh
atelier -S local doctor
atelier -S local fleet status
atelier -S mini whoami --json
atelier whoami --server mini --json
```

[Update Atelier](docs/setup.md#update-atelier) with `atelier update`, `atelier -S mini update` or `atelier -S local fleet update`. Each machine follows its configured release channel.

Replace `mini` with a peer’s tailnet name. `atelier -S local version` shows the CLI build, and `atelier -S local status` shows the running server build.

Use `atelier --help` for commands, `atelier api describe METHOD` for a method's schema and examples, and `atelier -S local skill show` for the agent guide bundled with your version.

## Development

Run [mise](https://mise.jdx.dev) tasks from anywhere in the repository. `mise run core:build` builds `bin/atelier`. `mise run core:test` checks formatting, runs vet and tests with the race detector, and verifies the generated reference. Run `mise tasks` for the full list or see the [Mac](mac/README.md#build-and-check) and [OS](os/README.md) build instructions.

See [Verifying machine control](docs/machine-control.md) for repeatable fixtures and the reversible workspace check.

The core, Mac app and OS release independently from `main`. The [core release workflow](.github/workflows/core-release.yml) publishes binaries and checksums under `core/vX.Y.Z`. Keep that prefix and publish full releases with assets so mise can find them. Re-run a failed release to resume it without moving its tag.

For a Core dev build, run `mise run core:release:dev` from `main`. It uses the same tests, four archives and checksums as stable, with the [Mac dev Core version](mac/docs/releases.md#releasing). Each build gets a distinct GitHub prerelease such as `core/dev/v0.5.1-dev.7+abcdef0` so mise can detect updates. A commit already tagged as stable has no separate dev version. See [Core release channels](docs/setup.md#core-release-channels) to opt in or return to stable.
