# Set up Atelier

Use your own account on a single-user machine. For full setup you need internet access and a GitHub account with access to the private [dotfiles](https://github.com/jeremytondo/dotfiles). Linux setup also requires sudo access. To reach other machines, join them to the same tailnet under the same user. Review [what an admitted peer can do](architecture.md#transport--trust) before connecting.

**Save any local configuration you want to keep.** On first adoption, mise takes the repository's version of conflicting files, including shell and GitHub CLI configuration. Setup records the platform's module in `~/.config/mise/miserc.local.toml`. The optional `--role` flag only confirms that choice. For testing, `--dotfiles OWNER/REPO` selects a different repository on first adoption.

## On a Mac with Atelier.app

Use an Apple silicon Mac running macOS 27. For the app alone, follow the [Mac install instructions](../mac/README.md#install). For a full desktop setup, run this in Terminal as your own user.

```sh
curl -fsSL https://raw.githubusercontent.com/jeremytondo/atelier/main/install.sh | sh
```

The installer uses mise to run `atelier setup`. The `desktop` module installs Atelier and Rex without requiring Homebrew. Setup removes its temporary core once `/opt/homebrew/bin/atelier` points into `/Applications/Atelier.app`.

1. Approve Apple's Command Line Tools dialog if it appears, then complete the [GitHub device login](#github-scopes). If you dismissed the dialog, run `xcode-select --install`.
2. Open Atelier once to register its bundled server with macOS. Allow it in Login Items, grant Accessibility for window control and allow Notifications for `mac.notify`. Use **Setup…** in the menu to check permissions and Space ordering.
3. Sign in through Tailscale for fleet access. Atelier prefers the CLI inside `/Applications/Tailscale.app` when present. If you use a standalone `tailscaled`, avoid keeping both installations.

The app's LaunchAgent runs the server at login. You don't need a separate `atelier server install`. After an upgrade, setup and the installed app remove the previous direct link to the private helper. Only `atelier` should be on PATH. Keep the app open for [Mac actions](../mac/README.md#the-mac-provider).

## On Atelier OS

[Install the image](../os/README.md#installing-on-bare-metal) or provision a VM. Log in interactively at the console or over SSH. The image starts `atelier-setup`, which installs mise, gh and the core, then runs `atelier setup`.

1. Approve the GitHub device code. If `~/.ssh/authorized_keys` has no keys, setup imports your GitHub account's public SSH keys. Add a key to GitHub first if you need SSH access.
2. On bare metal, approve the Tailscale QR code. VMs and noninteractive runs skip enrollment. To join later, run `sudo tailscale up --qr`, then `atelier-setup` again.
3. Allow sudo when prompted. Setup enables linger to keep user services running after logout, sets zsh as the login shell and makes you Tailscale's operator when connected. The `workstation` module provides the core, Rex and T3 Code. Setup configures the Atelier and Rex user services.

## Update Atelier

Use one command for the machine you want to change. Check `atelier -S local fleet list` for the exact names before selecting a group.

```sh
atelier -S local update
atelier -S macbook-air update
atelier -S local fleet update hosts=mini hosts=macbook-air
atelier -S local fleet update --json
```

The last command includes every member, including this machine. The CLI updates online peers first and this machine last. No SSH access is needed. Offline machines stay untouched. Check each row before retrying an individual host. Only `updated` and `unchanged` mean that the running versions were verified. A partial fleet update exits nonzero.

- **Mac** requires exactly one mise-managed [Atelier cask](../mac/docs/releases.md#with-mise) tracking `latest`. It updates the app and its bundled Core together. Direct Homebrew installations continue to use `brew upgrade --cask` with the installed cask name.
- **Linux** requires the managed `atelier.service` pointing to mise’s `global/atelier` link. It follows the machine's [Core release channel](#core-release-channels). Only a change in the running Core requires a service restart.

**First upgrade from an older server.** Check `atelier -S HOST api describe service.update`. If the method is absent, install a release that includes it on that machine first. For a mise-managed Mac, run `mise -C "$HOME" bootstrap packages upgrade --yes brew-cask:jeremytondo/tap/atelier@dev` locally for dev, or omit `@dev` for stable. Let the app reopen and check `atelier -S local doctor`. For Linux follow the local upgrade and restart steps below.

The server waits up to 15 minutes for active changes and reserves up to 10 minutes for installation. With `atelier update --no-wait`, save the accepted host and job IDs. Use `atelier -S HOST job wait job_id=ID timeout=30m` to check the same job. If acceptance is unknown, check job history and current versions on the original host before doing anything else. Never automatically repeat the request.

On Mac, a successful job confirms installation. The running app waits for work to finish before switching to the signed replacement. The CLI allows another three minutes to verify activation. If it reports `pending`, check **Update Installed** in the menu, or open Atelier if it was closed. Compare `atelier -S HOST api call host.mac_version` and `atelier -S HOST status --json` with the installed build and its bundled Core.

## Core release channels

Linux workstations and VMs follow stable Core by default through the workstation dotfiles. The OS image has its own channel. Desktop Macs get Core inside Atelier.app, so use the [Mac cask](../mac/docs/releases.md#with-mise) there.

To opt one Linux machine into dev, merge this entry into `~/.config/mise/config.local.toml` under a single `[tools]` heading. Preserve the other settings. The local entry overrides the workstation module on this machine only.

```toml
[tools]
"github:jeremytondo/atelier" = { version = "latest", version_prefix = "core/dev/v", prerelease = true, minimum_release_age = "0s" }
```

To return to stable, remove just that entry. For either switch, run the following from the user's login shell. Confirm the selected version before restarting. Dev builds include `-dev.` and a commit hash.

```sh
cd "$HOME"
mise install github:jeremytondo/atelier
mise exec -- atelier -S local version --json
systemctl --user show atelier.service -p ExecStart
```

Wait for active work to finish. If the old server cannot list jobs, [confirm it is idle independently](#upgrade-a-revision-7-server). Older units use mise's `latest` link, which stays on stable. **Once per older unit**, run `mise exec -- atelier -S local setup` with the new Core to migrate the service to `global/atelier`. Setup can restart the server and reapply other machine settings.

Once the unit uses `global/atelier`, run `mise upgrade github:jeremytondo/atelier` from home for subsequent upgrades. After an upgrade or channel change, restart an idle server with `mise exec -- atelier -S local server restart` if it still runs the old build. Check `mise exec -- atelier -S local version --json` for matching CLI and server versions and run `atelier -S local doctor`.

## GitHub scopes

Follow the device link or scan the QR code, enter the one-time code and approve access. Setup stores the login with gh. A new device login requests `repo read:org gist workflow read:project`, including access to push workflow changes and read projects. Agents running as you can use that login. Setup preserves existing scopes when requesting missing ones. If setup can't verify a login, check `gh auth status`. To add a missing scope, use `gh auth refresh -h github.com -s SCOPE`.

For an unattended VM with SSH access and noninteractive sudo, you can share an existing login over standard input. Replace `vm` with its SSH destination.

```sh
gh auth token | ssh vm atelier-setup --token-stdin
```

Setup ignores GitHub token environment variables. Passing a token on standard input copies **all** its privileges, including any admin scopes. Revoking it affects every copy. Use a separate device login for independent revocation. See [revoking GitHub access](../os/README.md#revoking-github-access).

## Verify the installation

Run these checks on each machine. The `-S local` flag overrides `ATELIER_SERVER` even if it points to a peer. If a previous installation set `ATELIER_HOST`, move its value to `ATELIER_SERVER` and unset the old variable. An obsolete setting alone stops the command before it can act.

```sh
atelier -S local doctor
atelier -S local server status --json
atelier -S local whoami --json
```

`atelier doctor` exits 1 when it finds a problem. Check that the service is running, `server.sock` answers and local admission is `peer_credentials`. On Mac, use the CLI bundled in Atelier.app. Its report also checks Accessibility, Login Items, automatic Space rearranging, configuration and the Mac provider. `atelier -S local version` identifies the CLI, running server and installed and running app builds even during an update. On the tailnet, expect the machine's Tailscale addresses on TCP `8443` and no mapping for that port in `tailscale serve status`.

From a **different machine**, replace `ws1` with the peer's MagicDNS name or Tailscale IP address.

```sh
atelier -S ws1 whoami --json
atelier -S local fleet status
```

Check the peer's `host` and `host_id`. Expect `you.transport` to be `tailnet`, `you.admission` to be `tailscale_owner` and `you.node` to identify the calling machine. Fleet status is cached. A successful direct call confirms reachability now.

To verify the Mac provider, keep Atelier open and run `atelier -S mac mac notify title=Test` from a peer, substituting the Mac's name. If `delivered` is false, check Atelier in System Settings → Notifications.

## Optional permissions

### OS updates over the API

Both local and remote OS commands use the selected Atelier server. It uses `sudo -n` for `os.*`, including status, and returns `refused` if a password is required. **This grant lets every admitted caller change the OS and reboot this machine**, including callers on your other machines.

With sudo 1.9.10 or later (needed for the channel regular expression), run `sudo visudo -f /etc/sudoers.d/atelier-os`. Replace `<user>` with the server's user and keep the rule on one line.

```
<user> ALL=(root) NOPASSWD: /usr/bin/bootc status --json, /usr/bin/bootc upgrade --download-only, /usr/bin/bootc upgrade --from-downloaded, /usr/bin/bootc upgrade --from-downloaded --apply, /usr/bin/bootc rollback, /usr/bin/bootc rollback --apply, /usr/bin/systemctl reboot, /usr/bin/bootc ^switch --download-only ghcr\.io/jeremytondo/atelier-os:(stable|dev|v[0-9]+\.[0-9]+\.[0-9]+)$
```

Verify without changing the OS with `atelier -S local os status`. If the server is down or lacks permission, use `atelier -S local os status --direct` for local recovery. Direct mode bypasses the server and can prompt for sudo on a terminal. With `--json` or noninteractive input it uses `sudo -n`. Check what happened before repeating a change, especially after losing contact during a reboot.

Once bootc starts a change, the operation cannot be canceled. See [updating](../os/README.md#updating-a-machine) and [rolling back](../os/README.md#rolling-back).

### T3 Code projects and threads

`atelier -S local api call t3.status` works without a token. To list projects and threads, issue a token on each machine running T3. Keep `--scope orchestration:read` because T3's defaults include write and operate access. Even this read scope permits reading full transcripts. Treat the token like a password.

Run the following as the server user. It writes a private regular file beside `host_id` and replaces the previous token only after a successful issue. On Linux, use the same absolute `XDG_STATE_HOME` as the server or leave it unset for the default.

```sh
sh -e <<'SH'
umask 077
case $(uname) in
  Darwin) dir="$HOME/Library/Application Support/Atelier" ;;
  *)      dir="${XDG_STATE_HOME:-$HOME/.local/state}/atelier" ;;
esac
mkdir -p "$dir"
tmp=$(mktemp "$dir/t3-token.XXXXXX")
trap 'rm -f "$tmp"' EXIT
t3 auth session issue --scope orchestration:read --subject mcp-client \
  --label atelier --ttl 90d --token-only > "$tmp"
test -s "$tmp"
chmod 600 "$tmp"
mv "$tmp" "$dir/t3-token"
SH
```

Run `atelier -S local api call t3.status` and confirm that `listing` is `ok`. Atelier rereads the file for each call and rejects symlinks or files readable by others.

Before expiry, run `t3 auth session list` and note the current Atelier session's ID. Issue a replacement using the same steps above. Once the new token passes the local check, run `t3 auth session revoke <session-id>` with the **old** session's ID.

Atelier sends the token only to a literal loopback address after checking T3's environment and process owner. It bypasses proxies and refuses redirects. Linux also checks the listening socket's owner. On macOS another local user could capture the token by listening on a stale runtime port while the recorded PID belongs to you.

## Recovery and troubleshooting

When upgrading the CLI, check the [revision 9 command and output changes](architecture.md#cli-migration-on-api-revision-9) before running scripts.

### Interrupted setup or missing tools

Repeat the Mac installer or run `atelier-setup` on Linux. On Atelier OS the next interactive login also retries an incomplete first run. Once the core is available, `atelier -S local setup` reapplies the adopted dotfiles and repairs services, restarting them only if their definitions changed.

If mise can't update itself, run `mise self-update` and retry. Setup needs at least 2026.12.4 on Mac or 2026.10.21 on Linux. If the Mac has two copies of `atelier`, check `mise bootstrap packages status` and the app's link in `/opt/homebrew/bin` before rerunning setup.

### Server unavailable

After upgrading, if systemd or launchd inherits `ATELIER_SERVER` or `ATELIER_HOST`, refresh the old service definition so the server always starts locally. Once active work finishes, run `atelier -S local setup` for a managed installation or `atelier -S local server install` for a standalone service. For the app’s bundled LaunchAgent, upgrade Atelier.app and run `atelier -S local mac restart`.

Check `atelier -S local server logs -n 50` and try `atelier -S local server start` if stopped. Once active operations finish, `atelier -S local server restart` can restart an unresponsive server through its service manager. Linux uses the user journal for `atelier.service`. macOS writes `~/Library/Logs/Atelier/server.log`.

- **Mac with the app.** If an older LaunchAgent holds the label `dev.atelier.server`, run `atelier -S local server install` to remove Atelier's old plist, then `atelier -S local mac restart`. Wait a few seconds and run `atelier -S local doctor`. App quit and restart work with the server stopped. Restart leaves a closed or already quitting app closed. For a pending upgrade, check **Update Installed** for work delaying the restart. Let it finish. See [Mac upgrades](../mac/docs/releases.md#with-mise).
- **Standalone server.** Without the app or full setup, run `atelier -S local server install` as your user. It writes a systemd user unit or launchd agent and restarts the server. Repeat after moving the binary or changing `ATELIER_SOCKET`. On headless Linux, run `sudo loginctl enable-linger "$USER"` once. `atelier -S local server uninstall` removes the standalone service and keeps its logs. It leaves the app's agent alone.

### Upgrade a revision 7 server

If a new CLI refuses a change or the Mac update menu cannot read the server's jobs, check `atelier -S local status --json` on the affected machine. Record the `host_id`, `instance_id` and API revisions. A revision 7 server cannot answer `job.list`. An unavailable list gives no assurance that the server is idle.

1. Pause new changes. Use the running build's own tools and the people or processes that started work to confirm that all changes have finished. If you cannot establish that, leave the server running.
2. Install the current core on Linux or the current Atelier.app on Mac. Ensure the managed service points at that installation. For a standalone installation that moved or an older Mac plist, follow [Server unavailable](#server-unavailable).
3. If the old server is still running, use `atelier -S local server restart` on that machine. This works through systemd or launchd independently of the API and can interrupt active work. For the bundled Mac agent, open the updated app if it is closed. If an older app is still running, use `atelier -S local mac restart` after its commands finish.
4. Check `atelier -S local status --json` again. Confirm the same host, a new instance and `api_min_revision <= 9 <= api_revision`. Check `atelier -S local job list --json` and `atelier -S local doctor`. The new history cannot establish outcomes of work started on the old API. Check the affected tools, service or OS separately before deciding whether another change is needed.

### Recover private job history

When the server reports unavailable history, changes stay blocked. Check `atelier -S local server logs -n 50` privately. Look for another server using the same state directory, an unreadable file, a different host identity, permissions or a full disk. Two sockets under one user can share state. Leave `jobs.json.lock` in place, even if it appears old. The running process owns the lock.

1. Pause new work and confirm all work has finished independently of the unavailable list. Identify every server using this directory. Stop the managed instance with `atelier -S local server stop` and let any test or foreground instance's owner close it normally.
2. Back up `jobs.json` and `host_id` together in private storage. On Linux the directory is `$XDG_STATE_HOME/atelier` when that variable is absolute, otherwise `~/.local/state/atelier`. On Mac it is `~/Library/Application Support/Atelier`. Keep identifiers, local logs and history private.
3. Check disk space and ownership by the service user. History must be a regular file readable and writable only by that user (mode `0600`). Repair access or restore a known-good same-host backup. Keep the original host identity. If history cannot be recovered, isolate the damaged file in the private backup while stopped. Starting without it creates an empty history and leaves previous outcomes unknown.
4. Run `atelier -S local server start`, verify the same host with `atelier -S local status --json` and check `atelier -S local job list --json`. Investigate the actual state of each interrupted change before doing anything further.

### Peer unreachable

- **Refused (5).** Use `-S local` on the same machine. For a peer, check both machines' owners, tags and sharing against the [admission rules](architecture.md#transport--trust).
- **Timeout (6) or unavailable (7).** Check that the peer is awake. Run `tailscale status` on both machines and inspect `tailnet` in the output of `atelier -S local server status --json` on the peer for binding or identity problems. Try the tailnet IP if MagicDNS fails. Allow TCP `8443` on `tailscale0` through the host firewall. Atelier OS already allows it.
- **Serve conflict.** A Serve mapping on `8443` intercepts Atelier traffic. Setup and `atelier -S local server install` remove only the legacy HTTPS mapping with just `/` pointing to `serve.sock`. If Linux needs root to remove that specific mapping, rerun setup or run `sudo tailscale serve --https=8443 off` after confirming the target. For an unrelated mapping, free the port separately. The `--no-serve` flag on install or uninstall skips cleanup and leaves any conflict in place. Leave T3's `443` and Rex's Linux `7297` alone.

### Stale or missing services

Check `atelier -S local service list` and `atelier -S local service logs name=rex lines=50`. After `mise upgrade` on Linux, use `atelier -S local service restart name=atelier` or `atelier -S local service restart name=rex` if the running version is stale. Wait for active work first. On Mac, open Rex.app to run Rex. On Linux, rerun setup after joining the tailnet to configure Rex's Serve mapping on `7297`.

If T3 reports `needs_repair`, wait until its threads are idle. **`atelier -S local service repair name=t3` restarts T3 and interrupts running threads.** If repair was interrupted, repeat it. For a missing installation, restore T3 first.
