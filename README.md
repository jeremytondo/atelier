# Atelier

Atelier connects a Mac, Linux workstations and VMs into one development environment through a single Go CLI/server, [Atelier for Mac](mac/README.md) and [Atelier OS](os/README.md).

Explore commands with `atelier --help`, live RPC schemas with `atelier api list` / `atelier api describe METHOD`, and repo tasks with `mise tasks`. Run `atelier skill setup` to install the coding-agent skill.

## Setup

Back up local shell and GitHub CLI config first; adopting the private `jeremytondo/dotfiles` can replace conflicting settings.

- **Mac** (Apple silicon, macOS 27): `curl -fsSL https://raw.githubusercontent.com/jeremytondo/atelier/main/install.sh | sh`, then open Atelier.app, allow its Login Item, and grant Accessibility / disable Space auto-rearrangement under **Setup…**.
- **Linux**: install [Atelier OS](os/README.md) and log in interactively to run `atelier-setup` (or pass a token with `gh auth token | ssh vm atelier-setup --token-stdin`).
- Verify with `atelier doctor` and `atelier whoami --json`.

If mise links the Atelier skill across agents, run `atelier skill setup` on each upgraded machine with the default agent homes. Check `atelier skill status` for independent installations before removing the shared skill declaration and bootstrap hook from dotfiles. Once nothing uses the old source, remove just that copy with `CODEX_HOME="$HOME/.codex" atelier skill remove --agent codex`.

## Core release channels

Linux defaults to stable Core independently of the OS image. To track `dev`, merge this entry into `[tools]` in `~/.config/mise/config.local.toml` (remove only that entry to return to stable):

```toml
[tools]
"github:jeremytondo/atelier" = { version = "latest", version_prefix = "core/dev/v", prerelease = true, minimum_release_age = "0s" }
```

Then run `cd "$HOME" && mise install github:jeremytondo/atelier`.

## Restricted development VM

Configure `~/.config/atelier/fleet.json` (regular file, mode `0600`, ≤ 16 KiB; symlinks or malformed files grant no access) using stable node IDs from `tailscale status --json`:

- **Manager:** `{"vm_node_id":"nVM","vm_tag":"tag:dev-vm","manage":true}`
- **VM:** `{"vm_node_id":"nVM","vm_tag":"tag:dev-vm","manager_node_id":"nPersonal","manager_user_id":123,"manager_login":"me@example.com"}`
- **Receiving Mac (notifications opt-in):** `{"vm_node_id":"nVM","vm_tag":"tag:dev-vm","allow_notify":true}` (merge `"manage":true` if the Mac also manages the VM)

## Recovery

- **Lost reply:** Never replay a mutating command automatically. Keep the original target, verify `host_id` with `atelier status --json`, then inspect `job get` / `job wait` / `job list` and live state.
- **Unreadable job history:** Changes stay blocked while `jobs.json` is unreadable. Leave `jobs.json.lock` in place while a server runs. Stop the server (`atelier server stop`), back up `jobs.json` and `host_id` together (`~/.local/state/atelier` on Linux, `~/Library/Application Support/Atelier` on Mac), fix ownership/mode (`0600`) or isolate the damaged file, then run `atelier server start`.
- **Peer unreachable / headless Linux:** Allow TCP `8443` (and `28443` for direct copies) on the Tailscale interface, ensure no `tailscale serve` rule hides `:8443`, and run `sudo loginctl enable-linger "$USER"` on headless Linux so user services survive logout.
