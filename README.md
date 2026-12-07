# Atelier

Atelier makes development across many machines feel like one environment. A Mac is the control center, and the work runs wherever it's convenient: the Mac itself, a Linux workstation, or VMs.

This repository holds Atelier's parts. Each part has its own release workflow.

| Part | Where | What it is |
| -- | -- | -- |
| The Atelier core | The repository root ([below](#the-atelier-core)) | The logic that connects the parts, used through the `atelier` command |
| Atelier OS | [`os/`](os/README.md) | The image-based Linux system for workstations and VMs, built on Fedora bootc |
| Atelier for Mac | [`mac/`](mac/README.md) | `Atelier.app`, the native keyboard-driven workspace for macOS, which offers the Mac's native actions to the rest of Atelier as `mac.*` |

To set up a new Mac, see [Setting up a Mac](#setting-up-a-mac). The architecture Atelier is growing into is described in [docs/architecture.md](docs/architecture.md).

Dotfiles stay in their own private repository, since they're personal settings rather than part of Atelier.

## Tasks

Tasks are run with [mise](https://mise.jdx.dev) from anywhere in the repository, and are named after their part. Run `mise tasks` to list them.

```sh
mise run core:test
mise run os:build
mise run mac:test
```

Each part's section or README describes its tasks.

## The Atelier core

The Atelier core is the part of Atelier that holds its logic and connects the other parts. Its first interface is the `atelier` command, a single Go binary for Linux and macOS.

So far it does these things:

- `atelier setup` sets up a machine for its owner as a `desktop` (a Mac used at its screen) or a `workstation` (every Atelier OS machine, and a headless Mac), adopts the owner's dotfiles, and wires the whole stack: Tailscale's operator, the Atelier service and its Tailscale Serve mapping, and on a workstation, Rex's service and its mapping. On Atelier OS, the image's `atelier-setup` bootstrap installs the core and runs it on first login. See [Setting up a new machine](os/README.md#setting-up-a-new-machine). On a Mac, `install.sh` does the same. See [Setting up a Mac](#setting-up-a-mac).
- `atelier doctor` checks how this machine's parts fit together: one `atelier` on `PATH`, the service and its Serve mapping, and Rex and T3 Code, which are released on their own schedules and may be missing, stopped or incompatible without ever stopping the server.
- `atelier os` shows and manages an Atelier OS machine's system through bootc: `update`, `channel` and `rollback`, each asking before it reboots. See [Updating a machine](os/README.md#updating-a-machine).
- `atelier version` prints the versions of the parts of Atelier on the machine: the core, and on Atelier OS, the image.
- `atelier server run` runs the Atelier server, which serves the API on this machine; `atelier server install` runs it as the user's service (systemd on Linux, launchd on macOS) and exposes it to the tailnet through Tailscale Serve on `:8443`, and `status`, `start`, `stop`, `logs` and `uninstall` manage it. See [Running the Atelier server](docs/operations.md), which also has the cross-host smoke check, `atelier -H <peer> whoami --json`.
- `atelier status`, `whoami`, `api list|describe|call` and `events` talk to a server's API: this machine's, or a tailnet peer's with `-H`. `atelier skill setup|status|show` installs the guide agents use to drive them.
- `atelier op list|get|logs|cancel|wait` follows the long-running ops a server runs, such as the API's `os.*` (`os.status`, `os.update`, `os.switch`, `os.rollback`, `os.reboot`), which change an Atelier OS machine through bootc; `op wait --for` waits with a deterministic exit code. See [OS updates over the API](docs/operations.md#os-updates-over-the-api).
- `atelier fleet list|status|call` sees the tailnet's other Atelier servers through this one, from a warm cache, and forwards calls to them. See [Fleet](docs/operations.md#fleet).
- `atelier service list|restart|logs` manages the user services Atelier manages, `atelier`, `rex` and `t3`, through systemd or launchd, over the API's `service.*`.
- The API also serves `mise.*` (outdated tools, and upgrades as ops), `rex.*` (Rex's sessions and their OSC 7501 agent status, and focusing them) and `t3.*` (T3 Code's projects and threads, read-only). See [Tools, services, Rex and T3 Code over the API](docs/operations.md#tools-services-rex-and-t3-code-over-the-api), and `atelier api describe <method>`.

Run `atelier --help` for the details.

### Installing

The core comes from mise, from this repository's releases, in one of two ways, by the machine's role. The owner's dotfiles hold both, and Atelier's setup chooses the role.

| Role | Machines | `atelier` comes from | The server runs from |
| -- | -- | -- | -- |
| `desktop` | A Mac used at its screen | `Atelier.app`, which the dotfiles' desktop module installs with mise's `brew-cask:`, with no Homebrew; its `atelier` is linked into `/opt/homebrew/bin` | The app's own LaunchAgent |
| `workstation` | Every Atelier OS machine, and a headless Mac such as a Mac mini | The workstation module's `github:jeremytondo/atelier` | `atelier server install`'s systemd unit or LaunchAgent, beside Rex's |

The workstation module lists the core like this:

```toml
"github:jeremytondo/atelier" = { version = "latest", version_prefix = "core/v", minimum_release_age = "0s" }
```

`version_prefix` picks the core's releases out from the Linux image's. `minimum_release_age` turns off mise's 24-hour hold on new releases, so a machine set up on the day of a release gets it. `mise upgrade` updates the core like any other tool. The dotfiles' shared config lists neither the core nor Rex.

Setup runs from a bootstrap copy of the core, which `atelier-setup` or `install.sh` installs with `mise install`, without writing the global config. On a workstation, the module adopts that installation. On a desktop, setup removes it once `Atelier.app` is installed, so there's only ever one copy on the `PATH`, the app's, and it's always the same build as the app and the server it runs. The Linux image never contains the core.

### Setting up a Mac

On a new Mac, open a terminal and run:

```sh
curl -fsSL https://raw.githubusercontent.com/jeremytondo/atelier/main/install.sh | sh
```

A headless Mac, such as a Mac mini, is a workstation instead:

```sh
curl -fsSL https://raw.githubusercontent.com/jeremytondo/atelier/main/install.sh | sh -s -- --role workstation
```

`install.sh` does what `atelier-setup` does in the Linux image. It installs mise into `~/.local/bin`, then the core through mise, and hands off to `atelier setup`. Arguments go to `atelier setup`, after `sh -s --`. Neither needs Homebrew.

Setup then does the following:

1. It installs Apple's Command Line Tools. macOS asks first, in a dialog on the Mac's screen, and setup waits until the install finishes. If the dialog is closed, `xcode-select --install` opens it again.
2. It logs in to GitHub with a device code: open the address it shows, or scan its QR code when `qrencode` is installed, and enter the code. gh keeps the login in the Keychain, or in a plain-text file when it can't (`gh auth status` says which), and git uses it over HTTPS.
3. It writes the role to `~/.config/mise/miserc.local.toml`, so the dotfiles load its module, before anything else changes the Mac.
4. When the Mac is on the tailnet, it makes its owner Tailscale's operator, with `sudo tailscale set --operator=<user>`. The Tailscale app joins the tailnet, not setup; a Mac that isn't on it yet gets this, and the Serve mappings below, when setup runs again once it is. The Tailscale app already lets its user change Serve, so if it takes no operator, setup says so and carries on.
5. It adopts the owner's dotfiles, `jeremytondo/dotfiles`, which install the tools; on a desktop, `Atelier.app` and `Rex.app` too, with mise's `brew-cask:`.
6. On a desktop, it removes its bootstrap copy of the core, once `Atelier.app`'s `atelier` is on the `PATH` through `/opt/homebrew/bin` (until then it keeps the copy, says why, and `atelier doctor` reports it), then points Tailscale Serve's `:8443` at the server `Atelier.app` runs, as `atelier server install` does beside the app; that also removes a LaunchAgent an earlier `atelier server install` wrote, and setup then says to run `atelier-mac restart`. Open Atelier once, so it starts the server at every login. On a workstation, it installs the core's server as a LaunchAgent, with `:8443`, and Rex's server as the `dev.atelier.rex` LaunchAgent, with `:7297`. See [Rex and T3 Code alongside Atelier](docs/operations.md#rex-and-t3-code-alongside-atelier).
7. It checks the services, as `atelier doctor` does, and shows what it found.

Unlike on Linux, setup adds no SSH keys to `~/.ssh/authorized_keys`, since a Mac is where SSH sessions start rather than where they arrive. It also leaves the login shell alone, since a Mac already uses zsh, and has no linger to turn on. When setup finishes, it starts a new zsh login shell with the dotfiles in place. If it stops partway, run the same command again. Running `atelier setup` again later keeps the Mac's role, puts back Tailscale's operator and the Serve mappings if they drifted, and restarts neither server unless its LaunchAgent changed or it isn't running.

### Layout

| Path | Purpose |
| -- | -- |
| `cmd/atelier` | The command line. It only parses flags and talks to the terminal. |
| `internal/rpc` | The self-describing JSON-RPC method registry, its errors and wire types |
| `internal/server` | The server: one registry served on `server.sock` and `serve.sock` |
| `internal/client` | Calling a server's API, on this machine or a tailnet peer |
| `internal/host` | The machine the server runs on: its `host_id` and `host.status` |
| `internal/op` | Long-running jobs as ops: `op.*`, their progress and log lines |
| `internal/osapi` | `os.*`: an Atelier OS machine's system, over the API |
| `internal/miseapi` | `mise.*`: the tools mise manages, over the API |
| `internal/serviceapi` | `service.*`: the user services Atelier manages (`atelier`, `rex`, `t3`), over the API |
| `internal/rexapi` | `rex.*`: Rex's sessions, windows and blocks, over the API |
| `internal/t3api` | `t3.*`: T3 Code's projects and threads, over the API |
| `internal/probe` | Capability checks, cached so slow dependencies are asked only now and then |
| `internal/fanout` | Running a bounded number of calls at once |
| `internal/fleet` | `fleet.*`: the tailnet's other Atelier servers, followed and called through this one |
| `internal/socket` | Where the server's sockets live |
| `internal/service` | Running the server as a systemd or launchd service, and its Tailscale Serve mapping |
| `internal/setup` | Setting up a machine, step by step, and wiring its services |
| `internal/doctor` | Checking how a machine's parts fit together, for `atelier doctor` and setup |
| `internal/linux` | An Atelier OS machine's system: its versions, updates, channel and rollback |
| `internal/integrations/` | The programs and services the core drives: `mise`, `gh`, `bootc`, `tailscale`, `rex` (Rex's control API), `t3` (T3 Code's local server), `xcode` (Apple's Command Line Tools), and GitHub's device login (`github`) |
| `internal/command` | Running external programs |
| `internal/system` | The machine the core runs on |
| `internal/version` | The build's version |
| `internal/testutil` | Helpers shared by tests: a test server (`testserver`) and calling it (`testclient`) |
| `install.sh` | Sets up a Mac: installs mise and the core, then runs `atelier setup` |

The logic lives in packages that know nothing about flags or terminal output. [docs/architecture.md](docs/architecture.md) describes how the parts fit together.

### Core tasks

Run from anywhere in the repository:

| Command | Result |
| -- | -- |
| `mise run core:build` | Builds `bin/atelier`. |
| `mise run core:test` | Checks `gofmt`, then runs `go vet` and the tests, with the race detector. |
| `mise run core:release:patch` | Cuts the next patch release from `main`. |
| `mise run core:release:minor` | Cuts the next minor release. |
| `mise run core:release:major` | Cuts the next major release. |

The `Core check` workflow runs the tests and the build on pull requests that touch the core.

### Core releases

Releases are cut by the `Core release` workflow, which the `core:release:*` tasks dispatch. A release does the following:

1. It runs the tests.
2. It computes the next version from the repository's `core/vX.Y.Z` tags. The first release is `core/v0.1.0`.
3. It builds `atelier` for Linux and macOS on amd64 and arm64, stamped with the version.
4. It tags the commit `core/vX.Y.Z`.
5. It creates a GitHub Release with an archive per platform, `atelier_<os>_<arch>.tar.gz`, and `checksums.txt`.

Git tags carry `core/v`, the release tag prefix (kept from the old layout), because each part of Atelier is released separately; it's a tag prefix, not a directory, and installed machines find updates by it, so it stays. Releases must stay full releases with the binaries attached, since mise skips prereleases and releases without assets. The binary reports `vX.Y.Z`, without the tag's prefix. Builds the workflow didn't make report `devel-<commit>`.

Tags and releases are never moved, edited or deleted. If a run fails, re-run it: it resumes the same version rather than skipping to the next one.

mise reads only the newest 100 releases of the repository. With weekly OS releases, `latest` would stop finding the core only after about two years without a core release. Pinned versions always work.
