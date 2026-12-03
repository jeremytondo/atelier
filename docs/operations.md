# Running the Atelier server

Every machine runs `atelier server` as a service for its user, and exposes its `serve.sock` to the tailnet through Tailscale Serve on `:8443`. See [the architecture](architecture.md#transport--trust) for why there are two sockets.

## Installing the service

```sh
atelier server install
```

`install` writes the service definition, starts the server now and at every login, and then points Tailscale Serve at `serve.sock`:

| | Linux | macOS |
| -- | -- | -- |
| Service | systemd user unit `atelier.service` | launchd LaunchAgent `dev.atelier.server` |
| Definition | `$XDG_CONFIG_HOME/systemd/user/atelier.service` (`~/.config/systemd/user/` by default) | `~/Library/LaunchAgents/dev.atelier.server.plist` |
| Logs | the user journal | `~/Library/Logs/Atelier/server.log` |
| Restarts | `Restart=on-failure` | `KeepAlive` unless it exits cleanly |

The service runs the `atelier` binary that ran `install` (the one on `PATH`, such as mise's `latest` link, when that's the same binary), with the socket paths spelled out, so the server always listens where Tailscale Serve points. On macOS it also gets the installing shell's `PATH`, since launchd's own can't find `tailscale`. Run `install` again after moving the binary or changing `ATELIER_SOCKET`; it replaces only a definition it wrote itself.

Tailscale Serve then proxies `https://<machine>.<tailnet>.ts.net:8443` to `serve.sock`, which is the same as running:

```sh
tailscale serve --bg --yes --https=8443 unix:<serve.sock>
```

It never touches `:443` (T3 Code) or `:7297` (Rex). `--no-serve` skips this step, for a machine that stays off the tailnet, such as a VM.

### Prerequisites

- **Tailscale permission.** Changing Serve's config needs root, or the user being Tailscale's operator, and some `tailscaled` versions may only let root point Serve at a `unix:` socket even then. If `install` exits 5 (`refused`), its error offers both ways out, with the real `serve.sock` path filled in:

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

  `atelier setup` already does this on Atelier for Linux.

## Managing it

| Command | Does |
| -- | -- |
| `atelier server status [--json]` | The service's state, whether `server.sock` and `serve.sock` answer `server.ping`, and what Serve's `:8443` points at. `serve.sock` refuses local callers, which counts as answering. |
| `atelier server start` / `stop` | Starts or stops the installed service. A stopped service starts again at the next login. |
| `atelier server logs [-n LINES] [-f]` | `journalctl --user -u atelier.service` on Linux; tails `server.log` on macOS. |
| `atelier server uninstall [--no-serve]` | Turns off Serve's `:8443` if it points at this server's `serve.sock`, stops and disables the service, and removes the definition it installed. Logs are kept. `--no-serve` leaves Tailscale alone. When Tailscale isn't running or logged in, `:8443` isn't served, so uninstall notes that and carries on; check `tailscale serve status` once it's back. If Tailscale refuses, turn the mapping off as root: `sudo tailscale serve --https=8443 off`. |
| `atelier server run` | Runs the server in the foreground, as the service does. |

These commands manage the machine they run on, so `-H` doesn't apply. `start`, `stop` and `logs` don't need the socket paths, so they work even without `$XDG_RUNTIME_DIR`. Errors follow the CLI's exit codes: `refused` (5) for a Tailscale permission problem or a definition atelier didn't write, `not_found` (3) when the service isn't installed, and `unavailable` (7) when systemd, launchd or Tailscale can't be reached.

## OS updates over the API

On Atelier for Linux, the server serves `os.*` (`os.status`, `os.update`, `os.switch`, `os.rollback`, `os.reboot`), the API's `atelier os`; the `os` capability is absent on macOS and on machines without the Atelier for Linux image and `bootc`. Changes run as ops: `os.update`, `os.switch` and `os.rollback` reboot only when called with `"reboot": true`, and `os.reboot` always reboots.

bootc needs root. The server can't answer a password prompt, so it runs `sudo -n`, and where sudo would ask for a password, `os.*` fails with `refused` (5). Let the server's user run exactly the commands `os.*` runs, and nothing else, without a password, once, with `sudo visudo -f /etc/sudoers.d/atelier-os`, as one line:

```
<user> ALL=(root) NOPASSWD: /usr/bin/bootc status --json, /usr/bin/bootc upgrade --download-only, /usr/bin/bootc upgrade --from-downloaded, /usr/bin/bootc upgrade --from-downloaded --apply, /usr/bin/bootc rollback, /usr/bin/bootc rollback --apply, /usr/bin/systemctl reboot, /usr/bin/bootc ^switch --download-only ghcr\.io/jeremytondo/atelier-linux:(stable|dev|v[0-9]+\.[0-9]+\.[0-9]+)$
```

The last rule is a regular expression, which needs sudo 1.9.10 or later, for the channels `os.switch` takes. Or run the server as root. `atelier os` itself still asks for sudo's password as usual.

That rule trusts every caller the server admits to change and reboot the machine: local processes running as the server's user on `server.sock`, and, over Tailscale Serve, the tailnet user who owns the machine, from any of their other machines. Every node that owner owns is trusted to call mutating methods, `os.reboot` included, through `serve.sock`. Don't run the service on a machine other people log in to.

Once an `os.*` op has started running bootc it can't be canceled: `op.cancel` fails with `refused` (5), since stopping bootc midway could leave the system broken, and sudo runs it as root, out of the server's reach. A server that shuts down meanwhile doesn't wait for it; bootc carries on and finishes on its own.

## Tools over the API

The server serves `mise.*`: `mise.status` lists the outdated tools, from `mise outdated --json`, and `mise.upgrade` runs `mise upgrade` as an op, streaming mise's output as `op.log` lines and ending on `op.event` with what it upgraded and what's still outdated. Both take optional `tools` (such as `["node", "go@1.27"]`) and `bump` (look past the configured range, and have the upgrade update the config). One upgrade runs at a time; another meanwhile fails with `unavailable` (7). `op.cancel` stops a running `mise upgrade`, which may leave a tool half-installed until the next upgrade.

The `mise` capability is live while the server finds mise, in `~/.local/bin`, where its installer puts it, or else on the server's `PATH`; it looks again every 30 seconds, so a mise installed while the server runs is soon picked up. Without it, `mise.*` fails with `not_supported` (4). A systemd user service's `PATH` usually lacks `~/.local/bin`, which is why that's checked first; a mise installed anywhere else needs to be on the service's `PATH`. mise always runs with no input and `--cd` set to the server's user's home directory (omitted when `HOME` is unset or relative, in which case only the server's `PATH` is searched), so it reads the global config whatever directory the server started in; `mise.upgrade` adds `--yes`, so it never waits on a prompt.

```sh
atelier api call mise.status
atelier api call mise.upgrade '{"tools":["node"]}'
atelier op wait <op_id> --for 15m
```

## Services over the API

The server serves `service.*` for the user services Atelier manages: `service.list` reads their state, `service.restart` restarts one as an op, and `service.logs` streams one's log as an op's `op.log` lines. Only these can be named; any other name fails with `not_found` (3) and runs nothing:

| Name | Linux (systemd user unit) | macOS (launchd label, `gui/<uid>`) | Log |
| -- | -- | -- | -- |
| `atelier` | `atelier.service` | `dev.atelier.server` | The journal on Linux; `~/Library/Logs/Atelier/server.log` on macOS. |
| `rex` | `rex.service` | none: unsupported | The journal. |
| `t3` | `t3code.service` | `com.t3tools.t3code.service` | `$T3CODE_HOME/userdata/logs/boot-service.log` (`~/.t3` unless `$T3CODE_HOME` is absolute); on Linux, the journal until that file exists. |

rex installs no LaunchAgent, so on macOS `service.list` shows it as `unsupported`, and `service.restart` and `service.logs` fail with `not_supported` (4) for it. The methods need the `systemd` capability on Linux, live while systemd's user manager answers, or the `launchd` capability on macOS, live while `launchctl` can read the user's `gui` domain; the server checks again every 30 seconds. Without it, `service.*` fails with `not_supported` (4).

`service.restart` runs `systemctl --user restart <unit>` or `launchctl kickstart -k gui/<uid>/<label>` (bootstrapping a LaunchAgent whose plist is there but launchd hasn't loaded), and ends with the service's state. It never starts a service that isn't installed: that fails with `not_found` (3). One restart of a service runs at a time; another meanwhile fails with `unavailable` (7), naming the running op. Once asked, the restart can't be canceled.

Restarting `atelier` restarts the server itself. The op is returned at once; a second later, unless `op.cancel` stops it first, the server asks its service manager to restart it (`systemctl --user --no-block restart atelier.service` on Linux, so systemctl doesn't wait on the server it's stopping) and the service manager replaces it with a new one. Its ops and connections go with it, so reconnect, and check that `server.status`'s `instance_id` changed. If the server is still running 30 seconds after asking, it doesn't run as the service (such as a server started by hand), and the op fails.

`service.logs` takes `lines` (0 to 2000; 200 by default) and `follow`. Without `follow`, it ends once the lines are read. With it, it keeps streaming new lines until `op.cancel`, which ends it as canceled, or for an hour, when it ends on its own as succeeded; the server's shutdown also ends it.

```sh
atelier service list
atelier service restart rex          # waits for the op, up to 2m
atelier service logs t3 -n 50 -f     # cancels the op when interrupted
```

## Rex over the API

The server serves `rex.*` from Rex's own control API, `rex api call` (always with `--autostart=false`, so Atelier never starts a Rex server, and without `REX_SERVER`, so it only reads this machine's Rex; rex runs in the user's home directory, so mise's shims read the global config). Rex stays the terminal UI: Atelier only reads it, and focuses.

- `rex.sessions` (read-only) lists each session's windows and the blocks in them (not detached ones): ids, labels, the active window, each window's focused block, whether a block floats or runs on another machine, and for terminals the title, the working directory (OSC 7, a `file://` URL turned into a path) and `agent`. `agent` sums up the OSC 7501 records the terminal's programs reported (`program_status`): the most pressing one, `blocked` (waiting for the user, with `kind` `permission`, `question` or `auth`) first, then `error`, `working`, `done` and `idle`, the newest among equals; with several records, all are under `records`. Rex's `effective_app` becomes `app`, `msg` becomes `message`, and a state Rex doesn't define reads as `idle`. It reads `session.list`, `session.view` for each session and three block methods per terminal, a few at a time, within 15 seconds; a session or block closed meanwhile is left out or listed without its details, but any other failure fails the call.
- `rex.status` (read-only) gives the server's version, `api_revision`, platform, pid and start time, counts of sessions, windows and blocks, and terminals by agent state. It reads as `rex.sessions` does, without titles and cwds.
- `rex.focus` (mutating) takes `session` and exactly one of `window` or `block`, as IDs from `rex.sessions` (`session:<uuid>` and so on; labels, positions and directions are refused with `bad_request` naming the field), and calls Rex's `session.focus_window` or `session.focus_block`. An ID Rex doesn't know fails with `not_found` (3).

The `rex` capability is live while a Rex server answers `server.version`; the server checks again every 15 seconds, and at once after a call finds Rex gone. Without Rex installed or running, the capability is simply absent, `rex.*` fails with `not_supported` (4), and nothing is logged. rex is found on the server's `PATH`, or else in `~/.local/bin` or mise's shims (`~/.local/share/mise/shims`), which a service's `PATH` usually lacks. A call that finds Rex gone since the last check fails with `unavailable` (7), and one Rex doesn't answer in time with `timeout` (6). Following Rex's events (`rex events`) as `rex.*` events isn't done yet.

```sh
atelier api call rex.status
atelier api call rex.sessions
atelier api call rex.focus '{"session":"session:01a2…","block":"block:01a2…"}'
```

## T3 Code over the API

The server serves `t3.*` from T3 Code's own server on this machine, through its read-only interfaces only: it never starts, messages, settles or archives anything, and never mints tokens. T3 Code stays the UI for agents and worktrees: Atelier only reads it.

- `t3.status` (read-only) gives the server's version, environment ID and label, platform, URL, pid, start time and whether it runs as T3's background service (`t3code.service`), from `$T3CODE_HOME/userdata/server-runtime.json` (`~/.t3` unless `$T3CODE_HOME` is absolute) and T3's unauthenticated environment descriptor, `GET /.well-known/t3/environment`. With a token (below) it also counts projects and threads (`total`, and `active`: preparing, queued, starting, running or waiting); without a usable one it still answers, with `listing` `no_token`, `token_unsafe` or `token_refused` and `listing_error` saying how to fix it.
- `t3.projects` (read-only) lists projects, leaving out deleted ones: ID, name, path (the workspace root), `archived`, and how many threads each has and how many are active.
- `t3.threads` (read-only) lists threads newest first: ID, title, project ID and name, status, `active`, `settled`, `snoozed`, parent and `subagent`, provider and model, open pull requests, and `link`, a `t3-thread://` URL that opens it in T3 Code. Never messages. `project` (an ID or a workspace path from `t3.projects`; one T3 doesn't have fails with `not_found` (3)) and `active_only` filter it on T3's side; `limit` is 1 to 500, 100 by default, and `truncated` says more matched.

Projects and threads come from T3's MCP endpoint (`POST /mcp`, its `t3_project_list` and `t3_thread_list` tools), which needs a bearer token. Atelier reads one from `t3-token` next to its host_id (`~/.local/state/atelier/t3-token` on Linux, `~/Library/Application Support/Atelier/t3-token` on macOS), for every call, so one saved while the server runs is used. Issue a read-only one (scope `orchestration:read` only) once per machine, and keep the file private; Atelier refuses a token file others can read, a symlink, or anything but a regular file. `orchestration:read` is T3's narrowest read scope, but it still lets the token's holder read every thread's full transcript, so treat the file like a password, and prefer a short TTL such as 90 days, issuing a new one when it expires. Write it privately and atomically, so a failed issue never leaves a broken or readable file behind:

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

Revoke it with `t3 auth session list` and `t3 auth session revoke`. Without a token, `t3.projects` and `t3.threads` fail with `refused` (5), saying how to issue one. Atelier sends the token only to the origin T3's runtime file names, and only when that is a bare `http` or `https` origin on a loopback host (T3 publishes `http://127.0.0.1:<port>`) that has just answered with T3's environment descriptor, so a stale runtime file and another program on that port never get it. It never goes through a proxy or follows a redirect, so the token goes nowhere else.

The `t3` capability is live while T3's server answers its environment descriptor; the server checks again every 15 seconds, and at once after a call finds T3 gone. Without T3 installed or running, the capability is simply absent, `t3.*` fails with `not_supported` (4), and nothing is logged. A call that finds T3 gone since the last check fails with `unavailable` (7), as does one a T3 tool fails; one T3 doesn't answer within 15 seconds fails with `timeout` (6). Other devices reach T3 Code itself through Tailscale Serve on `:443`, which Atelier leaves alone. Following T3's changes as `t3.*` events isn't done yet.

```sh
atelier api call t3.status
atelier api call t3.projects
atelier api call t3.threads '{"active_only":true}'
atelier api call t3.threads '{"project":"/home/me/Projects/webapp","limit":20}'
```

## Fleet

`atelier server run` follows the tailnet's other Atelier servers for `fleet.*` (`--fleet=false` turns it off). Every 30 seconds it reads `tailscale status --json` and follows the online Linux and macOS peers owned by the same tailnet user as this machine, leaving out tagged machines and machines shared in from other tailnets. It keeps one `/ws` connection to each peer's `serve.sock`, at `https://<peer>.<tailnet>.ts.net:8443`: it hydrates the peer's snapshot with `server.status` and `host.status`, follows its `host.*`, `op.event`, `os.*`, `mise.*`, `service.*`, `rex.*` and `t3.*` events (not its ops' `op.log` lines), and checks it with `server.status` every 30 seconds, publishing a change to its capabilities or `api_revision` as `fleet.peer.updated`. A lost peer is marked `unreachable`, with `last_error`, and retried with exponential backoff up to a minute apart; a peer that comes back with a new `instance_id` is announced as `fleet.peer.restarted`. Peers' `fleet.*` events are never followed, so servers that follow each other can't echo them.

There's no separate peer authentication: Tailscale Serve on the peer stamps each request with this machine's owner login, which is the peer's owner too, so the peer's `tailscale_owner` admission lets it in. `fleet` is live once `tailscale status` has answered; on a machine without Tailscale, `fleet.*` fails with `not_supported` (4).

`fleet.call` forwards any method to a peer, but only for local callers on `server.sock`: over `serve.sock` it's `refused` (5), so a peer can't relay calls through this server to the rest of the fleet, and it never forwards `fleet.call` itself.

```sh
atelier fleet list
atelier fleet status ws1 --json
atelier fleet call ws1 host.status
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
