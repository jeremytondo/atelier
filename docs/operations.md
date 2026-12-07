# Running the Atelier server

Every machine runs `atelier server` as a service for its user, and exposes its `serve.sock` to the tailnet through Tailscale Serve on `:8443`. See [the architecture](architecture.md#transport--trust) for why there are two sockets.

## Setting up a machine

`atelier setup` sets up a machine for its owner and wires the whole stack, so nothing is left to do by hand. It needs one thing from the owner, a GitHub login. On Atelier OS, the image's `atelier-setup` bootstrap installs mise, gh and the core, then runs it at first login (see [Setting up a new machine](../os/README.md#setting-up-a-new-machine)); on a Mac, `install.sh` does the same (see [Setting up a Mac](../README.md#setting-up-a-mac)).

### What Atelier and the dotfiles own

| | Owns |
| -- | -- |
| Atelier (`atelier setup`) | The machine's role; the GitHub login; whatever needs root or the machine's identity: SSH keys, the tailnet, Tailscale's operator, linger and the login shell; and the services and their Tailscale Serve ports. A service and its port share a socket, so both halves live in one place, `internal/service`, and never drift apart. |
| The owner's dotfiles, [jeremytondo/dotfiles](https://github.com/jeremytondo/dotfiles), a mise setup repository | The tools, configs and apps each role gets. They write no services and no Serve ports, and never need root. Their README has the [file-by-file split](https://github.com/jeremytondo/dotfiles#what-owns-what). |

### Roles

A machine's role says how its owner uses it. Each role is a [mise module](https://mise.jdx.dev/bootstrap/modules.html) of the dotfiles, `config.<role>.toml`, beside the shared `config.toml`.

| Role | Machines | The module installs | Setup wires |
| -- | -- | -- | -- |
| `desktop` | A Mac used at its screen; a Mac's default | `Atelier.app` and `Rex.app` with mise's `brew-cask:`, without Homebrew. The app's `atelier` is linked into `/opt/homebrew/bin` | Removes setup's own copy of the core; points `:8443` at the server `Atelier.app` runs |
| `workstation` | A headless machine: every Atelier OS machine, and a Mac set up with `--role workstation`, such as a Mac mini | The core (`github:jeremytondo/atelier`) and Rex (`http:rex`) with mise; T3 Code and its service | The Atelier service and `:8443`; Rex's service and `:7297` (see [Rex and T3 Code alongside Atelier](#rex-and-t3-code-alongside-atelier)) |

Setup writes the role as the top-level `env = ["<role>"]` of `~/.config/mise/miserc.local.toml`, which stays on the machine, before anything else changes it, so a run that stops partway still leaves the machine with its role. It keeps the rest of the file, other modules in that list among them, and stops, changing nothing, if it can't read the list. A machine keeps its role when setup runs again; `--role` changes it. What the old role set up stays until `mise bootstrap unapply <role>` removes it, except Rex's service: a Mac that becomes a desktop loses `dev.atelier.rex`, and `:7297` if it points at that service's socket. A Mac with `Atelier.app` can't become a workstation, since the app runs the server itself; setup refuses until the app is gone.

### What setup does

1. On a Mac, it installs Apple's Command Line Tools, for git. macOS asks first, in a dialog on the Mac's screen, and setup waits until the install finishes. If the dialog is closed, `xcode-select --install` opens it again.
2. It logs in to GitHub with a device code, or with the token `--token-stdin` reads. gh keeps the login, in the Keychain on a Mac, and git uses it over HTTPS.
3. It checks that mise is new enough for the role's module: 2026.12.4 on a desktop, 2026.10.21 on a workstation. An older one updates itself with `mise self-update`, since the bootstrap installed it in the home directory; if that fails, setup stops and says so.
4. It writes the role.
5. On Linux, it adds the GitHub account's SSH keys when `~/.ssh/authorized_keys` has none, joins the tailnet on bare metal (`tailscale up --qr --operator=<user>`), makes the owner Tailscale's operator once the machine is on the tailnet, turns on linger, so the user's services run without a login session, and sets zsh as the login shell. A Mac is where SSH sessions start, not where they arrive; its Tailscale app joins the tailnet and lets its user change Serve, with no operator; and its LaunchAgents and zsh need nothing.
6. It adopts the dotfiles with `mise bootstrap --adopt jeremytondo/dotfiles --take-remote-all`, which installs the shared tools and configs and the role's module, or runs `mise bootstrap` once they're adopted. `--dotfiles OWNER/REPO` adopts another repository, for testing.
7. It wires what they installed. On a desktop, it removes the bootstrap copy of the core that ran setup, once `/opt/homebrew/bin/atelier` is `Atelier.app`'s (until then it stops and says why), so the app's is the only `atelier` and always the same build as the app and its server; points `:8443` at the app's server, as [`atelier server install` does beside the app](#on-a-mac-with-atelierapp); and removes a workstation's Rex service. Open Atelier once, so it starts the server at every login. On a workstation, it runs the core from mise's `latest` link as the Atelier service, so it follows `mise upgrade`, with `:8443`, and Rex's server as its service, with `:7297`; a machine without Rex leaves that for a later run.
8. It checks the services, as `atelier doctor` does, giving a server it just started up to 3 seconds to answer, and shows what it found.
9. It records that setup is done, in `~/.local/state/atelier/setup-done`, and starts a zsh login shell.

Every step is skipped when its result is already there, so a run that failed or was interrupted can simply run again, and running setup on a machine that's set up puts back anything that drifted. It rewrites a service's definition, and restarts its server, only when the definition changed, since a restart cuts short what Atelier or Rex's sessions are doing; otherwise it only makes sure the service is enabled and running. After `mise upgrade`, `atelier service restart atelier` or `rex` starts the new build. Setup runs mise in the home directory, so a project's `mise.toml` never gets in the way.

Setup points Serve's ports as root on Linux, since some versions of `tailscaled` let only root point Serve at a socket, and as the user on a Mac. It never takes a port that points somewhere else: it stops and says how to free it. Off the tailnet, as a VM may be, it leaves Tailscale for a later run.

## Installing the service

```sh
atelier server install
```

On a workstation, `atelier setup` does this, and everything in [Prerequisites](#prerequisites), restarting the server only when its definition changed; see [Setting up a machine](#setting-up-a-machine). Run `install` by hand on a machine setup didn't set up, or to restart the server with its definition rewritten: `install` always restarts it.

`install` writes the service definition, starts the server now and at every login, and then points Tailscale Serve at `serve.sock`:

| | Linux | macOS |
| -- | -- | -- |
| Service | systemd user unit `atelier.service` | launchd LaunchAgent `dev.atelier.server` |
| Definition | `$XDG_CONFIG_HOME/systemd/user/atelier.service` (`~/.config/systemd/user/` by default) | `~/Library/LaunchAgents/dev.atelier.server.plist` |
| Logs | the user journal | `~/Library/Logs/Atelier/server.log` |
| Restarts | `Restart=on-failure` | `KeepAlive` unless it exits cleanly |

The service runs the `atelier` binary that ran `install` (the one on `PATH`, such as mise's `latest` link, when that's the same binary), with the socket paths spelled out, so the server always listens where Tailscale Serve points. On macOS it gets a fixed `PATH` (`~/.local/bin`, mise's shims, `/opt/homebrew/bin`, `/usr/local/bin` and the system's), since launchd's own is too bare, and fixed so that installing again from another shell changes nothing. Run `install` again after moving the binary or changing `ATELIER_SOCKET`; it replaces only a definition it wrote itself.

Tailscale Serve then proxies `https://<machine>.<tailnet>.ts.net:8443` to `serve.sock`, which is the same as running:

```sh
tailscale serve --bg --yes --https=8443 unix:<serve.sock>
```

It never touches `:443` (T3 Code) or `:7297` (Rex). `--no-serve` skips this step, for a machine that stays off the tailnet, such as a VM.

### On a Mac with Atelier.app

A desktop Mac doesn't need `install` to run the server: `Atelier.app` runs it from inside itself, so the app, `atelier-mac` and the running server are always one build. The released app carries a LaunchAgent, `Contents/Library/LaunchAgents/dev.atelier.server.plist`, whose `BundleProgram` is the app's own `Contents/Helpers/atelier`, and asks `SMAppService` for it whenever it opens. macOS then starts the server at every login and lists it under Atelier in Login Items, and an agent switched off there stays off. The agent runs `atelier server run --log` with the default socket paths and a fixed `PATH` (`/opt/homebrew/bin`, `/usr/local/bin` and the system's); the server also finds `tailscale` inside `/Applications/Tailscale.app`.

When the app opens and launchd hasn't loaded the agent, as after Homebrew took it out of launchd for an upgrade, the app unregisters and registers it again, which has launchd load it from the app as it is now. It does the same, once a run, when the server it connects to isn't the build it carries, as after mise replaced the app with both running. `atelier-mac restart` returns before that has finished, so give it a few seconds before `atelier-mac doctor`.

`install` knows the app runs the server when `/Applications/Atelier.app` carries the agent. It then writes no plist and starts nothing; it only points Serve's `:8443` at `serve.sock`, with the same checks and permission errors as above, since that may need Tailscale's permission, which the app doesn't ask for. `status`, `start` and `stop` act on the app's agent, by its label: `start` is `launchctl kickstart`, and `stop` sends `SIGTERM`, after which launchd leaves the server stopped until `start` or the next login.

The app's agent and the one `install` writes have the same label, `dev.atelier.server`, so launchd never runs both. A plist an earlier `install` wrote would hold the label, so the app registers nothing while it's there, `atelier-mac doctor` reports it, and `install` removes it, stopping its server only when launchd loaded that one. Then run `atelier-mac restart`, so the app loads its own. `uninstall` likewise never stops the app's agent. Homebrew's `uninstall launchctl:` deletes that plist too.

### Prerequisites

- **Tailscale permission.** Changing Serve's config needs root, or the user being Tailscale's operator, and some `tailscaled` versions may only let root point Serve at a `unix:` socket even then. On Linux, `atelier setup` makes the owner the operator, naming the user rather than `$USER`, and points Serve at its sockets as root, so a machine it set up needs neither step below. If `install` exits 5 (`refused`), its error offers both ways out, with the real `serve.sock` path filled in:

  1. Make this user the operator once, then run `install` again:

     ```sh
     sudo tailscale set --operator=$USER
     ```

  2. Or set the mapping as root yourself. The service is already installed and running by then, so this is all that's left:

     ```sh
     sudo tailscale serve --bg --yes --https=8443 unix:<serve.sock>
     ```

  Installing with `--no-serve` and running that `sudo` command by hand is supported too; `atelier server status` shows the mapping either way.

- **Linger, on a headless Linux host.** systemd stops a user's services when their last session ends, unless linger is on. `install` doesn't turn it on; on a machine nobody logs in to, run once:

  ```sh
  sudo loginctl enable-linger $USER
  ```

  `atelier setup` already does this on Linux.

## Managing it

| Command | Does |
| -- | -- |
| `atelier server status [--json]` | The service's state, whether `server.sock` and `serve.sock` answer `server.ping`, and what Serve's `:8443` points at. `serve.sock` refuses local callers, which counts as answering. On a Mac with Atelier.app the service is the app's agent (`app_runs_server`). |
| `atelier server start` / `stop` | Starts or stops the installed service. A stopped service starts again at the next login. On a Mac with Atelier.app they start and stop the server the app's agent runs. |
| `atelier server logs [-n LINES] [-f]` | `journalctl --user -u atelier.service` on Linux; tails `server.log` on macOS, which the app's agent writes too. |
| `atelier server uninstall [--no-serve]` | Turns off Serve's `:8443` if it points at this server's `serve.sock`, stops and disables the service, and removes the definition it installed. Logs are kept. `--no-serve` leaves Tailscale alone. When Tailscale isn't running or logged in, `:8443` isn't served, so uninstall notes that and carries on; check `tailscale serve status` once it's back. If Tailscale refuses, turn the mapping off as root: `sudo tailscale serve --https=8443 off`. On a Mac with Atelier.app it never touches the app's agent. |
| `atelier doctor [--json]` | Checks the machine as a whole, and changes nothing: that the first `atelier` on `PATH` is the role's (`Atelier.app`'s on a desktop, mise's on a workstation) and the only copy; the service, both sockets and `:8443`; Rex, on a workstation with its service and `:7297`; T3 Code on a workstation; and on Linux, Tailscale's operator. Off the tailnet, Tailscale's checks don't apply. Exits 1 when something needs fixing; `atelier setup` fixes most of it. See [Rex and T3 Code alongside Atelier](#rex-and-t3-code-alongside-atelier). |
| `atelier server run [--log]` | Runs the server in the foreground, as the service does. `--log` appends everything it writes, a crash included, to `~/Library/Logs/Atelier/server.log`, or says why it can't and keeps to stderr. |

These commands manage the machine they run on, so `-H` doesn't apply. `start`, `stop` and `logs` don't need the socket paths, so they work even without `$XDG_RUNTIME_DIR`. Errors follow the CLI's exit codes: `refused` (5) for a Tailscale permission problem or a definition atelier didn't write, `not_found` (3) when the service isn't installed, and `unavailable` (7) when systemd, launchd or Tailscale can't be reached.

## OS updates over the API

On Atelier OS, the server serves `os.*` (`os.status`, `os.update`, `os.switch`, `os.rollback`, `os.reboot`), the API's `atelier os`; the `os` capability is absent on macOS and on machines without the Atelier OS image and `bootc`. Changes run as ops: `os.update`, `os.switch` and `os.rollback` reboot only when called with `"reboot": true`, and `os.reboot` always reboots.

bootc needs root. The server can't answer a password prompt, so it runs `sudo -n`, and where sudo would ask for a password, `os.*` fails with `refused` (5). Let the server's user run exactly the commands `os.*` runs, and nothing else, without a password, once, with `sudo visudo -f /etc/sudoers.d/atelier-os`, as one line:

```
<user> ALL=(root) NOPASSWD: /usr/bin/bootc status --json, /usr/bin/bootc upgrade --download-only, /usr/bin/bootc upgrade --from-downloaded, /usr/bin/bootc upgrade --from-downloaded --apply, /usr/bin/bootc rollback, /usr/bin/bootc rollback --apply, /usr/bin/systemctl reboot, /usr/bin/bootc ^switch --download-only ghcr\.io/jeremytondo/atelier-os:(stable|dev|v[0-9]+\.[0-9]+\.[0-9]+)$
```

The last rule is a regular expression, which needs sudo 1.9.10 or later, for the channels `os.switch` takes. Or run the server as root. `atelier os` itself still asks for sudo's password as usual.

That rule trusts every caller the server admits to change and reboot the machine: local processes running as the server's user on `server.sock`, and, over Tailscale Serve, the tailnet user who owns the machine, from any of their other machines. Every node that owner owns is trusted to call mutating methods, `os.reboot` included, through `serve.sock`. Don't run the service on a machine other people log in to.

Once an `os.*` op has started running bootc it can't be canceled: `op.cancel` fails with `refused` (5), since stopping bootc midway could leave the system broken, and sudo runs it as root, out of the server's reach. A server that shuts down meanwhile doesn't wait for it; bootc carries on and finishes on its own.

## Tools, services, Rex and T3 Code over the API

The server serves `mise.*`, `service.*`, `rex.*` and `t3.*`. Each method's params, results, errors and examples are in the live catalog: run `atelier api describe <method>`, such as `atelier api describe service.restart`. This section covers only what an operator sets up, and how the server runs them.

**State is read on demand.** Of all the topics, only `op.*` (`op.event`, `op.log`), `fleet.*` and `provider.*` events are published today. mise's, the services', Rex's and T3 Code's state isn't pushed: read it when you need it, with the method itself, `-H <peer>`, or `fleet.call`. The fleet follows its peers' `mise.*`, `service.*`, `rex.*` and `t3.*` topics too, so events added there later reach it without a change.

### mise (`mise.*`)

The `mise` capability is live while the server finds mise in `~/.local/bin`, where its installer puts it, or else on the server's `PATH` (a systemd user service's `PATH` usually lacks `~/.local/bin`). It looks again every 30 seconds, and at once after a call finds mise gone. mise runs with no input, `--cd` the user's home directory (omitted without an absolute one, when only `PATH` is searched), so it reads the global config, and `mise.upgrade` adds `--yes`. `mise.status` reads within 15 seconds, and identical calls meanwhile share one read. `mise.upgrade` runs as an op, one at a time, and only for tools that are outdated, so it never installs a tool no config requests. A mise failure is `unavailable` (7), with mise's message.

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
| `rex` | `rex.service`, which `atelier setup` installs on a workstation | `dev.atelier.rex`, which `atelier setup` installs on a headless Mac; a desktop Mac's `Rex.app` runs its own server, which isn't managed | The journal on Linux; `~/Library/Logs/Atelier/rex.log` on macOS. |
| `t3` | `t3code.service` | `com.t3tools.t3code.service` | `$T3CODE_HOME/userdata/logs/boot-service.log` (`~/.t3` unless `$T3CODE_HOME` is absolute); on Linux, the journal until that file exists. |

The methods need the `systemd` capability on Linux (systemd's user manager answers) or `launchd` on macOS (`launchctl` reads the user's `gui` domain), checked every 30 seconds. `systemctl` and `journalctl` run from `/usr/bin` or `/bin`, `launchctl` from `/bin` and `tail` from `/usr/bin` or `/bin`, never from `PATH`. `service.list` reads within 15 seconds.

A restart, once asked, can't be canceled, and the server's shutdown doesn't cut it short. Restarting `atelier` restarts the server itself, so it's refused (`refused`, 5) unless the atelier service's main pid is this server's, and fails with `unavailable` (7), naming them, while other ops run, unless called with `"force": true`; `service.logs` ops don't count. A second later, unless `op.cancel` stops it first, the server asks its service manager to restart it (`systemctl --user --no-block` on Linux) and goes away: reconnect, and check that `server.status`'s `instance_id` changed. At most 2 `service.logs` follows of a service run at once; each ends on `op.cancel`, after an hour, or at shutdown.

```sh
atelier service list
atelier service restart rex          # waits for the op, up to 2m
atelier service logs t3 -n 50 -f     # cancels the op when interrupted
```

### Rex and T3 Code alongside Atelier

Rex and T3 Code are released on their own schedules: Rex comes from mise (`http:rex` on a workstation) or `Rex.app` (on a desktop Mac), and T3 Code updates itself. The Atelier server never depends on either. Their capabilities are live only while they answer, and a Rex or T3 Code that's missing, stopped, or answers in a way Atelier doesn't read only takes `rex.*` or `t3.*` away. `atelier doctor` reports which, and so does `atelier setup` at its end: on a workstation, where both are expected, a missing or stopped one is a problem; on a desktop it's only noted; an incompatible one is a problem everywhere.

On a workstation, `atelier setup` runs Rex's server as a service and points Tailscale Serve's `:7297` at its socket, for the Rex apps on other machines, which try `:443` (T3 Code's) and then `:7297`:

| | Linux | Headless Mac |
| -- | -- | -- |
| Service | systemd user unit `rex.service` | LaunchAgent `dev.atelier.rex`; Rex sets up no launchd service of its own |
| Definition | `~/.config/systemd/user/rex.service` | `~/Library/LaunchAgents/dev.atelier.rex.plist` |
| Runs | `~/.local/share/mise/installs/http-rex/latest/rex server run --extra-listen tailnet-serve://<socket>` | the same |
| Socket | `/run/user/<uid>/rex-serve.sock` (`%t`) | `~/.local/state/atelier/rex-serve.sock` |
| Logs | the user journal | `~/Library/Logs/Atelier/rex.log` |

`mise upgrade` installs a new Rex, but the server keeps the old one until `atelier service restart rex`.

### Rex (`rex.*`)

Everything goes through `rex api call`, with `--autostart=false` (Atelier never starts a Rex server) and without `REX_SERVER` (only this machine's Rex), in the user's home directory. rex is found in `~/.local/bin`, then mise's shims (`~/.local/share/mise/shims`), and only then on the server's `PATH`, so an earlier `PATH` directory can't shadow the installed one. The `rex` capability is live while a Rex server answers `server.version`, checked every 15 seconds and at once after a call finds Rex gone; without Rex installed or running it's simply absent, and nothing is logged. Reads finish within 15 seconds. Rex stays the terminal UI: Atelier only reads it, and focuses.

```sh
atelier api call rex.status
atelier api call rex.sessions
atelier api call rex.focus '{"session":"session:01a2…","block":"block:01a2…"}'
```

### T3 Code (`t3.*`)

The server reads T3 Code's own server on this machine, through its read-only interfaces only: it never starts, messages, settles or archives anything, and never mints tokens. It finds the server through `$T3CODE_HOME/userdata/server-runtime.json` (`~/.t3` unless `$T3CODE_HOME` is absolute). The `t3` capability is live while that server answers its unauthenticated environment descriptor, checked every 15 seconds and at once after a call finds T3 gone. Reads finish within 15 seconds. Other devices reach T3 Code itself through Tailscale Serve on `:443`, which Atelier leaves alone.

Projects and threads come from T3's MCP endpoint, which needs a bearer token. Atelier reads one from `t3-token` next to its host_id (`~/.local/state/atelier/t3-token` on Linux, `~/Library/Application Support/Atelier/t3-token` on macOS) on every call. Issue one once per machine, with `--scope orchestration:read`: a token issued without `--scope` gets T3's broad default scopes, including operate and write. Even `orchestration:read` lets its holder read every thread's full transcript, so treat the file like a password, and pick a TTL of 30 to 90 days, issuing a new one when it expires. Write it privately and atomically, so a failed issue never leaves a broken or readable file behind:

```sh
(
  umask 077
  dir=~/.local/state/atelier   # ~/Library/Application\ Support/Atelier on macOS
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

`atelier server run` follows the tailnet's other Atelier servers for `fleet.*` (`--fleet=false` turns it off). Every 30 seconds it reads `tailscale status --json` and follows the online Linux and macOS peers owned by the same tailnet user as this machine, leaving out tagged machines and machines shared in from other tailnets. It keeps one `/ws` connection to each peer's `serve.sock`, at `https://<peer>.<tailnet>.ts.net:8443`: it hydrates the peer's snapshot with `server.status` and `host.status`, follows its `host.*`, `op.event`, `os.*`, `mise.*`, `service.*`, `rex.*` and `t3.*` events (not its ops' `op.log` lines), and checks it with `server.status` every 30 seconds, publishing a change to its capabilities or `api_revision` as `fleet.peer.updated`. A lost peer is marked `unreachable`, with `last_error`, and retried with exponential backoff up to a minute apart; a peer that comes back with a new `instance_id` is announced as `fleet.peer.restarted`. Peers' `fleet.*` events are never followed, so servers that follow each other can't echo them.

There's no separate peer authentication: Tailscale Serve on the peer stamps each request with this machine's owner login, which is the peer's owner too, so the peer's `tailscale_owner` admission lets it in. `fleet` is live once `tailscale status` has answered, and the server then publishes `fleet.ready`, once, so a client that found `fleet.*` unavailable knows to ask again; on a machine without Tailscale, `fleet.*` fails with `not_supported` (4).

`fleet.call` forwards any method to a peer, but only for local callers on `server.sock`: over `serve.sock` it's `refused` (5), so a peer can't relay calls through this server to the rest of the fleet, and it never forwards `fleet.call` itself.

```sh
atelier fleet list
atelier fleet status ws1 --json
atelier fleet call ws1 host.status
```

`Atelier.app` shows the fleet in its menu from the Mac's own server: on each connection to `server.sock` it subscribes to `fleet.*` before it reads `fleet.status`, then follows the events, with no polling; see [The fleet in the menu](../mac/README.md#the-fleet-in-the-menu).

## Providers (`provider.*`)

A local client, such as `Atelier.app`, can offer its own namespace of methods (`mac.*`) by calling `provider.register` over `server.sock`'s `GET /ws`; `atelier api describe provider.register` has the registration's shape, its limits and its errors. Registering is local-only: over `serve.sock` it's `refused` (5), and over `POST /rpc` it's `not_supported` (4). While the provider is connected, its methods are in `help.all`, `/api/help` and `/llms.txt`, gated by a capability named after the namespace, which `server.status` lists; when it unregisters or disconnects they go. The server publishes `provider.registered` and `provider.unregistered` events, and logs both.

**Trust boundary.** Only registering is local; any device the tailnet owner admits can call a provided method. See [the trust model](architecture.md#wire-examples).

On a Mac, `Atelier.app` is that provider: while it runs and is connected to the server, `mac` is in `atelier status --json`'s `capabilities`. [`mac/README.md`](../mac/README.md#the-mac-provider) has the methods, the notification permission, and the app's logs. To check it from a peer:

```sh
atelier -H <mac> api call mac.notify '{"title":"Test"}'
```

## Cross-host smoke check

This proves one machine reaches another's server through Tailscale Serve. It needs:

- both machines with `atelier server install` done, and `atelier server status` showing `serve.sock` answering and Tailscale serving `:8443` to it;
- both machines on the same tailnet, owned by the same tailnet user (`serve.sock` only admits the machine's owner);
- MagicDNS on: Tailscale Serve's certificate only covers the peer's MagicDNS name, so `atelier` expands a short name such as `ws1` to `ws1.<tailnet>.ts.net` with the local `tailscale status`. A name with dots is used as is, and a tailnet IP address is mapped to its machine's name.

From one machine, with `<peer>` the other's tailnet name, such as `ws1`:

```sh
atelier -H <peer> whoami --json
```

It passes when it exits 0 and prints the peer's `host` and `host_id`, with `you.transport` `tailscale_serve` and `you.admission` `tailscale_owner`:

```json
{"host":"ws1","host_id":"…","role":"workstation","capabilities":[…],"you":{"transport":"tailscale_serve","admission":"tailscale_owner","login":"you@example.com"}}
```

When it fails, the exit code says where: 7 (`unavailable`) means the peer or its server can't be reached (check `atelier server status` there), 6 (`timeout`) that the peer is off or asleep, and 5 (`refused`) that the caller isn't the peer's tailnet owner.
