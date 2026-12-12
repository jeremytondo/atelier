# Atelier

Atelier connects a Mac, Linux workstations and VMs into one development environment. Use the Mac menu, the `atelier` CLI or the same API from an agent to check the fleet and work on individual machines.

[Set up a machine](docs/setup.md) · [Architecture and trust](docs/architecture.md) · [API and CLI reference](docs/surface.md)

## The Atelier core

The Go binary contains both the CLI and the per-user server. [Atelier for Mac](mac/README.md) bundles it with the native app. [Atelier OS](os/README.md) installs it through mise at first login. Personal dotfiles live in a separate repository.

After setup, check the local server and then a peer (replace `ws1` with its tailnet name).

```sh
atelier doctor
atelier fleet status
atelier -H ws1 whoami --json
```

Use `atelier --help` for commands, `atelier api describe METHOD` for a method's schema and examples, and `atelier skill show` for the agent guide bundled with your version.

## Development

Run [mise](https://mise.jdx.dev) tasks from anywhere in the repository. `mise run core:build` builds `bin/atelier`. `mise run core:test` checks formatting, runs vet and tests with the race detector, and verifies the generated reference. Run `mise tasks` for the full list or see the [Mac](mac/README.md#build-and-check) and [OS](os/README.md) build instructions.

The core, Mac app and OS release independently from `main`. The [core release workflow](.github/workflows/core-release.yml) publishes binaries and checksums under `core/vX.Y.Z`. Keep that prefix and publish full releases with assets so mise can find them. Re-run a failed release to resume it without moving its tag.
