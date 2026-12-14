# Atelier API & CLI Surface

> Generated from `cmd/atelier`, `internal/`, and `mac/Sources/AtelierKit/Provider/provider-register.json`.
> Do not edit by hand — run `mise run core:surface` to update.

API revision: `9` (min supported: `9`) · Namespaces: `13` · Methods: `62`

## Namespace overview

| Namespace | Methods | Capability | CLI surface |
| --- | --- | --- | --- |
| [`events.*`](#events) | 2 | `events` | `atelier events` (`/ws`) |
| [`fleet.*`](#fleet) | 8 | `fleet`, none | `atelier fleet` |
| [`help.*`](#help) | 2 | none | `atelier api list`, `atelier api describe` |
| [`host.*`](#host) | 2 | `mac_version`, none | `atelier version`, `atelier api call` |
| [`job.*`](#job) | 4 | `job` | `atelier job` |
| [`mac.*`](#mac) | 22 | `mac` | `atelier mac` (connected Atelier.app) |
| [`mise.*`](#mise) | 2 | `mise` | `atelier tools` |
| [`os.*`](#os) | 5 | `os` | `atelier os` (selected server through `os.*`, `--direct` for local bootc recovery) |
| [`provider.*`](#provider) | 2 | none | local `/ws` only (providers like `Atelier.app`) |
| [`rex.*`](#rex) | 3 | `rex` | `atelier api call` |
| [`server.*`](#server) | 3 | none | `atelier status`, `atelier whoami` |
| [`service.*`](#service) | 4 | `systemd` / `launchd` | `atelier service` |
| [`t3.*`](#t3) | 3 | `t3` | `atelier api call` |

## CLI command tree

Persistent root flags (accepted before or after the subcommand): `--json`, `-S/--server`, `--timeout` (default `10s`). Choose one server with `-S` or `--server`. Without a flag the CLI uses `$ATELIER_SERVER`, then `local`. A blank flag value is an error. A failed connection never falls back to local.

Use `-S local` to override a configured peer. These commands reject any other selection with `bad_request`: `setup`, `server`, `doctor`, `skill`, `mac quit`, `mac restart`.

Plain-text commands, which refuse `--json` with `bad_request`: `setup`, `server logs`, `skill show`, `help`, `completion bash`, `completion zsh`, `completion fish`, `completion powershell`, and every command group, `atelier` included, run without a subcommand. The `--help` flag still shows help with `--json`, since help was asked for.

```text
atelier                                                                                    The Atelier CLI and server
  setup [--role desktop|workstation] [--token-stdin] [--dotfiles OWNER/REPO]               Set up this machine for its owner, and wire the whole stack
  os                                                                                       Show and manage a machine's Atelier OS system
    status [--json] [--direct]                                                             Show the version this machine runs, any update waiting, the rollback version and the channel it follows.
    update [reboot=true|false] [--no-wait] [--json] [--direct]                             Apply the downloaded update, downloading one first if none is waiting, as a job.
    switch channel=STRING [reboot=true|false] [--no-wait] [--json] [--direct]              Switch the channel this machine follows, as a job.
    rollback [reboot=true|false] [--no-wait] [--json] [--direct]                           Queue the previous version for the next boot, as a job.
    reboot [--no-wait] [--json] [--direct]                                                 Reboot the machine now, as a job, into whatever is staged for the next boot.
  version [-S SERVER] [--json]                                                             Show the CLI build and the selected machine's server, OS and Mac app builds
  server                                                                                   Run the Atelier server, which serves the API on this machine, or manage its service
    run [--socket PATH] [--local-only] [--fleet=false] [--log] [--json]                    Run the server in the foreground until interrupted
    install [--no-serve] [--json]                                                          Run the server as a service, now and at every login
    uninstall [--no-serve] [--json]                                                        Stop the service and remove it
    start [--json]                                                                         Start the installed service, or the server Atelier.app runs
    stop [--json]                                                                          Stop the installed service, or the server Atelier.app runs, until start or the next login
    restart [--json]                                                                       Restart the local server through systemd or launchd, even if it cannot answer
    status [--json]                                                                        Show the service's state, whether server.sock answers, and where it listens on the tailnet
    logs [-n LINES] [-f]                                                                   Show the service's log
  status [-S SERVER] [--json]                                                              Describe the server: versions, identity, capabilities and listeners
  whoami [-S SERVER] [--json]                                                              Show which machine you're talking to, its role, and who you are
  api                                                                                      Explore and call the server's API
    list [--json]                                                                          List the methods the server offers
    describe METHOD [--json]                                                               Describe a method: its params and result schemas, notes and examples
    call METHOD [JSON | @FILE | -] [--json]                                                Call any method and print its result as JSON
  events [--topic FILTER]... [--json]                                                      Stream live events from the server until interrupted
  job                                                                                      List, inspect, follow or cancel jobs on the selected server
    cancel job_id=STRING [--json]                                                          Ask a job to stop.
    get job_id=STRING [include_logs=true|false] [--json]                                   Describe a job: its state, progress, result or error, and optionally its log.
    list [state=running|succeeded|failed|canceled|unknown] [--json]                        List the jobs this server is running or has recently finished.
    wait job_id=STRING [timeout=STRING] [--json]                                           Wait for a job to end, up to a timeout, and describe it.
    logs job_id=STRING [-f] [--json]                                                       Print a job's log, or follow it until the job ends
  fleet                                                                                    See and call the fleet: this machine and the tailnet's other Atelier servers
    tools                                                                                  Preview and confirm global mise upgrades through the local server
      upgrade [[hosts=STRING...] [tools=STRING...] | confirm=STRING [--no-wait]] [--json]  Preview global upgrades, then confirm that exact preview once
      recover job_id=STRING [--json]                                                       Recheck confirmed target jobs by their saved identities without dispatching changes.
    activity [hosts=STRING...] [--json]                                                    Find waiting T3 threads and blocked or errored Rex agents before other active work.
    drift [hosts=STRING...] [tools=STRING...] [--json]                                     Explain version and channel differences and each host's allowed global mise updates.
    list [hosts=STRING...] [--json]                                                        List the fleet's members, this machine and its peers, and whether this server is connected to each.
    status [hosts=STRING...] [--json]                                                      Snapshot every member of the fleet, this machine and its peers, or selected members, from this server's warm cache.
    call HOST METHOD [JSON | @FILE | -] [--json]                                           Call any method on a member of the fleet, through the server
  service                                                                                  Show, restart, repair and read the logs of the user services Atelier manages
    list [--json]                                                                          List the user services Atelier manages (atelier, rex, t3), their state in systemd or launchd, and their versions.
    restart name=atelier|rex|t3 [force=true|false] [--no-wait] [--json]                    Restart one of the user services Atelier manages (atelier, rex or t3), as a job.
    repair name=t3 [--no-wait] [--json]                                                    Repair t3's service, as T3's own status says to, as a job.
    logs name=atelier|rex|t3 [lines=INTEGER] [-f] [--json]                                 Stream one managed service's log (atelier, rex or t3) as a job's log lines.
  tools                                                                                    Inspect and upgrade global mise tools on the selected server
    status [bump=true|false] [tools=STRING...] [--json]                                    Show global mise tools and available upgrades.
    upgrade [bump=true|false] [guard=STRING] [tools=STRING...] [--no-wait] [--json]        Upgrade global mise tools and verify the installed versions.
  mac                                                                                      Control the Mac workspace or recover the local app
    quit [--json]                                                                          Quit the local Mac app once its current command finishes
    restart [--json]                                                                       Restart the local Mac app as the installed build, leaving a closed app closed
    app                                                                                    Open a Mac app
      open (bundle_id=STRING | name=STRING) [--json]                                       Launch a Mac app, or reopen it if it's running.
    window                                                                                 Inspect and manage numbered windows on the current Desktop
      list [--json]                                                                        List the current Desktop's windows in Atelier's numbered order.
      focus slot=INTEGER [id=INTEGER] [--json]                                             Bring the current Desktop's window in a numbered slot forward.
      cycle direction=next|previous [--json]                                               Focus the next or previous numbered window, wrapping at the ends.
      move (offset=INTEGER | slot=INTEGER) [--json]                                        Reorder the focused window without moving its frame.
      arrange arrangement=STRING [--json]                                                  Apply a native arrangement to the focused window.
    space                                                                                  Navigate Spaces by Mission Control position or Desktop number
      list [--json]                                                                        List the Spaces of the display with the keyboard, in Mission Control order.
      focus (desktop=INTEGER | position=INTEGER) [--json]                                  Switch to a Space of the display with the keyboard.
      next [--json]                                                                        Switch to the next Space in Mission Control order, wrapping at the end.
      previous [--json]                                                                    Switch to the previous Space in Mission Control order, wrapping at the end.
      move from=INTEGER to=INTEGER [--json]                                                Move a Space between two Mission Control positions.
      shift (offset=INTEGER | position=INTEGER) [--json]                                   Move the current Space by offset or to a Mission Control position.
    desktop                                                                                Create or delete a Desktop on a single display
      create [--json]                                                                      Create a Desktop after the last Space and switch to it.
      delete id=INTEGER [--json]                                                           Delete the current Desktop only if its listed ID still matches.
    quick-app                                                                              List and toggle configured Quick Apps
      list [--json]                                                                        List configured Quick Apps and their visibility.
      toggle app=STRING [--json]                                                           Show or hide a configured Quick App.
    config                                                                                 Inspect or maintain the running app's configuration
      show [--json]                                                                        Show the running app’s active configuration.
      check [--json]                                                                       Check the running app’s configuration file without applying it.
      path [--json]                                                                        Print the configuration path used by the running app.
      init [--json]                                                                        Create a starter configuration if the file is missing.
      reload [--json]                                                                      Reload configuration, keeping active settings if reading fails.
    notify title=STRING [body=STRING] [subtitle=STRING] [--json]                           Show a macOS notification from Atelier.
  doctor [--json]                                                                          Check how this machine's parts of Atelier fit together
  skill                                                                                    Show the agent guide, and install it as a skill for coding agents
    show                                                                                   Print the agent guide, as Markdown
    setup [--agent AGENT]... [--json]                                                      Install or update the skill for coding agents
    status [--json]                                                                        Show where the skill is installed, and whether it's current
    remove [--agent AGENT]... [--json]                                                     Delete the skill setup installed
  completion                                                                               Generate the autocompletion script for the specified shell
    bash [--no-descriptions]                                                               Generate the autocompletion script for bash
    zsh [--no-descriptions]                                                                Generate the autocompletion script for zsh
    fish [--no-descriptions]                                                               Generate the autocompletion script for fish
    powershell [--no-descriptions]                                                         Generate the autocompletion script for powershell
  help [command]                                                                           Help about any command
```

## RPC API

Transport: JSON-RPC 2.0 over `POST /rpc` and `GET /ws` (`server.sock` locally; plain HTTP over WireGuard on `:8443`, reached as `http://<host>.<tailnet>.ts.net:8443` or `-S <host>`). All JSON fields are `snake_case`; unknown params are rejected with `bad_request`. `job` denotes an async `job.Snapshot` (wait with `job.wait` or `atelier job wait`). Full JSON Schemas and examples: `atelier api describe <method>` or `GET /llms.txt`.

Independent clients must check `server.status` and send `Atelier-API-Revision: 9` on each `POST /rpc` or the `GET /ws` handshake for `fleet.tools.upgrade`, `mise.upgrade`, `os.reboot`, `os.rollback`, `os.switch`, `os.update`, `service.repair`, `service.restart`, including through `fleet.call`. The CLI supplies this header. Missing or incompatible declarations return `not_supported` before dispatch. Reads and discovery remain available. Discovery marks affected methods with `unavailable_reason=incompatible_revision`.

The CLI retries only job reads on the same host, for up to 2m per outage or 15m for OS commands requesting a reboot, within the original wait. Log followers allow 2m per outage. A lost change reply can leave acceptance unknown, including through `fleet.call`. Check the destination's history and current state before any further change. See [job recovery](jobs.md) and [revision 7 migration](setup.md#upgrade-a-revision-7-server).

This reference lists requirements. `admitted` includes local callers and admitted peers. `local_only` requires `server.sock`. Safety describes effects and grants no access. `atelier api list --json` returns the full `help.all` object with `methods[]` and `error_codes[]`. A notification-only VM sees only the revision range, help and a connected admitted `mac.notify`, which also requires the revision header for that grant. Check live availability with `atelier api list` or `GET /api/help` for `post` (POST /rpc), or call `help.all` on a `websocket` (GET /ws) for that session. Dispatch checks access, transport and live capability again. Runtime checks such as Mac Accessibility permission can still fail.

| Method | Access | Transports |
| --- | --- | --- |
| `events.subscribe` | `admitted` | `websocket` |
| `events.unsubscribe` | `admitted` | `websocket` |
| `fleet.activity` | `local_only` | `post`, `websocket` |
| `fleet.call` | `local_only` | `post`, `websocket` |
| `fleet.drift` | `local_only` | `post`, `websocket` |
| `fleet.tools.preview` | `local_only` | `post`, `websocket` |
| `fleet.tools.recover` | `local_only` | `post`, `websocket` |
| `fleet.tools.upgrade` | `local_only` | `post`, `websocket` |
| `mac.config.init` | `local_only` | `post`, `websocket` |
| `mac.config.reload` | `local_only` | `post`, `websocket` |
| `provider.register` | `local_only` | `websocket` |
| `provider.unregister` | `local_only` | `websocket` |
| All other methods | `admitted` | `post`, `websocket` |

### `events.*`

Capability: `events` · CLI: `atelier events` (`/ws`)

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `events.subscribe` | `read_only` | `{topics: str[]}` → `{subscription_id}` | Subscribe to live events whose topics match the filters. From the CLI, run atelier events. |
| `events.unsubscribe` | `read_only` | `{subscription_id: str}` → `{unsubscribed}` | End a subscription this connection made. |

### `fleet.*`

Capability: `fleet`, none · CLI: `atelier fleet`

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `fleet.activity` | `read_only` | `{hosts?: str[]}` → `{peers[], work[]}` | Find waiting T3 threads and blocked or errored Rex agents before other active work. |
| `fleet.call` | `mutating` | `{host: str, method: str, params?: any}` → `any` | Call any method on a member of the fleet: a peer, through this server's connection to it, or this machine. |
| `fleet.drift` | `read_only` | `{hosts?: str[], tools?: str[]}` → `{peers[]}` | Explain version and channel differences and each host's allowed global mise updates. |
| `fleet.list` | `read_only` | `{hosts?: str[]}` → `{peers[]}` | List the fleet's members, this machine and its peers, and whether this server is connected to each. |
| `fleet.status` | `read_only` | `{hosts?: str[]}` → `{peers[]}` | Snapshot every member of the fleet, this machine and its peers, or selected members, from this server's warm cache. |
| `fleet.tools.preview` | `read_only` | `{hosts?: str[], tools?: str[]}` → `{expires_at, preview_id, targets[]}` | Preview a one-time upgrade of selected global tools within each host's own requests. |
| `fleet.tools.recover` | `read_only` | `{job_id: str}` → `{job_id, preview_id, targets[]}` | Recheck confirmed target jobs by their saved identities without dispatching changes. |
| `fleet.tools.upgrade` | `mutating` | `{confirm: str}` → `job` | Confirm one fleet tool upgrade and return the local coordinator job. |

### `help.*`

Capability: none · CLI: `atelier api list`, `atelier api describe`

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `help.all` | `read_only` | `{}` → `{error_codes[], methods[]}` | Describe every method this server offers. |
| `help.method` | `read_only` | `{method: str}` → `{access, available, name, params{}, result{}, safety, summary, transports[], capability?, description?, examples[]?, notes[]?, unavailable_reason?}` | Describe one method. |

### `host.*`

Capability: `mac_version`, none · CLI: `atelier version`, `atelier api call`

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `host.mac_version` | `read_only` | `{}` → `{state, installed{}?, restart_phase?, restarting_as{}?, running{}?, update?}` | Read the installed and running Atelier.app builds and pending update or restart on a Mac. |
| `host.status` | `read_only` | `{}` → `{arch, atelier_version, host_id, hostname, os, role, tailscale{}, vm, os_image_version?}` | Describe this machine: identity, OS, role, versions and Tailscale state. |

### `job.*`

Capability: `job` · CLI: `atelier job`

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `job.cancel` | `mutating` | `{job_id: str}` → `job` | Ask a job to stop. |
| `job.get` | `read_only` | `{job_id: str, include_logs?: bool}` → `job` | Describe a job: its state, progress, result or error, and optionally its log. |
| `job.list` | `read_only` | `{state?: running \| succeeded \| failed \| canceled \| unknown}` → `{jobs[]}` | List the jobs this server is running or has recently finished. |
| `job.wait` | `read_only` | `{job_id: str, timeout?: str}` → `job` | Wait for a job to end, up to a timeout, and describe it. |

### `mac.*`

Capability: `mac` · CLI: `atelier mac` (connected Atelier.app)

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `mac.app.open` | `mutating` | `{exactly one of (bundle_id: str, name: str)}` → `{name, opened, bundle_id?}` | Launch a Mac app, or reopen it if it's running. |
| `mac.config.check` | `read_only` | `{}` → `{problems[], valid}` | Check the running app’s configuration file without applying it. |
| `mac.config.init` | `mutating` | `{}` → `{changed}` | Create a starter configuration if the file is missing. |
| `mac.config.path` | `read_only` | `{}` → `{path}` | Print the configuration path used by the running app. |
| `mac.config.reload` | `mutating` | `{}` → `{changed, problems[]}` | Reload configuration, keeping active settings if reading fails. |
| `mac.config.show` | `read_only` | `{}` → `{problems[], report, theme}` | Show the running app’s active configuration. |
| `mac.desktop.create` | `mutating` | `{}` → `{id, switched, reason?}` | Create a Desktop after the last Space and switch to it. |
| `mac.desktop.delete` | `mutating` | `{id: positive int64}` → `{destination_id, id}` | Delete the current Desktop only if its listed ID still matches. |
| `mac.notify` | `mutating` | `{title: str, body?: str, subtitle?: str}` → `{delivered, reason?}` | Show a macOS notification from Atelier. |
| `mac.quick_app.list` | `read_only` | `{}` → `{apps[]}` | List configured Quick Apps and their visibility. |
| `mac.quick_app.toggle` | `mutating` | `{app: str}` → `{app, shown}` | Show or hide a configured Quick App. |
| `mac.space.focus` | `mutating` | `{exactly one of (position: positive int64, desktop: positive int64)}` → `{changed}` | Switch to a Space of the display with the keyboard. |
| `mac.space.list` | `read_only` | `{}` → `{display, spaces[]}` | List the Spaces of the display with the keyboard, in Mission Control order. |
| `mac.space.move` | `mutating` | `{from: positive int64, to: positive int64}` → `{changed}` | Move a Space between two Mission Control positions. |
| `mac.space.next` | `mutating` | `{}` → `{changed}` | Switch to the next Space in Mission Control order, wrapping at the end. |
| `mac.space.previous` | `mutating` | `{}` → `{changed}` | Switch to the previous Space in Mission Control order, wrapping at the end. |
| `mac.space.shift` | `mutating` | `{exactly one of (offset: int[-9223372036854775808..9223372036854775807], position: positive int64)}` → `{changed}` | Move the current Space by offset or to a Mission Control position. |
| `mac.window.arrange` | `mutating` | `{arrangement: fill \| center \| left \| right \| top \| bottom \| top-left \| top-right \| bottom-left \| bottom-right \| left-right \| right-left \| top-bottom \| bottom-top \| left-quarters \| right-quarters \| top-quarters \| bottom-quarters \| quarters}` → `{changed}` | Apply a native arrangement to the focused window. |
| `mac.window.cycle` | `mutating` | `{direction: next \| previous}` → `{changed}` | Focus the next or previous numbered window, wrapping at the ends. |
| `mac.window.focus` | `mutating` | `{slot: positive int64, id?: int[1..4294967295]}` → `{changed, focused}` | Bring the current Desktop's window in a numbered slot forward. |
| `mac.window.list` | `read_only` | `{}` → `{on_desktop, windows[]}` | List the current Desktop's windows in Atelier's numbered order. |
| `mac.window.move` | `mutating` | `{exactly one of (offset: int[-9223372036854775808..9223372036854775807], slot: positive int64)}` → `{changed}` | Reorder the focused window without moving its frame. |

### `mise.*`

Capability: `mise` · CLI: `atelier tools`

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `mise.status` | `read_only` | `{bump?: bool, tools?: str[]}` → `{outdated[], tools[]}` | Show global mise tools and available upgrades. |
| `mise.upgrade` | `mutating` | `{bump?: bool, guard?: str, tools?: str[]}` → `job` | Upgrade global mise tools and verify the installed versions. |

### `os.*`

Capability: `os` · CLI: `atelier os` (selected server through `os.*`, `--direct` for local bootc recovery)

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `os.reboot` | `mutating` | `{}` → `job` | Reboot the machine now, as a job, into whatever is staged for the next boot. |
| `os.rollback` | `mutating` | `{reboot?: bool}` → `job` | Queue the previous version for the next boot, as a job. |
| `os.status` | `read_only` | `{}` → `{booted, channel, reboot_required, downloaded?, rollback?, staged?, staged_is_rollback?}` | Show the version this machine runs, any update waiting, the rollback version and the channel it follows. |
| `os.switch` | `mutating` | `{channel: str, reboot?: bool}` → `job` | Switch the channel this machine follows, as a job. |
| `os.update` | `mutating` | `{reboot?: bool}` → `job` | Apply the downloaded update, downloading one first if none is waiting, as a job. |

### `provider.*`

Capability: none · CLI: local `/ws` only (providers like `Atelier.app`)

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `provider.register` | `mutating` | `{methods: obj[], namespace: str}` → `{methods[], namespace, registered}` | Offer a namespace of methods that this connection answers. |
| `provider.unregister` | `mutating` | `{namespace: str}` → `{unregistered}` | Stop offering the namespace this connection provides. |

### `rex.*`

Capability: `rex` · CLI: `atelier api call`

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `rex.focus` | `mutating` | `{session: str, exactly one of (block: str, window: str)}` → `{focused, target{}}` | Focus a Rex window or block, bringing it forward for whoever is attached to its session. |
| `rex.sessions` | `read_only` | `{}` → `{sessions[]}` | List Rex's sessions, their windows and blocks, with each terminal's title, cwd and OSC 7501 agent status. |
| `rex.status` | `read_only` | `{}` → `{agents{}, api_revision, blocks, sessions, version, windows, pid?, platform?, started_at?}` | Report the Rex server's version, how many sessions, windows and blocks it has, and its terminals' agents by state. |

### `server.*`

Capability: none · CLI: `atelier status`, `atelier whoami`

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `server.ping` | `read_only` | `{}` → `{api_min_revision, api_revision, host_id, instance_id, pong}` | Check identity and API compatibility without probing capabilities. |
| `server.status` | `read_only` | `{}` → `{api_min_revision, api_revision, atelier_version, capabilities[], dirty, host_id, instance_id, listeners[], pid, started_at, you{}, commit?}` | Describe this server: versions, identity, capabilities, listeners and who you are. |
| `server.whoami` | `read_only` | `{}` → `{capabilities[], host, host_id, role, you{}}` | Orient yourself: which machine this is, its role and capabilities, and who you are. |

### `service.*`

Capability: `systemd` / `launchd` · CLI: `atelier service`

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `service.list` | `read_only` | `{}` → `{services[]}` | List the user services Atelier manages (atelier, rex, t3), their state in systemd or launchd, and their versions. |
| `service.logs` | `read_only` | `{name: str, follow?: bool, lines?: int}` → `job` | Stream one managed service's log (atelier, rex or t3) as a job's log lines. |
| `service.repair` | `mutating` | `{name: str}` → `job` | Repair t3's service, as T3's own status says to, as a job. |
| `service.restart` | `mutating` | `{name: str, force?: bool}` → `job` | Restart one of the user services Atelier manages (atelier, rex or t3), as a job. |

### `t3.*`

Capability: `t3` · CLI: `atelier api call`

| Method | Safety | Params → Result | Summary |
| --- | --- | --- | --- |
| `t3.projects` | `read_only` | `{}` → `{projects[]}` | List T3 Code's projects, with their paths and how many threads each has, and how many are active. |
| `t3.status` | `read_only` | `{}` → `{environment_id, listing, service_managed, url, version, label?, listing_error?, pid?, platform?, projects?, started_at?, threads{}?}` | Report the T3 Code server's version, where it listens, and how many projects and threads it has. |
| `t3.threads` | `read_only` | `{active_only?: bool, limit?: int, project?: str}` → `{threads[], total, truncated?}` | List T3 Code's threads, newest first: title, project, status, model and a link to open each in T3. Never their messages. |

## Error codes & CLI exit codes

| `error.data.code` | JSON-RPC | CLI exit | Meaning |
| --- | --- | --- | --- |
| `bad_request` | `-32602` | `2` | The request or its params are malformed, have an unknown field, miss a required one, or hold a value of the wrong type. Fix the call; data.field names the field. |
| `not_found` | `-32004` | `3` | The method, or the thing it was asked about, doesn't exist. An unknown method uses JSON-RPC code -32601. |
| `not_supported` | `-32005` | `4` | The method requires a compatible API revision, another transport or a capability that is unavailable to this caller. |
| `refused` | `-32001` | `5` | The call is supported but not allowed, for example from this listener. |
| `timeout` | `-32002` | `6` | The call timed out. Before retrying a change, check whether it took effect. |
| `unavailable` | `-32003` | `7` | The server or a dependency was unreachable, or the reply was invalid. Before retrying a change, check whether it took effect. |
| `internal` | `-32603` | `1` | The server failed in a way the caller can't fix. |

`atelier job wait` and `atelier job logs -f` exit codes:

| Job `state` | CLI exit | Meaning |
| --- | --- | --- |
| `succeeded` | `0` | The job succeeded; `result` holds what it did. |
| `failed` | `8` | The job failed; `error.code` and `error.message` say why, and `atelier job logs job_id=<job_id>` shows its output. |
| `canceled` | `9` | The job stopped after a cancellation request. Inspect any partial result. |
| `running` | `10` | Still running when the wait ended. Use `job wait` with the same `job_id` on the same server. |
| `unknown` | `11` | The server could not verify the outcome. Inspect the same host before any further change. |
