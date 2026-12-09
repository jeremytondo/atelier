# Atelier — The Development Workshop

**Architecture & Top-Level API Foundation · Draft v2 · Rex-Aligned**

An *atelier* is a studio or workshop used by an artist, designer, or artisan. Atelier is all the parts that make up my development workshop. It provides the underlying CLI and API that **I and my agents** can use to control, manage, and customize the entire fleet as one seamless experience.

## Pillars

* **Mac Workspace.** Setting up and using the Mac I work directly on: spaces, windows, quick apps, and notifications.
* **Development Fleet.** Managing Linux workstations and VMs, and my Macs, across my tailnet from one consistent interface.
* **Tools & Services.** Setting up, inspecting, and managing the tools and services I rely on, both locally and across the fleet.

**Phase 1 goal:** lay a solid, self-describing, agent-friendly API and CLI foundation so future capabilities (fleet orchestration, integrations, native Mac UI) plug in cleanly without rewrites.

## Core principles

1. **Glue, not reinvention.** I use available, well-developed tools where they make sense instead of rolling my own: **Rex** for terminals and OSC 7501, **T3 Code** for agent threads, **Tailscale** for networking and auth, `mise` for tools, `bootc` for the Linux OS. Atelier is the glue between them.
2. **Symmetric server.** One Go binary (`atelier`) runs `atelier server` on Mac (`launchd`) and Linux (`systemd`). On a Mac, `Atelier.app` bundles and runs it; see [operations](operations.md#on-a-mac-with-atelierapp). The RPC, streaming ops, and push events are identical everywhere, gated by live `capabilities[]`.
3. **Split listeners, Tailscale for identity.** Local callers use `server.sock` (`0600`, `peer_credentials`). The tailnet reaches a separate listener, plain HTTP on `:8443` at the machine's own Tailscale addresses, where `tailscale whois` names each connection's machine and user (`tailscale_owner`). That is a hard trust boundary with zero custom TLS or tokens: WireGuard encrypts the traffic, and Tailscale vouches for the peer.
4. **Agent-first CLI & API.** Self-describing JSON schemas (`help.all`, `/llms.txt`), strict unknown-field rejection, readable string error codes, universal `--json`/NDJSON, deterministic `op wait`, `whoami`, and a self-updating `atelier skill`.

## 1. Symmetric system topology

Every machine runs `atelier server` with two listeners: `server.sock` for local processes and a tailnet listener on `:8443`, at the machine's Tailscale addresses, for the owner's other machines. Both humans and agents drive the entire workshop through one self-describing API.

```text
MAC · CONTROL CENTER (desktop)                    FLEET PEERS (Linux workstations, VMs)
┌──────────────────────────────────────┐          ┌──────────────────────────────────────┐
│ Atelier.app            CLI & Agents   │          │ atelier CLI & Agents (same binary)    │
│ (Swift/macOS,          (atelier +     │          │  - local client of peer server        │
│  registers mac.*)       built-in      │          │  - direct fallback with no daemon:    │
│        │ server.sock     skill)       │          │    setup, os, version                 │
│        │                   │          │          │               │ server.sock           │
│        ▼                   ▼          │          │               ▼                       │
│ ┌────────────────────────────────┐   │ tailnet  │ ┌──────────────────────────────────┐ │
│ │ atelier server (Go · launchd)  │◄──┼─ :8443 ─►┼─┤ atelier server (systemd)         │ │
│ │ server.sock + tailnet :8443    │   │ WireGuard│ │ server.sock + tailnet :8443      │ │
│ │ Registry: JSON Schema,         │   │          │ │ bootc OS updates (Linux), mise,  │ │
│ │  /api/help, /llms.txt          │   │          │ │  services & health               │ │
│ │ Warm fleet cache (<1ms)        │   │          │ │ Streaming op.* jobs, push events │ │
│ │ Capability registry            │   │          │ │ No 30s cap                       │ │
│ │ POST /rpc + GET /ws · snake_case│   │          │ │                                  │ │
│ └────────────────────────────────┘   │          │ └──────────────────────────────────┘ │
│        │ integration  │ integration   │          │        │ integration   │ integration  │
│        ▼              ▼               │          │        ▼               ▼              │
│ Rex.app & server   T3 Code (Mac)      │          │ rex.service        t3code.service     │
│ terminals, OSC     agent threads,     │          │ persistent shells, agent sessions,    │
│ 7501, Lua bridge   projects, worktrees│          │ OSC 7501, :7297    local projects,:443│
└──────────────────────────────────────┘          └──────────────────────────────────────┘
```

* **Local Mac IPC.** `Atelier.app`, the CLI, and local agents connect to `server.sock` (`0600`, `peer_credentials`). Local-only registration such as `provider.register` is enforced at the listener boundary.
* **Fleet peer API.** Every server, on a Mac or a Linux machine, listens on the tailnet itself: plain HTTP on `:8443` at the machine's Tailscale addresses (`tailscale_owner`), which peers reach as `http://<host>.<tailnet>.ts.net:8443`. No Tailscale Serve sits in between. The JSON-RPC and WebSocket contract is the same everywhere, with no custom TLS or tokens.
* **Rex integration.** Atelier glues into Rex rather than replacing it: launching and focusing terminals, observing OSC 7501 agent status, and exposing quick Atelier actions to Rex's palette and Lua.
* **T3 Code integration.** T3 Code remains the agent and worktree UI. Atelier handles machine onboarding (`t3code.service`, Tailscale Serve `:443`) and surfaces projects and threads across the fleet.

## 2. API & agent-first CLI contract

One Go method registry drives validation, JSON schemas, CLI introspection, and `/llms.txt`. See [surface.md](surface.md) for the generated map of every current CLI command and RPC method.

### Transport & trust

* `POST /rpc` · `GET /ws` · `GET /healthz`
* `GET /api/help` and `GET /llms.txt`
* **Local:** `server.sock` (`0600`, `admission: "peer_credentials"`)
* **Fleet:** the tailnet listener, plain HTTP on TCP `:8443` at each of the machine's Tailscale IPv4 and IPv6 addresses, never a wildcard (`endpoint: "tailnet://:8443"`, `admission: "tailscale_owner"`). WireGuard encrypts and authenticates the traffic, so there's no TLS.

**Who the tailnet listener admits.** For each TCP connection, on its first request, the server runs `tailscale whois --json <remote address>`, the command rather than tailscaled's LocalAPI socket, which Tailscale's Mac app doesn't offer, and keeps the answer for the connection's life. It admits the caller only when the machine at that address belongs to the user who owns this machine. It refuses, with `refused`:

* this machine itself, by its tailnet address or Tailscale's stable node ID: a local process that dials its own tailnet address uses `server.sock` instead;
* tagged machines, which belong to no user;
* machines shared in from another tailnet (whois names a sharer);
* any other user's machine, by login and user ID.

No request header is trusted: `Tailscale-User-Login` and the like are ignored, since nothing between the caller and the server sets them. Two are checked, against DNS rebinding: a request whose `Host` isn't this machine's tailnet name (full or short) or a bound address, on `:8443`, is refused with HTTP 421, and one carrying `Origin` or `Sec-Fetch-Site`, which only browsers send, is refused with 403, so a web page open on another of the owner's machines can't reach the API. When Tailscale can't say who the caller is, or the server is already asking about 8 other connections, the call fails with `unavailable` and the connection closes, so the next call asks again.

On macOS, whose network stack accepts traffic for any of the machine's addresses on any interface, a LAN neighbour can route a packet for the tailnet address to the Mac's Wi-Fi; `tailscale whois` knows nothing of its source, so admission refuses it.

**Following Tailscale.** The server reads the machine's tailnet addresses at start and every 10 seconds after: it binds `:8443` once Tailscale comes up, moves when the addresses change, and lets go when the machine leaves the tailnet. A failure to bind or read never stops the server; `server.status` names it in the listener's `problem`, and lists the addresses it is bound at in `addresses`. When the addresses can't be read while it's bound, it stays bound and says why in `warning`, which isn't a problem.

**Why not Tailscale Serve.** Earlier versions had Tailscale Serve proxy `https://<host>:8443` to a `serve.sock` and trusted Serve's `Tailscale-User-Login` header. A Mac's `Tailscale.app` is App Sandboxed and can't connect to a Unix socket outside its container, so Serve answered every call to a Mac with HTTP 502; and Serve to a loopback TCP port would let any local process spoof the header. The direct listener works the same on macOS and Linux and needs only the `tailscale` command. A Serve mapping of `:8443` left from before would still take the port inside Tailscale, ahead of the server's listener, so `atelier setup` and `atelier server install` turn it off when it's HTTPS with `/` alone pointing at a `serve.sock`, and refuse to touch anything else on `:8443`; `atelier doctor` reports one still there. A running server also deletes a stale `serve.sock` beside `server.sock` when it starts. Serve is still used for Rex (`:7297`, Linux) and T3 Code (`:443`).

### Schema & safety (Rex-aligned conventions)

* Monotonic `api_revision` plus `api_min_revision`.
* `host_id` (stable, persisted on disk) plus `instance_id` (new per boot).
* `snake_case` JSON everywhere, with strict `additionalProperties: false` schemas and `DisallowUnknownFields` decoding.
* String error codes in `error.data.code` (`bad_request`, `not_found`, `not_supported`, `refused`, `timeout`, `unavailable`).
* `read_only` / `mutating` safety tags on every method.
* `help.all` / `help.method`, `GET /api/help`, and Markdown `GET /llms.txt` stay in sync with the registry.

### Agent-first CLI

* Persistent `-H/--host` (before or after the subcommand) plus `ATELIER_HOST`.
* `atelier api list|describe|call` (inline JSON, `@file`, or `-` for stdin).
* `--json`, NDJSON streams, `op wait --for`, and `whoami`.
* `--timeout 10s` plus a self-updating `atelier skill`.
* **API-first, thin CLI:** every server-backed capability starts as an RPC method reachable through `atelier api call`. Add a dedicated CLI subcommand only when it's run frequently by hand, needs streaming/waiting ergonomics (`-f`, `wait`), or must work locally without a running server.

### Namespaces & rollout

| Namespace | Methods / notifications | Gate / safety | Phase |
| -- | -- | -- | -- |
| `server.*` | `server.status`, `server.whoami`, `server.ping`. Returns `api_revision`, `host_id`, `instance_id`, `listeners[]`, caller identity (`you`), capabilities. | Always · `read_only` | Phase 1 |
| `help.*` | `help.all`, `help.method`. Live catalog of methods on the connected server: JSON schemas, examples, notes, safety tags. Also served at `/api/help` and `/llms.txt`. | Always · `read_only` | Phase 1 |
| `host.*` | `host.status`. Machine identity and health: hostname, OS/arch, VM flag, role, Atelier and OS image versions, Tailscale state. | Always · `read_only` | Phase 1 |
| `events.*` | `events.subscribe`, `events.unsubscribe`, `event`. Topic-filtered NDJSON/WS push stream. Only `op.*` (`op.event`, `op.log`), `fleet.*` and `provider.*` (`provider.registered`, `provider.unregistered`) events are published today; other state is [read on demand](operations.md#tools-services-rex-and-t3-code-over-the-api). | `/ws` · `read_only` | Phase 1 |
| `fleet.*` | `fleet.list`, `fleet.status`, `fleet.call`. Tailnet peer discovery, <1ms cached snapshots, transparent RPC forwarding to any peer host. | `fleet` · mixed | Phase 2 |
| `op.*` | `op.list`, `op.get`, `op.wait`, `op.cancel`, `op.event`, `op.log`. Unified async job model: returns `op_id`, streams structured progress (`op.event`) and paced log lines (`op.log`), deterministic waiting. | Always · mixed | Phase 2 |
| `os.*` | `os.status`, `os.update`, `os.switch`, `os.rollback`, `os.reboot`. Wraps `internal/linux` (bootc). Mutating calls return `op_id` and default safe (`reboot: false`). | `os` (bootc) · mutating | Phase 2 |
| `mise.*` | `mise.status`, `mise.upgrade`. Inspect outdated tools and run streaming `mise upgrade` ops, one at a time, across the fleet. | `mise` · mixed | Phase 3 |
| `service.*` | `service.list`, `service.restart`, `service.logs`. Inspect, restart and read the logs of the managed user services: `atelier` (`atelier.service` / `dev.atelier.server`), `rex` (`rex.service`, on a Linux workstation; a Mac's `Rex.app` runs its own server, which isn't managed) and `t3` (`t3code.service` / `com.t3tools.t3code.service`), via `systemd`/`launchd`. | `systemd`/`launchd` · mixed | Phase 3 |
| `rex.*` / `t3.*` | `rex.sessions`, `rex.status`, `rex.focus`, `t3.status`, `t3.projects`, `t3.threads`. Observe Rex sessions and OSC 7501 status, and T3 Code projects and threads, without duplicating their UIs. | `rex` / `t3` · mixed | Phase 3 |
| `provider.*` / `mac.*` | `provider.register`, `provider.unregister`: reverse RPC, on every server, with registering local-only (`server.sock`'s `/ws`). A provider's methods, such as `Atelier.app`'s `mac.*` (see [`mac/README.md`](../mac/README.md#the-mac-provider)), are gated by a capability named after the namespace (`mac`) and callable over either listener, the tailnet's included; `mac.*` is absent on Linux and while the app isn't running. | `provider.*` always · `mac.*` `mac` · mixed | Phase 4 |

### Wire examples

**1.** `server.status`

```jsonc
// POST /rpc (server.sock locally, or http://ws1.<tailnet>.ts.net:8443/rpc over the tailnet)
-> { "jsonrpc": "2.0", "id": 1, "method": "server.status", "params": {} }
<- {
  "jsonrpc": "2.0", "id": 1,
  "result": {
    "atelier_version": "v0.4.0",
    "api_revision": 1, "api_min_revision": 1,
    "host_id": "4362a220-...", "instance_id": "daabe9a9-...",
    "pid": 13257, "started_at": "2026-12-02T20:00:00Z",
    "capabilities": ["server", "help", "host", "events", "op", "os", "fleet", "mise", "systemd", "rex", "t3"],  // launchd, not systemd, on macOS
    "listeners": [
      { "endpoint": "unix:///run/user/1000/atelier/server.sock", "admission": "peer_credentials", "primary": true },
      { "endpoint": "tailnet://:8443", "admission": "tailscale_owner", "addresses": ["100.64.0.1:8443", "[fd7a:115c:a1e0::1]:8443"] }
    ],
    "you": { "transport": "unix", "admission": "peer_credentials", "uid": 1000 }
  }
}
```

All JSON uses `snake_case`. Clients compare `instance_id` to detect daemon restarts, and `api_revision` plus `capabilities` to adapt to older or newer fleet peers.

**2. Strict validation & errors**

```jsonc
// Agent hallucinates an unknown parameter name ("restart" instead of "reboot")
-> { "jsonrpc": "2.0", "id": 2, "method": "os.update", "params": { "restart": true } }

// Rejected immediately via DisallowUnknownFields() + schema ("additionalProperties": false)
<- {
  "jsonrpc": "2.0", "id": 2,
  "error": {
    "code": -32602,
    "message": "unknown field \"restart\"; see `atelier api describe os.update`",
    "data": { "code": "bad_request", "field": "restart" }
  }
}
// Standard string codes in error.data.code:
// bad_request | not_found | not_supported | refused | timeout | unavailable
```

Strict field rejection plus readable string codes prevent silent no-ops and let agents self-correct in one turn.

**3. Async op + wait**

```jsonc
// Start async OS update (mutating; defaults to reboot: false)
-> { "jsonrpc": "2.0", "id": 7, "method": "os.update", "params": { "reboot": false } }
<- { "jsonrpc": "2.0", "id": 7, "result": { "op_id": "op_01J...", "state": "running" } }

// Live structured stream over /ws: progress and the end arrive as "event"
// notifications with topic op.event, log lines with topic op.log
// (or deterministic `atelier op wait op_01J... --for 15m --json`)
-> { "jsonrpc": "2.0", "id": 8, "method": "events.subscribe", "params": { "topics": ["op.event", "op.log"] } }
<- { "jsonrpc": "2.0", "id": 8, "result": { "subscription_id": "sub_9f2c..." } }
<- { "jsonrpc": "2.0", "method": "event", "params": {
     "subscription_id": "sub_9f2c...", "topic": "op.log", "seq": 1, "time": "2026-12-02T15:04:05Z",
     "data": { "op_id": "op_01J...", "op_kind": "os.update", "kind": "log", "line_no": 1, "stream": "stdout", "line": "Pulling manifest..." } } }
<- { "jsonrpc": "2.0", "method": "event", "params": {
     "subscription_id": "sub_9f2c...", "topic": "op.event", "seq": 2, "time": "2026-12-02T15:04:31Z",
     "data": { "op_id": "op_01J...", "op_kind": "os.update", "kind": "done", "state": "succeeded",
               "result": { "staged": "v0.9.3", "reboot_required": true } } } }
```

Every op event carries `op_kind`, the op's kind, so a follower can tell ops apart without asking. This eliminates fragile `sleep` polling loops for agents and shares one progress and log path with `Atelier.app`. Log lines have their own topic, and an op's output is paced (a burst, then a few hundred lines a second, slowing a chattier program), so a client following progress, or a fleet peer, is never flooded by a chatty job; fleet peers follow `op.event` only.

**4. Local provider (`mac.*`)**

```jsonc
// 1. Atelier.app connects on local server.sock (refused over the tailnet listener)
//    Each method carries its summary, safety tag and JSON Schemas (`atelier api describe provider.register`).
-> { "jsonrpc": "2.0", "id": 1, "method": "provider.register",
     "params": { "namespace": "mac", "methods": [
       { "name": "mac.notify", "summary": "Show a macOS notification.", "safety": "mutating", "params_schema": { ... } }, ... ] } }
<- { "jsonrpc": "2.0", "id": 1, "result": { "registered": true, "namespace": "mac", "methods": ["mac.app.open", "mac.notify", ...] } }

// 2. Remote peer calls mac.notify over the tailnet -> Mac server forwards over /ws to Atelier.app
<- { "jsonrpc": "2.0", "id": "fwd_42", "method": "mac.notify",
     "params": { "title": "ws1 build done", "body": "All 42 tests passed" } }
-> { "jsonrpc": "2.0", "id": "fwd_42", "result": { "delivered": true } }
```

Split listeners enforce the local-only registration boundary at the listener level, with no header tricks required. Provided methods join the registry under a capability named after the namespace (`mac`), listed in `capabilities[]` while the provider is connected; `atelier api describe provider.register` has the registration's shape and the forwarding limits. Disconnecting unregisters the namespace; `provider.registered` / `provider.unregistered` events announce both.

**Trust model.** Only registering is local. A provided method is admitted like any other method, so any of the tailnet owner's other machines can call `mac.*` over the tailnet listener: read window titles, apps and Spaces, launch apps, switch focus and Spaces, and post notifications. The server forwards the method and params but not the caller's identity, so a provider must treat every forwarded call as reachable from the whole tailnet.

### CLI & agent ergonomics

| Command / convention | Behavior and why agents like it |
| -- | -- |
| `atelier -H ws1 status` / `atelier status -H ws1` | Cobra persistent flag (`-H`/`--host` plus `ATELIER_HOST`) works **before or after** any subcommand. |
| `atelier whoami --json` | Fast orientation: resolved host, `host_id`, `role`, `capabilities`, and caller identity. Prevents acting on the wrong box. |
| `atelier api list` / `atelier api describe <m>` / `atelier api call <m> [json\|@file\|-]` | Live introspection against the connected server. Accepts inline JSON, `@file.json`, or `-` for stdin. Pretty on a TTY, compact when piped. |
| `atelier events --json` / `atelier op wait <id> --for 15m --json` | Flushed NDJSON lines for streaming. Deterministic exit code and final JSON payload for waiting, with no `sleep` loops. |
| `atelier skill setup\|status\|show` | Installs Atelier's agent skill (Claude Code, Codex, etc.) backed by the binary itself. Upgrading `atelier` automatically updates what agents know. |
| `atelier doctor [--json]` | Local health: one `atelier` on `PATH`, the service and its tailnet listener, and Rex and T3 Code, which may be missing, stopped or incompatible without ever blocking the server. Exits 1 when something needs fixing. |
| `--timeout 10s` and non-TTY safety | Connect and non-streaming calls fail fast if a peer is offline. Non-TTY and `--json` never hang on interactive prompts. |

## 3. Key interaction flows

The API is symmetric across Mac and Linux: no PTY scraping, no 30s timeouts, no Rex clutter.

**Fleet status UI (<1ms)**

1. The Mac `atelier server` holds a persistent peer `/ws` over the tailnet, to every fleet server's tailnet listener on `:8443`.
2. The Mac server follows each peer's `op.event` events into its cache, and publishes `fleet.*` (`fleet.ready`, `fleet.peer.*`) as the cache changes; other state is [read on demand](operations.md#tools-services-rex-and-t3-code-over-the-api) through `fleet.call`.
3. `Atelier.app` or the CLI calls `fleet.status` plus `events.subscribe` on `server.sock`.
4. It gets an instant <1ms snapshot and live NDJSON/UI diffs.

**Agent / remote op + wait**

1. The agent runs `atelier -H ws1 api call os.update '{"reboot":false}'`.
2. The call goes over the tailnet to ws1's tailnet listener and returns an `op_id`.
3. The ws1 server runs the work with a direct Go exec (no PTY) and captures stdout, stderr, and exit status.
4. An `op.event` stream, or `op wait --for 15m --json`, resolves cleanly.

**Remote / Rex → Mac action**

1. A ws1 CLI or Rex Lua script calls `mac.notify` over the tailnet, at the Mac's tailnet listener.
2. The Mac server forwards it as reverse RPC over local `server.sock` `/ws`.
3. `Atelier.app` shows a native macOS notification and returns `{ "delivered": true }`.

## 4. Monorepo layout

| Path | Role |
| -- | -- |
| `cmd/atelier/` | **CLI and server entry point.** Thin Cobra CLI (`-H/--host`, `api`, `whoami`, `server`, `skill`) and a single Go binary for Mac and Linux. |
| `internal/` | **Engine, RPC registry, server, and integrations.** `rpc` (schemas and validation), `server`, `client`, `op`, `host`, `fleet`, the namespaces' `osapi`, `miseapi`, `serviceapi`, `rexapi` and `t3api`, `service`, `setup`, `doctor`, `linux`, and `integrations/` (`bootc`, `mise`, `tailscale`, `rex`, `t3`, …); see the [README's layout](../README.md#layout). |
| `os/` | **Fedora bootc Linux OS image** (`Atelier OS`) for workstations and VMs. Bootstraps `mise` and `atelier`. Published at `ghcr.io/jeremytondo/atelier-os`. |
| `mac/` | **Native `Atelier.app`.** Optional macOS client for Spaces, ordered windows, Quick Apps, the leader HUD, and notifications. Registers `mac.*`, and runs the Mac's `atelier server` from inside its bundle. |

## 5. Phase 1 foundation scope

| Track | Included in Phase 1 |
| -- | -- |
| Repo layout | Move the Go root to `cmd/atelier/` and `internal/`, rename `linux/` → `os/`, update `mise.toml` and CI. |
| RPC registry | Single Go registry powering strict validation, string error codes, `help.all`, `/api/help`, and `/llms.txt`. |
| Daemon | `atelier server run\|status\|install` with split `server.sock` and a tailnet listener on `:8443`. |
| Core methods | `server.status`, `server.whoami`, `server.ping`, `help.all`, `host.status`, `events.*`. |
| Agent CLI | `-H/--host` (anywhere), `--json`, `--timeout`, `status`, `whoami`, `api list\|describe\|call`, `skill show\|setup`. |
