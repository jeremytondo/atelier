# Running the Atelier server

Every machine runs `atelier server` as a service for its user. It serves local processes on `server.sock`, and the tailnet owner's other machines on its own tailnet listener: plain HTTP on `:8443` at the machine's Tailscale addresses, which peers reach as `http://<machine>.<tailnet>.ts.net:8443`. No Tailscale Serve sits in front of it. See [the architecture](architecture.md#transport--trust) for why there are two listeners, and whom the tailnet one admits.

## Setting up a machine

`atelier setup` sets up a machine for its owner and wires the whole stack, so nothing is left to do by hand. It needs one thing from the owner, a GitHub login. On Atelier OS, the image's `atelier-setup` bootstrap installs mise, gh and the core, then runs it at first login (see [Setting up a new machine](../os/README.md#setting-up-a-new-machine)); on a Mac, `install.sh` does the same (see [Setting up a Mac](../README.md#setting-up-a-mac)).

### What Atelier and the dotfiles own

| | Owns |
| -- | -- |
| Atelier (`atelier setup`) | The machine's role; the GitHub login; whatever needs root or the machine's identity: SSH keys, the tailnet, Tailscale's operator, linger and the login shell; and the services, with Rex's Tailscale Serve port. A service and its port share a socket, so both halves live in one place, `internal/service`, and never drift apart. |
| The owner's dotfiles, [jeremytondo/dotfiles](https://github.com/jeremytondo/dotfiles), a mise setup repository | The tools, configs and apps each role gets. They write no services and no Serve ports, and never need root. Their README has the [file-by-file split](https://github.com/jeremytondo/dotfiles#what-owns-what). |

### Roles

A machine's role says how its owner uses it. Each role is a [mise module](https://mise.jdx.dev/bootstrap/modules.html) of the dotfiles, `config.<role>.toml`, beside the shared `config.toml`.

| Role | Machines | The module installs | Setup wires |
| -- | -- | -- | -- |
| `desktop` | Every Mac | `Atelier.app` and `Rex.app` with mise's `brew-cask:`, without Homebrew. The app's `atelier` is linked into `/opt/homebrew/bin` | Removes setup's own copy of the core; wires the server `Atelier.app` runs and removes any legacy Serve `:8443` rule |
| `workstation` | Every Linux machine: every Atelier OS machine (including VMs; note `whoami` reports a VM's machine kind as `vm`) | The core (`github:jeremytondo/atelier`) and Rex (`http:rex`) with mise; T3 Code and its service | The Atelier service (removing any legacy Serve `:8443` rule); Rex's service and `:7297` (see [Rex and T3 Code alongside Atelier](#rex-and-t3-code-alongside-atelier)) |

Setup writes the role as the top-level `env = ["<role>"]` of `~/.config/mise/miserc.local.toml`, which stays on the machine, before anything else changes it, so a run that stops partway still leaves the machine with its role. It keeps the rest of the file, other modules in that list among them, and stops, changing nothing, if it can't read the list. The platform decides the role: a Mac is a desktop, and a Linux machine a workstation. `--role` only confirms it, and setup refuses a role the machine can't take. A role recorded from before is replaced; what its module installed stays until `mise bootstrap unapply <role>` removes it.

### What setup does

1. On a Mac, it installs Apple's Command Line Tools, for git. macOS asks first, in a dialog on the Mac's screen, and setup waits until the install finishes. If the dialog is closed, `xcode-select --install` opens it again.
2. It logs in to GitHub with a device code, or with the token `--token-stdin` reads. gh keeps the login, in the Keychain on a Mac, and git uses it over HTTPS. A login that's missing some of [the scopes setup asks for](#github-scopes), such as one made before setup asked for `workflow`, is made again, keeping the scopes it has; without someone at a terminal or a token on standard input, or if the new login doesn't finish, setup says how to add them and keeps the login.
3. It checks that mise is new enough for the role's module: 2026.12.4 on a desktop, 2026.10.21 on a workstation. An older one updates itself with `mise self-update`, since the bootstrap installed it in the home directory; if that fails, setup stops and says so.
4. It writes the role.
5. On Linux, it adds the GitHub account's SSH keys when `~/.ssh/authorized_keys` has none, joins the tailnet on bare metal (`tailscale up --qr --operator=<user>`), makes the owner Tailscale's operator once the machine is on the tailnet, turns on linger, so the user's services run without a login session, and sets zsh as the login shell. A Mac is where SSH sessions start, not where they arrive; its Tailscale app joins the tailnet and lets its user change Serve, with no operator; and its LaunchAgent and zsh need nothing.
6. It adopts the dotfiles with `mise bootstrap --adopt jeremytondo/dotfiles --take-remote-all`, which installs the shared tools and configs and the role's module, or runs `mise bootstrap` once they're adopted. `--dotfiles OWNER/REPO` adopts another repository, for testing.
7. It wires what they installed. On a desktop, it removes the bootstrap copy of the core that ran setup, once `/opt/homebrew/bin/atelier` is `Atelier.app`'s (until then it stops and says why), so the app's is the only `atelier` and always matches the version bundled with the app and its server; and wires the app's server, as [`atelier server install` does beside the app](#on-a-mac-with-atelierapp). Open Atelier once, so it starts the server at every login. On a workstation, it frees `:8443` if a legacy Serve rule remains, then runs the core from mise's `latest` link as the Atelier service (so it follows `mise upgrade` and binds `:8443`), and runs Rex's server as its service with `:7297`; a machine without Rex leaves that for a later run.
8. It checks the services, as `atelier doctor` does, giving a server it just started up to 3 seconds to answer, and shows what it found.
9. It records that setup is done, in `~/.local/state/atelier/setup-done`, and starts a zsh login shell.

Every step is skipped when its result is already there, so a run that failed or was interrupted can simply run again, and running setup on a machine that's set up puts back anything that drifted. It rewrites a service's definition, and restarts its server, only when the definition changed, since a restart cuts short what Atelier or Rex's sessions are doing; otherwise it only makes sure the service is enabled and running. After `mise upgrade`, `atelier service restart atelier` or `rex` starts the new build. Setup runs mise in the home directory, so a project's `mise.toml` never gets in the way.

Setup changes Serve as root on Linux, since some versions of `tailscaled` let only root point Serve at a socket, and as the user on a Mac. It never takes a port that points somewhere else: it stops and says how to free it. Off the tailnet, as a VM may be, it leaves Tailscale for a later run.

**Why `:8443` has to be free.** A Tailscale Serve rule on `:8443`, which earlier versions set up, takes the port ahead of the server's listener; see [Why not Tailscale Serve](architecture.md#transport--trust).

### GitHub scopes

Setup asks GitHub for `repo read:org gist workflow read:project`: what `gh auth login` asks for, plus `workflow`, so git can push changes under `.github/workflows/`, and `read:project`, for `gh project`. Agents run in bypass-permissions mode on a workstation, so its token is effectively theirs too. Setup leaves out admin and destructive scopes on purpose: `delete_repo`, `admin:org`, `admin:repo_hook`, and `write:packages`, which could replace the published Atelier OS image every machine updates from. Add one by hand when it's needed, with `gh auth refresh -h github.com -s <scope>`.

Each run checks the login's scopes, from the `X-OAuth-Scopes` header of `gh api --include user`, and logs in again, with a device code or the `--token-stdin` token, when any are missing. A device login asks for setup's scopes plus the ones the login already has, so a scope added by hand stays. A broader scope counts, such as `admin:org` for `read:org`. If the new login doesn't finish, because it's declined, its code expires or GitHub can't be reached, setup keeps the old login, says how to add the missing scopes with `gh auth refresh`, and goes on. When the scopes can't be read, because GitHub can't be reached or the token is a fine-grained one with no scopes, setup says so and keeps the login.

Setup only limits the scopes of its own device login. A token handed over with `--token-stdin` brings whatever scopes the machine it came from has, admin ones included; setup stores it as it is, and says which of its own scopes it lacks.

## Installing the service

```sh
atelier server install
```

On a workstation, `atelier setup` does this, and everything in [Prerequisites](#prerequisites), restarting the server only when its definition changed; see [Setting up a machine](#setting-up-a-machine). Run `install` by hand on a machine setup didn't set up, or to restart the server with its definition rewritten: `install` always restarts it.

`install` turns off an old Tailscale Serve `:8443` (see [Why `:8443` has to be free](#what-setup-does)), then writes the service definition and starts the server now and at every login:

| | Linux | macOS |
| -- | -- | -- |
| Service | systemd user unit `atelier.service` | launchd LaunchAgent `dev.atelier.server` |
| Definition | `$XDG_CONFIG_HOME/systemd/user/atelier.service` (`~/.config/systemd/user/` by default) | `~/Library/LaunchAgents/dev.atelier.server.plist` |
| Logs | the user journal | `~/Library/Logs/Atelier/server.log` |
| Restarts | `Restart=on-failure` | `KeepAlive` unless it exits cleanly |

The service runs the `atelier` binary that ran `install` (the one on `PATH`, such as mise's `latest` link, when that's the same binary), with `server.sock`'s path spelled out, so the server always listens where the CLI looks. On macOS it gets a fixed `PATH` (`~/.local/bin`, mise's shims, `/opt/homebrew/bin`, `/usr/local/bin` and the system's), since launchd's own is too bare, and fixed so that installing again from another shell changes nothing. Run `install` again after moving the binary or changing `ATELIER_SOCKET`; it replaces only a definition it wrote itself.

The server then listens on the tailnet itself (`tailnet://:8443` in `server.status`); see [Transport & trust](architecture.md#transport--trust) for binding, admission, and DNS-rebinding rules.

- **Host firewall:** peers must be able to reach TCP `:8443` on `tailscale0`. Atelier OS allows this by default; on another Linux with firewalld or ufw, allow it once: `sudo firewall-cmd --permanent --zone=trusted --add-interface=tailscale0 && sudo firewall-cmd --reload` or `sudo ufw allow in on tailscale0 to any port 8443 proto tcp`.
- **Legacy Serve cleanup:** `install` never touches `:443` (T3 Code) or `:7297` (Rex), and only turns off a legacy `:8443` Serve rule pointing at `serve.sock`; `--no-serve` skips that step.

### On a Mac with Atelier.app

A desktop Mac doesn't need `install` to run the server: `Atelier.app` runs it from inside itself, so the app, `atelier-mac` and the running server are always one build. The released app carries a LaunchAgent, `Contents/Library/LaunchAgents/dev.atelier.server.plist`, whose `BundleProgram` is the app's own `Contents/Helpers/atelier`, and asks `SMAppService` for it whenever it opens. macOS then starts the server at every login and lists it under Atelier in Login Items, and an agent switched off there stays off. The agent runs `atelier server run --log` with the default socket path and a fixed `PATH` (`/opt/homebrew/bin`, `/usr/local/bin` and the system's); on a Mac with `Tailscale.app`, the core always runs the app's own `tailscale` binary, with `TAILSCALE_BE_CLI=true` so it acts as the CLI rather than starting the app, whether or not its `/usr/local/bin/tailscale` launcher is installed. So a Mac running Homebrew's open-source `tailscaled` instead shouldn't keep a `Tailscale.app` in `/Applications`.

When the app opens and launchd hasn't loaded the agent, as after Homebrew took it out of launchd for an upgrade, the app unregisters and registers it again, which has launchd load it from the app as it is now. It does the same, once a run, when the server it connects to isn't the build it carries, but only once the server is known to run no op (`op.list`, less `service.logs`, as `service.restart` counts them), since a reload cuts them short. A server that doesn't answer within 10 seconds, or a link that's down, is no answer, and the app asks again; the connection's end or a quit ends the wait with no reload, and the next connection decides afresh. Past 15 minutes it leaves a notice and keeps waiting; it never reloads without being told no op is running. Meanwhile the menu shows the wait under Update Installed, naming the ops it waits for and marking it overdue past 15 minutes, and `atelier-mac doctor` reports it. `atelier-mac restart` returns before that has finished, so give it a few seconds before `atelier-mac doctor`.

An update that replaces the app under a running one, as mise's does, which skips the cask's `uninstall` stanza, is finished by the app itself. Every 30 seconds it reads the `Info.plist` of the app where it runs from, and when that's another version or build, it restarts as it, by running that app's own `atelier-mac restart`: once no command is running, and once the server runs no op. With no connection to the server up, there's no op to cut short, and nothing holds the restart up; a server that's connected but doesn't answer `op.list` within 10 seconds, or answers what can't be read, may be running anything, so the app waits for it as for an op, but restarts once it has had no answer for 15 minutes in a row; any answer starts that over. Ops the server names are never cut short by the app's own doing: past 15 minutes of them it leaves a notice and keeps waiting, however long they run, and only Restart Now in the menu restarts without waiting for them, and the new app's reload still waits. Once it first sees the update, and again just before each restart, it checks that the new app, and the `atelier-mac` in it, are intact and signed with Developer ID by the team compiled into the running app (`Build.team`, which packaging writes), so a build signed by anyone else never runs; the check just before is the one that counts. That `atelier-mac` is then started suspended, and runs only once the code macOS loaded for it meets the same requirement, so a file written over it after the check is killed before it runs; the attempt then counts as a failed one. A refusal is only remembered while nothing in the app has been written since, and only when the code itself is at fault, and it takes back Restart Now. A check that couldn't be made, as when a read fails or the trust evaluation gives no verdict (`errSecCSSignatureNotVerifiable` and `errSecCSSignatureUntrusted` among them, since a fault in the system's trust service gives those too), is no refusal: nothing runs meanwhile, but the menu says the check couldn't be made, keeps Restart Now, and keeps a Restart Now already chosen, and the next look checks again; past 15 minutes of that it's overdue, with a notice. A refused app, or one whose check couldn't be made, is checked again at every look, past the five tries and between them, so the update never sticks on it; a refusal unchanged isn't read in full again. Restart Now is for the build it was chosen for only: another build installed meanwhile, or seen halfway through its copy, waits for ops and tries as any does. A restart that leaves the app running is tried again after a minute, then after twice as long each time, five times in all; after that it stays as it is, overdue, and only Restart Now tries again, which it offers too when a refused build passes after that. From its second failure in a row the update is no longer reported as in progress. A quit closes Atelier to commands at once and stops all of it, so nothing undoes the quit, and once a quit has begun no restart starts, and a quit asked for is told Atelier is quitting already. `atelier-mac restart` leaves closed an app that went after saying so, and one too old to say why it's busy; one that said only that a command was running and then went ended by itself, as by a crash, and is opened again. Once the app agrees, `atelier-mac restart` waits for its process to end, up to 10 minutes, before opening the installed one. While it runs, it holds a lock on `~/Library/Application Support/Atelier/restart.lock`, which names the app it opens and how far it has got. `atelier-mac doctor` passes the moment between the two apps, once the old app's process has ended and the new one is being opened, when neither answers and the server is still the old build's; while it still waits for the old app to end, an old app that has gone from its socket or doesn't answer is a problem, as it may be hanging on its way out. The lock goes with the process, so a restart that died never leaves doctor passing, and only one restart runs at a time: another started meanwhile says so and leaves Atelier to the first. The lock file is only used when it's a regular file of the user's in a folder of the user's, never through a link, so a `restart` under `sudo` neither follows a link planted there nor leaves a file of root's that keeps the user's restarts from it. Meanwhile the menu shows the update under Update Installed, and `atelier-mac doctor` reports the older build running as in progress rather than as a problem, until a part of the switch has gone on past 15 minutes or the update is refused; doctor itself has the app read the new `Info.plist` at once and changes nothing, so for up to one look, 30 seconds, it may report a new build as starting before the app has checked its signature. The menu also shows the app's build and the running server's version against the one the app carries. A development build, which carries no server and no team, and an app not run from an Applications folder never restart by themselves; when Homebrew has quit and reopened the app already, there's nothing left to do.

`install` knows the app runs the server when `/Applications/Atelier.app` carries the agent. It then writes no plist and starts nothing; it only turns off an old Serve `:8443`, with the same checks and permission errors as above, since that may need Tailscale's permission, which the app doesn't ask for. The app's server listens on the tailnet itself, as any other does. `status`, `start` and `stop` act on the app's agent, by its label: `start` is `launchctl kickstart`, and `stop` sends `SIGTERM`, after which launchd leaves the server stopped until `start` or the next login.

The app's agent and the one `install` writes have the same label, `dev.atelier.server`, so launchd never runs both. A plist an earlier `install` wrote would hold the label, so the app registers nothing while it's there, `atelier-mac doctor` reports it, and `install` removes it, stopping its server only when launchd loaded that one. Then run `atelier-mac restart`, so the app loads its own. `uninstall` likewise never stops the app's agent. Homebrew's `uninstall launchctl:` deletes that plist too.

### Prerequisites

- **Root, to turn off an old `:8443` on Linux.** `tailscaled` lets only root change Serve's config while it serves a Unix socket, as the old rule does, so Tailscale's operator can't remove it. `atelier setup` changes Serve as root. A non-root `install` exits 5 (`refused`) and says to run `atelier setup`, or to turn the rule off yourself and run `install` again:

  ```sh
  sudo tailscale serve --https=8443 off
  ```

  On a Mac, `Tailscale.app` lets its user change Serve.

- **Linger, on a headless Linux host.** systemd stops a user's services when their last session ends, unless linger is on. `install` doesn't turn it on; on a machine nobody logs in to, run once:

  ```sh
  sudo loginctl enable-linger $USER
  ```

  `atelier setup` already does this on Linux.

## Managing it

| Command | Does |
| -- | -- |
| `atelier server status [--json]` | The service's state, whether `server.sock` answers, and, under `tailnet`, whether the machine is on the tailnet and where the server listens there, as its `server.status` says: the addresses it's bound at on `:8443`, `listening` when that's all of them, the `problem` why not, and a `warning` when it can't read the addresses now. On a Mac with Atelier.app the service is the app's agent (`app_runs_server`). |
| `atelier server start` / `stop` | Starts or stops the installed service. A stopped service starts again at the next login. On a Mac with Atelier.app they start and stop the server the app's agent runs. |
| `atelier server logs [-n LINES] [-f]` | `journalctl --user -u atelier.service` on Linux; tails `server.log` on macOS, which the app's agent writes too. |
| `atelier server uninstall [--no-serve]` | Stops and disables the service and removes the definition it installed, keeping the logs; also turns off an old Serve `:8443` (`--no-serve` skips that, and anything else on `:8443`, or Tailscale being down, is only noted). On a Mac with Atelier.app it never touches the app's agent. |
| `atelier doctor [--json]` | Checks the machine as a whole, and changes nothing: that the first `atelier` on `PATH` is the role's (`Atelier.app`'s on a desktop, mise's on a workstation) and the only copy; the service, `server.sock`, that the server listens on the tailnet, and that no Tailscale Serve rule takes `:8443`; Rex, on a workstation with its service and `:7297`; T3 Code on a workstation; and on a workstation, Tailscale's operator. Off the tailnet, Tailscale's checks don't apply. Exits 1 when something needs fixing; `atelier setup` fixes most of it. See [Rex and T3 Code alongside Atelier](#rex-and-t3-code-alongside-atelier). |
| `atelier server run [--log]` | Runs the server in the foreground, as the service does. `--log` appends everything it writes, a crash included, to `~/Library/Logs/Atelier/server.log`, or says why it can't and keeps to stderr. |

These commands manage the machine they run on (see [docs/surface.md](surface.md) for `-H` scope). `start`, `stop`, `logs` and `uninstall` don't need the socket path, so they work even without `$XDG_RUNTIME_DIR`. Errors follow the CLI's exit codes: `refused` (5) for a Tailscale permission problem or a definition atelier didn't write, `not_found` (3) when the service isn't installed, and `unavailable` (7) when systemd, launchd or Tailscale can't be reached.

## OS updates over the API

On Atelier OS, the server serves `os.*` (`os.status`, `os.update`, `os.switch`, `os.rollback`, `os.reboot`), the API's `atelier os`; the `os` capability is absent on macOS and on machines without the Atelier OS image and `bootc`. Changes run as ops: `os.update`, `os.switch` and `os.rollback` reboot only when called with `"reboot": true`, and `os.reboot` always reboots. `atelier -H <host> os` calls these.

bootc needs root. The server can't answer a password prompt, so it runs `sudo -n`, and where sudo would ask for a password, `os.*` fails with `refused` (5). Let the server's user run exactly the commands `os.*` runs, and nothing else, without a password, once, with `sudo visudo -f /etc/sudoers.d/atelier-os`, as one line:

```
<user> ALL=(root) NOPASSWD: /usr/bin/bootc status --json, /usr/bin/bootc upgrade --download-only, /usr/bin/bootc upgrade --from-downloaded, /usr/bin/bootc upgrade --from-downloaded --apply, /usr/bin/bootc rollback, /usr/bin/bootc rollback --apply, /usr/bin/systemctl reboot, /usr/bin/bootc ^switch --download-only ghcr\.io/jeremytondo/atelier-os:(stable|dev|v[0-9]+\.[0-9]+\.[0-9]+)$
```

The last rule is a regular expression, which needs sudo 1.9.10 or later, for the channels `os.switch` takes. Or run the server as root. `atelier os` itself still asks for sudo's password as usual.

That rule trusts every caller the server admits to change and reboot the machine: local processes running as the server's user on `server.sock`, and, over the tailnet listener, the tailnet user who owns the machine, from any of their other machines. Every node that owner owns, tagged and shared-in nodes aside, is trusted to call mutating methods, `os.reboot` included. Don't run the service on a machine other people log in to.

Once an `os.*` op has started running bootc it can't be canceled: `op.cancel` fails with `refused` (5), since stopping bootc midway could leave the system broken, and sudo runs it as root, out of the server's reach. A server that shuts down meanwhile doesn't wait for it; bootc carries on and finishes on its own.

## Tools, services, Rex and T3 Code over the API

The server serves `mise.*`, `service.*`, `rex.*` and `t3.*`. Each method's exact behavior, params, limits, errors and examples live in the method registry: run `atelier api describe <method>` or check [surface.md](surface.md). State for these namespaces is read on demand, not pushed as events, except the services' versions, which the server publishes as `service.versions` when they change (see `atelier skill show` for published event topics). This section covers operator setup and host requirements.

### mise (`mise.*`)

The `mise` capability is live when the server finds `mise` in `~/.local/bin` or on its `PATH` (a systemd user service's `PATH` usually omits `~/.local/bin`). It runs in the user's home directory so it reads global config.

```sh
atelier api call mise.status
atelier api call mise.upgrade '{"tools":["node"]}'
atelier op wait <op_id> --for 15m
```

### User services (`service.*`)

Only these services can be named; any other name fails with `not_found` (3) and runs nothing:

| Name | Linux (systemd user unit) | macOS (launchd label, `gui/<uid>`) | Log |
| -- | -- | -- | -- |
| `atelier` | `atelier.service` | `dev.atelier.server` | The journal on Linux; `~/Library/Logs/Atelier/server.log` on macOS. |
| `rex` | `rex.service`, which `atelier setup` installs on a workstation | none: `Rex.app` runs its own server, which isn't managed, so `rex` is `not_supported` (4) | The journal. |
| `t3` | `t3code.service` | `com.t3tools.t3code.service` | `$T3CODE_HOME/userdata/logs/boot-service.log` (`~/.t3` unless `$T3CODE_HOME` is absolute); on Linux, the journal until that file exists. |

Requires the `systemd` capability on Linux or `launchd` on macOS. System binaries (`systemctl`, `journalctl`, `launchctl`, `tail`) are invoked from standard system paths rather than `PATH`. See `atelier api describe service.restart` and `service.logs` for self-restart and concurrency rules.

```sh
atelier service list
atelier service restart rex          # waits for the op, up to 2m
atelier service repair t3            # repairs T3's service, as T3 says to; waits up to 3m
atelier service logs t3 -n 50 -f     # cancels the op when interrupted
```

#### Versions and drift

`service.list` reports each service's versions beside its state, which they don't replace: `rex` on a Mac is `unsupported` as a service, yet its versions are read from the server `Rex.app` runs. Each service has:

| Field | Means | From |
| -- | -- | -- |
| `running` | The version running now | This server's build (`atelier`); Rex's `server.version` (`rex`); T3's runtime file and environment descriptor (`t3`) |
| `installed` | The version a restart would start | On Linux, the mise install the unit's `ExecStart` runs through mise's `latest` link (`atelier`, `rex`); on a Mac, the core bundled in `Atelier.app` (`atelier`); the `t3@<version>` `t3 service status` names (`t3`). Not read for Rex on a Mac, since `Rex.app` updates itself and its helper's `Info.plist` lags |
| `needs_restart` | `running` and `installed` differ | Core versions without their `v`; Rex's by release, then by build number when both give one (mise's `1.0.2.3099+<commit>` is the server's `1.0.2-snapshot.3099`); T3's as strings |
| `behind`, `latest`, `checked_at` | A newer version is out | `mise outdated` for `github:jeremytondo/atelier` and `http:rex`, on Linux only, run with `MISE_USE_VERSIONS_HOST=0` from `~/.local/bin/mise`. It reaches the network, so each tool is checked when it's first read, when its installed version changes, and hourly, never on a call; a check that fails is tried again 5 minutes later, keeping what the last one found. T3's version changing never runs it |
| `channel` | The release channel it follows | Its version: a core `vX.Y.Z` is `stable`, a `devel-…` build (`Atelier.app`'s dev cask) `dev`; Rex's `-preview.N` or `-snapshot.N` suffix, or none for `stable`; T3's `-nightly…` suffix. `unknown` without a version |

What can't be read is left out, so a missing `needs_restart` or `behind` means unknown, never false: Macs report `behind` as unknown, as Homebrew and `Rex.app`'s updater would each need their own check, and so does T3, which updates itself. For `t3`, `verdict` is T3's own, from `t3 service status`: `installed`, `not_installed`, `needs_repair` (its systemd unit or LaunchAgent still launches an older build than the one T3 runs now, as after T3 updated itself) or `unknown`.

The server reads the versions in the background when it starts, every 5 minutes and after a restart, and publishes them as a `service.versions` event when they change, so the fleet keeps every machine's without polling. `service.list` never reads them itself: it answers with the last read, waiting up to 5 seconds (less when the caller's deadline is near) for the first one just after the server starts; that read finishes before mise is first asked about `behind`, which can take a while, so `behind` arrives later, in a `service.versions` event. A repair reads them again before it ends, so its result and the next `service.list` agree; a restart's result still shows the versions from before it, until the read that follows. `atelier doctor` notes a T3 service that needs repair too, without failing: it's expected after each of T3's own updates.

#### Repairing T3's service

`service.repair` (`atelier service repair t3`) repairs only `t3`'s service; any other service is refused (5). It runs `t3 service status`, and when it says `needs an update or repair`, runs `<t3> service install` as an op, the way the dotfiles' workstation hook does during `mise bootstrap`, with the `t3` its `Next:` line names, only when that's an executable `t3` directly in `$T3CODE_HOME/runtime/versions/<version>/` (`~/.t3` by default). Anything else the `Next:` line names is never run: `~/.local/bin/t3` repairs the service instead, and the op's log says so. A service T3 says is installed is left alone; one that isn't installed fails with `not_found`.

**Repairing T3 restarts T3's server, which interrupts every thread running in it.** Run it when nothing is running there, or when you've decided it can be cut short. From another machine, run it with `atelier -H <peer> service repair t3`, or through this machine's server with `atelier fleet call <peer> service.repair '{"name":"t3"}'` and then `fleet call <peer> op.wait` with its `op_id`.

Once `t3 service install` runs, the op lets it finish, but restarting Atelier's own server meanwhile (`service restart atelier --force`, or an upgrade that restarts it) kills it partway. It's safe to run again: run `atelier service repair t3` once more.

### Rex and T3 Code alongside Atelier

Rex and T3 Code are released on their own schedules: Rex comes from mise (`http:rex` on a workstation) or `Rex.app` (on a desktop Mac), and T3 Code updates itself. The Atelier server never depends on either. Their capabilities are live only while they answer, and a Rex or T3 Code that's missing, stopped, or answers in a way Atelier doesn't read only takes `rex.*` or `t3.*` away. `atelier doctor` reports which, and so does `atelier setup` at its end: on a workstation, where both are expected, a missing or stopped one is a problem; on a desktop it's only noted; an incompatible one is a problem everywhere.

On a workstation, which is a Linux machine, `atelier setup` runs Rex's server as a service and points Tailscale Serve's `:7297` at its socket, for the Rex apps on other machines, which try `:443` (T3 Code's) and then `:7297`. On a Mac, `Rex.app` runs its own server, and Atelier neither manages it nor serves `:7297`.

| | Linux |
| -- | -- |
| Service | systemd user unit `rex.service` |
| Definition | `~/.config/systemd/user/rex.service` |
| Runs | `~/.local/share/mise/installs/http-rex/latest/rex server run --extra-listen tailnet-serve://<socket>` |
| Socket | `/run/user/<uid>/rex-serve.sock` (`%t`) |
| Logs | the user journal |

`mise upgrade` installs a new Rex, but the server keeps the old one until `atelier service restart rex`.

### Rex (`rex.*`)

Calls go through `rex api call --autostart=false` (never starting a Rex server, targeting only this machine's Rex), resolving `rex` from `~/.local/bin`, mise shims, then `PATH`. Rex stays the terminal UI: Atelier only reads and focuses.

```sh
atelier api call rex.status
atelier api call rex.sessions
atelier api call rex.focus '{"session":"session:01a2…","block":"block:01a2…"}'
```

### T3 Code (`t3.*`)

Atelier reads T3 Code's local server through `$T3CODE_HOME/userdata/server-runtime.json` (`~/.t3` unless `$T3CODE_HOME` is absolute), read-only, leaving T3's Tailscale Serve `:443` untouched.

Projects and threads come from T3's MCP endpoint, which needs a bearer token. Atelier reads one from `t3-token` next to its host_id (`~/.local/state/atelier/t3-token` on Linux, `~/Library/Application Support/Atelier/t3-token` on macOS) on every call. Issue one once per machine, with `--scope orchestration:read`: a token issued without `--scope` gets T3's broad default scopes, including operate and write. Even `orchestration:read` lets its holder read every thread's full transcript, so treat the file like a password, and pick a TTL of 30 to 90 days, issuing a new one when it expires. Write it privately and atomically, so a failed issue never leaves a broken or readable file behind:

```sh
(
  umask 077
  case $(uname) in
    Darwin) dir="$HOME/Library/Application Support/Atelier" ;;
    *)      dir="$HOME/.local/state/atelier" ;;
  esac
  mkdir -p "$dir"
  tmp=$(mktemp "$dir/t3-token.XXXXXX") &&
  if t3 auth session issue --scope orchestration:read --subject mcp-client --label atelier --ttl 90d --token-only > "$tmp"; then
    chmod 600 "$tmp" && mv "$tmp" "$dir/t3-token"
  else
    rm -f "$tmp"; echo "t3 auth session issue failed" >&2
  fi
)
```

Revoke it with `t3 auth session list` and `t3 auth session revoke`. Atelier refuses a token file others can read, a symlink, or anything but a regular file. It sends the token only when all of these hold: the runtime file's origin is a bare `http` or `https` origin on a literal loopback address (`127.0.0.0/8` or `[::1]`, never a name such as `localhost`); that origin has just answered with T3's environment descriptor; the runtime file's pid is alive and runs as the server's user; and, on Linux, every TCP socket listening on the origin's port belongs to that user (from `/proc/net/tcp` and `/proc/net/tcp6`). On macOS there's no listener check: another user's program listening on that port, while a process of the user's runs with the runtime file's pid, would get the token. It never goes through a proxy or follows a redirect.

```sh
atelier api call t3.status
atelier api call t3.threads '{"active_only":true}'
```

## Fleet

`atelier server run` follows the tailnet's other Atelier servers for `fleet.*` (`--fleet=false` turns it off). The fleet is this machine and those peers: `fleet.list`, `fleet.status`, the `fleet.peer.*` events and `Atelier.app`'s menu all show the same members, with this machine flagged `self`. No separate peer authentication is needed: peers authenticate each other via `tailscale_owner` admission. See `atelier api describe fleet.status` and `fleet.call` (or [surface.md](surface.md)) for polling, backoff, events, and forwarding rules.

```sh
atelier fleet list
atelier fleet status                 # this machine and every peer, with their versions
atelier fleet status ws1 --json
atelier fleet call ws1 host.status
atelier fleet call mini host.status  # this machine, if it's mini: as atelier api call would
```

`fleet list` and `fleet status` show this machine first, marked `(this machine)`, then each peer. Its snapshot is served from memory too, kept current from its own server's events, so a change to its services' versions is published as `fleet.peer.updated`, as a peer's is. `fleet status` adds a second table of each machine's versions: the Atelier core, its Atelier OS image, Rex and T3, each with its channel, and what its services need (`restart`, `repair` or `update`). It only gathers what each machine reports of itself, in `server.status`, `host.status` and `service.list` (see [Versions and drift](#versions-and-drift)). The goal is every machine on the same version of each, on the same channel, so a version or channel that differs from the one most online machines share, or from each other's when no one is shared by most, is marked `≠`. Only running versions are compared: a stopped Rex or T3 shows its installed version, which isn't marked. An offline machine shows its last versions, but neither `≠` nor what its services need, which may have changed since. Core versions compare as strings, without their `v`, so a Mac's and a Linux machine's builds of one release match only when both are stamped releases.

`Atelier.app` shows the fleet in its menu from the Mac's own server without polling; see [The fleet in the menu](../mac/README.md#the-fleet-in-the-menu).

## Providers (`provider.*`)

A local client, such as `Atelier.app`, registers its own namespace (`mac.*`) over `server.sock`'s `GET /ws`; run `atelier api describe provider.register` for schema and limits. Only registering is local-only; any of the tailnet owner's other machines can call a provided method (see [Transport & trust](architecture.md#transport--trust)).

On a Mac, `Atelier.app` is that provider: while it runs and is connected to the server, `mac` is in `atelier status --json`'s `capabilities`. [`mac/README.md`](../mac/README.md#the-mac-provider) has the methods, the notification permission, and the app's logs. To check it from a peer:

```sh
atelier -H <mac> api call mac.notify '{"title":"Test"}'
```

## Cross-host smoke check

This proves one machine reaches another's server over the tailnet. It needs:

- both machines set up, or with `atelier server install` done, and `atelier server status` showing `server.sock` answering and the server listening on the tailnet at the machine's addresses;
- no Tailscale Serve mapping of `:8443` on either (`tailscale serve status`); setup and `install` turn off the old one;
- both machines on the same tailnet, owned by the same tailnet user (the tailnet listener only admits the machine owner's other machines);
- MagicDNS on, for names: `atelier` expands a short name such as `ws1` to `ws1.<tailnet>.ts.net` with the local `tailscale status`. A name with dots, or a tailnet IP address, is used as is.

From one machine, with `<peer>` the other's tailnet name, such as `ws1`:

```sh
atelier -H <peer> whoami --json
```

It passes when it exits 0 and prints the peer's `host` and `host_id`, with `you.transport` `tailnet`, `you.admission` `tailscale_owner`, and `you.node` this machine's MagicDNS name:

```json
{"host":"ws1","host_id":"…","role":"workstation","capabilities":[…],"you":{"transport":"tailnet","admission":"tailscale_owner","login":"you@example.com","name":"You","node":"mac.example.ts.net"}}
```

When it fails, the exit code says where: 7 (`unavailable`) means the peer or its server can't be reached (check `atelier server status` there), or that the peer's Tailscale couldn't say who's calling; 6 (`timeout`) that the peer is off or asleep; and 5 (`refused`) that the caller isn't another machine of the peer's tailnet owner. Running it with this machine's own name is refused too: locally, use `server.sock`. From a Mac with `Atelier.app` running, `atelier -H <mac> api call mac.notify '{"title":"Test"}'` from a Linux peer checks `mac.*` the same way.
