# Atelier

Atelier connects a Mac, Linux workstations and VMs into one development environment. Check the fleet from the Mac menu, use the `atelier` CLI on any machine or let an agent work through the same API.

[Set up a machine](docs/setup.md) · [Architecture and trust](docs/architecture.md) · [API and CLI reference](docs/reference.md)

## The Atelier core

One Go binary provides the CLI and per-user server. [Atelier for Mac](mac/README.md) bundles it with the app. [Atelier OS](os/README.md) installs it through mise at first login.

```sh
atelier --host @self doctor
atelier hosts --verbose
atelier status --host @all
atelier --host mini whoami --json
```

Replace `mini` with a peer's tailnet name. Commands default to this machine. Repeat `--host` for a subset, or use `--endpoint` for one exact address. A failed call keeps the original target.

Use `atelier --help` to explore commands and `atelier api describe METHOD` to check the selected server's live schema. Run `atelier --host @self skill setup` to give coding agents the [guide](cmd/atelier/skill/guide.md) bundled with the installed CLI.

[Update Atelier](docs/setup.md#update-atelier) or [recover an interrupted job](docs/setup.md#job-recovery) on the machine that accepted it.

## Development

From the checkout, run `mise run core:build` to build `bin/atelier` and `mise run core:test` to verify changes. See [Mac development](mac/README.md#build-and-check) and [OS development](os/README.md#building-and-testing) for platform checks.

Core, Mac and OS release independently from `main`. See [Core channels](docs/setup.md#core-release-channels), [Mac releases](mac/docs/releases.md#releasing) and [OS releases](os/README.md#releases).
