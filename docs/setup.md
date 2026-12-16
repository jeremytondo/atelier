# Set up Atelier

Use your own account on a single-user machine. Full setup needs internet access, a GitHub login with access to the private [dotfiles](https://github.com/jeremytondo/dotfiles) and sudo on Linux. **Back up local configuration first.** Adopting the dotfiles can replace conflicting shell and GitHub CLI settings.

[Mac](#on-a-mac-with-atelierapp) · [Linux](#on-atelier-os) · [Verify](#verify-the-installation) · [Update](#update-atelier) · [Permissions](#optional-permissions) · [Recovery](#recovery-and-troubleshooting)

## On a Mac with Atelier.app

For the app alone, follow [Mac installation](../mac/README.md#install). For full setup on an Apple silicon Mac running macOS 27, run this in Terminal.

```sh
curl -fsSL https://raw.githubusercontent.com/jeremytondo/atelier/main/install.sh | sh
```

1. Approve Command Line Tools and complete [GitHub login](#github-scopes). If you dismissed the tools dialog, run `xcode-select --install`.
2. Open Atelier to register its bundled server. Allow it in Login Items. Under **Setup…**, grant Accessibility and check Space ordering. Enable Notifications for alerts.
3. Sign in to Tailscale for fleet access. Avoid running two installations of Tailscale.

Leave the app open for native actions. The bundled server runs independently at login.

## On Atelier OS

[Install the image](../os/README.md#installing-on-bare-metal) or provision a VM. Log in interactively at the console or over SSH. If interrupted, run `atelier-setup` again.

1. Complete [GitHub login](#github-scopes). If you need SSH access, add your public key to GitHub first. Setup imports keys only when no authorized keys exist.
2. On bare metal, scan the Tailscale QR code. For VMs or later enrollment, run `sudo tailscale up --qr` then `atelier-setup` again.
3. Allow sudo for the login shell, Tailscale operator and user services that stay running after logout.

## GitHub scopes

Approve the device code. Setup requests `repo read:org gist workflow read:project`, including permission to push workflow changes. Agents running as you can use that login. Check `gh auth status` and use `gh auth refresh -h github.com -s SCOPE` for missing scopes.

For an unattended VM with SSH and noninteractive sudo, replace `vm` with its destination.

```sh
gh auth token | ssh vm atelier-setup --token-stdin
```

This copies **all token privileges**. [Revocation](../os/README.md#revoking-github-access) affects every copy. Use separate logins for independent revocation.

## Verify the installation

```sh
atelier --host @self doctor
atelier --host @self server status --json
atelier --host @self whoami --json
```

Expect `peer_credentials` locally. Review [peer access](architecture.md#transport--trust) before joining machines to the same personal tailnet. From another machine, substitute the peer's name in `atelier --host ws1 whoami --json`. Verify the host ID and `you.admission` of `tailscale_owner`. Fleet snapshots may be stale.

## Update Atelier

Check the target with `atelier --host HOST whoami --json` or `atelier hosts`. Choose one command.

```sh
atelier --host @self update
atelier --host mini update
atelier update --host mini --host ws1
```

Use `atelier update --host @all` for the entire fleet, coordinator last. Omit `--host` to update only this machine. Inspect every row. Only `updated` and `unchanged` confirm activation. For lost replies, see [job recovery](#job-recovery).

- **Mac.** Use one [mise-managed cask](../mac/docs/releases.md#with-mise) tracking `latest`. Direct Homebrew users should upgrade the installed cask with Homebrew. For pending activation, check **Update Installed** in the menu or reopen a closed app. Compare installed and running builds with `atelier --host @self version --json`.
- **Linux.** The managed service must follow the mise `global/atelier` link. See [Core release channels](#core-release-channels).

### Upgrading older installations

If `atelier --host HOST api describe atelier.update` cannot find the method, upgrade locally first. On a mise-managed Mac use `mise -C "$HOME" bootstrap packages upgrade --yes brew-cask:jeremytondo/tap/atelier` (append `@dev` for dev). On Linux follow the channel instructions below.

Upgrade the CLI, server and Mac app together. Check the [API revision requirements](api.md#api-revision) and review older scripts before changing machines.

- Unset `ATELIER_HOST` and `ATELIER_SERVER`. Use `--host NAME` or `--endpoint ADDRESS` for one exact destination. Preserve the original route for recovery.
- Revision 10 requires a local upgrade on revision 9 machines. Check every `hosts[]` entry in live reports. A failed connection only describes reachability from the caller.
- Review `atelier tools update --host @all --preview`, then confirm once with `atelier tools update --confirm ID` on the same coordinator.
- Use `atelier job wait ID --timeout 10m --json`. See the [migration notes](release-notes.md) for other breaking changes.

## Core release channels

Linux defaults to stable Core independently of the OS image. For dev, merge this entry into the existing `[tools]` section of `~/.config/mise/config.local.toml`. Remove only that entry to return to stable.

```toml
[tools]
"github:jeremytondo/atelier" = { version = "latest", version_prefix = "core/dev/v", prerelease = true, minimum_release_age = "0s" }
```

After either switch, check the selected version and service path from your login shell.

```sh
cd "$HOME"
mise install github:jeremytondo/atelier
mise exec -- atelier --host @self version --json
systemctl --user show atelier.service -p ExecStart
```

Wait for active work to finish. If the unit uses mise's old `latest` link, run `mise exec -- atelier --host @self setup` once to migrate it. This can reapply settings and restart services. For subsequent local upgrades run `mise upgrade github:jeremytondo/atelier` from home. [Restart the idle server](#server-unavailable) if its build differs from the CLI.

## Optional permissions

### Restricted development VM

Use `~/.config/atelier/fleet.json` on each machine. Substitute stable node IDs from `tailscale status --json`, the VM's only tag and the manager's numeric user ID and login. Use a regular file owned by the server user, mode `0600`, at most 16 KiB. Symlinks, duplicate fields and malformed files grant no access.

On the **manager**, include the VM in fleet discovery even while it sleeps.

```json
{"vm_node_id":"nVM","vm_tag":"tag:dev-vm","manage":true}
```

On the **VM**, authorize that manager to make changes.

```json
{"vm_node_id":"nVM","vm_tag":"tag:dev-vm","manager_node_id":"nPersonal","manager_user_id":123,"manager_login":"me@example.com"}
```

Management gives the VM no return access. To allow the VM to send notifications, opt in separately on the **receiving Mac**. If it also manages the VM, include `"manage":true` in the same object.

```json
{"vm_node_id":"nVM","vm_tag":"tag:dev-vm","allow_notify":true}
```

Reconnect after correcting grants. On the manager check `atelier --host dev whoami --json` for `tailscale_manager`. On the VM use `atelier --host mini api list` against the Mac. Only revision discovery, help and live notifications are available. Verify the destination independently.

### OS updates over the API

**This lets local callers, personal peers and authorized managers change the OS and reboot the machine.** The server needs passwordless sudo even for status.

With sudo 1.9.10 or later (needed for the channel regular expression), run `sudo visudo -f /etc/sudoers.d/atelier-os`. Replace `<user>` with the server's user and keep the rule on one line.

```
<user> ALL=(root) NOPASSWD: /usr/bin/bootc status --json, /usr/bin/bootc upgrade --download-only, /usr/bin/bootc upgrade --from-downloaded, /usr/bin/bootc upgrade --from-downloaded --apply, /usr/bin/bootc rollback, /usr/bin/bootc rollback --apply, /usr/bin/systemctl reboot, /usr/bin/bootc ^switch --download-only ghcr\.io/jeremytondo/atelier-os:(stable|dev|v[0-9]+\.[0-9]+\.[0-9]+)$
```

Verify with `atelier --host @self os status`. See [OS updates](../os/README.md#updating-a-machine) and [local recovery](../os/README.md#local-recovery).

### T3 Code projects and threads

Status works without a token. For listings, issue a private token on each T3 machine. Keep `--scope orchestration:read` to exclude write and operate access. Even read access permits full transcripts. Run as the server user with the server's state directory settings.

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

Run `atelier --host @self api call t3.status` and check that `listing` is `ok`. Before expiry, record the old ID with `t3 auth session list`, repeat the steps and verify the new token before running `t3 auth session revoke OLD_ID`. On Mac another local user could capture the token by listening on a stale runtime port while the recorded PID belongs to you.

## Recovery and troubleshooting

### Job recovery

**Never repeat a change automatically after losing a reply.** Keep the original server selector and route, including any relay. Verify the same `host_id` with `status --json`. Stop on a different identity.

- **Known ID.** Run `atelier --host HOST job get ID --json` or `atelier --host HOST job wait ID --timeout 30m --json`. Check partial results and verification even on failure. Interrupting a wait leaves the job alone.
- **Unknown acceptance.** Inspect `job list` and current service, tool or OS state. Similar entries and missing history cannot establish whether the request ran.
- **Fleet tools.** Inspect every target in the coordinator job. After it ends, use `atelier --host @self job recover ID` on the original coordinator. Follow up only on confirmed job IDs with matching host identities at their recorded endpoints.

### Server unavailable

Check `atelier --host @self server logs -n 50`. Start a stopped server with `atelier --host @self server start`. Before restarting, pause new work and check `atelier --host @self job list --json`. **An unavailable list cannot establish idleness.** On older servers without job support, confirm completion with the operators and tools involved. If uncertain, leave the server running.

For an idle server use `atelier --host @self server restart`. This works through the service manager even with the API down. On Mac, reopen a closed app or run `atelier --host @self mac restart` for a running one. Verify the original host ID, new instance, compatible revision and running builds with `status --json`, `version` and `doctor` on that machine.

For a standalone service, run `atelier --host @self server install` after moving the binary or socket. On headless Linux enable linger with `sudo loginctl enable-linger "$USER"`. If an old standalone plist blocks the bundled Mac agent, run the install command then restart the app.

### Recover private job history

When the server reports unavailable history, changes stay blocked. Check `atelier --host @self server logs -n 50` privately. Look for another server using the same state directory, an unreadable file, a different host identity, permissions or a full disk. Two sockets under one user can share state. Leave `jobs.json.lock` in place, even if it appears old. The running process owns the lock.

1. Pause new work and confirm all work has finished independently of the unavailable list. Identify every server using this directory. Stop the managed instance with `atelier --host @self server stop` and let any test or foreground instance's owner close it normally.
2. Back up `jobs.json` and `host_id` together in private storage. On Linux the directory is `$XDG_STATE_HOME/atelier` when that variable is absolute, otherwise `~/.local/state/atelier`. On Mac it is `~/Library/Application Support/Atelier`. Keep identifiers, local logs and history private.
3. Check disk space and ownership by the service user. History must be a regular file readable and writable only by that user (mode `0600`). Repair access or restore a known-good same-host backup. Keep the original host identity. If history cannot be recovered, isolate the damaged file in the private backup while stopped. Starting without it creates an empty history and leaves previous outcomes unknown.
4. Run `atelier --host @self server start`, verify the same host with `atelier --host @self status --json` and check `atelier --host @self job list --json`. Investigate the actual state of each interrupted change before doing anything further.

### Peer unreachable

Check Tailscale identity, tags and [admission](architecture.md#transport--trust) on both machines. Check `atelier --host @self server status --json` on the peer and try its tailnet IP. Allow TCP `8443` on the Tailscale interface. Check `tailscale serve status` for a conflicting mapping. Setup can remove the legacy root mapping to `serve.sock`. Preserve unrelated mappings, including T3 and Rex.

For stale services check `atelier --host @self service list` and the affected service's logs. **T3 repair interrupts running threads.** Wait for them to finish before requesting repair.
