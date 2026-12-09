# Atelier — The Development Workshop

An *atelier* is a studio or workshop used by an artist, designer, or artisan. Atelier is all the parts that make up my development workshop. It provides the underlying CLI and API that **I and my agents** can use to control, manage, and customize the entire fleet as one seamless experience.

This document covers Atelier's stable topology, trust boundaries, and protocol invariants. For the current generated catalog of every CLI command, RPC method, capability, and schema, see [surface.md](surface.md). For setup, service installation, and day-to-day runbooks, see [operations.md](operations.md).

## Pillars

* **Mac Workspace.** Setting up and using the Mac I work directly on: spaces, windows, quick apps, and notifications.
* **Development Fleet.** Managing Linux workstations and VMs, and my Macs, across my tailnet from one consistent interface.
* **Tools & Services.** Setting up, inspecting, and managing the tools and services I rely on, both locally and across the fleet.

## Core principles

1. **Glue, not reinvention.** Use available, well-developed tools where they make sense instead of rolling our own: **Rex** for terminals and OSC 7501, **T3 Code** for agent threads, **Tailscale** for networking and auth, `mise` for tools, `bootc` for the Linux OS. Atelier is the glue between them.
2. **Symmetric server.** One Go binary (`atelier`) runs `atelier server` on Mac (`launchd`) and Linux (`systemd`). On a Mac, `Atelier.app` bundles and runs it; see [operations](operations.md#on-a-mac-with-atelierapp). The RPC, streaming ops, and push events are identical everywhere, gated by live `capabilities[]`.
3. **Split listeners, Tailscale for identity.** Local callers use `server.sock` (`0600`, `peer_credentials`). The tailnet reaches a separate listener, plain HTTP on `:8443` at the machine's own Tailscale addresses, where `tailscale whois` names each connection's machine and user (`tailscale_owner`). That is a hard trust boundary with zero custom TLS or tokens: WireGuard encrypts the traffic, and Tailscale vouches for the peer.
4. **Agent-first CLI & API.** Self-describing JSON schemas (`help.all`, `/llms.txt`), strict unknown-field rejection, readable string error codes, universal `--json`/NDJSON, deterministic `op wait`, `whoami`, and a self-updating `atelier skill`.

## 1. System topology

Every machine runs `atelier server` with two listeners: `server.sock` for local processes and a tailnet listener on `:8443`, at the machine's Tailscale addresses, for the owner's other machines. Both humans and agents drive the entire workshop through one self-describing API.

```text
MAC · CONTROL CENTER (desktop)                    FLEET PEERS (Linux workstations, VMs)
┌──────────────────────────────────────┐          ┌──────────────────────────────────────┐
│ Atelier.app            CLI & Agents  │          │ atelier CLI & Agents (same binary)   │
│ (Swift/macOS,          (atelier +    │          │  - local client of peer server       │
│  registers mac.*)       built-in     │          │  - local-only commands               │
│        │ server.sock     skill)      │          │    (see surface.md)                  │
│        │                   │         │          │               │ server.sock          │
│        ▼                   ▼         │          │               ▼                      │
│ ┌────────────────────────────────┐   │ tailnet  │ ┌──────────────────────────────────┐ │
│ │ atelier server (Go · launchd)  │◄──┼─ :8443 ─►┼─┤ atelier server (systemd)         │ │
│ │ server.sock + tailnet :8443    │   │ WireGuard│ │ server.sock + tailnet :8443      │ │
│ │ Registry: JSON Schema,         │   │          │ │ bootc OS updates (Linux), mise,  │ │
│ │  /api/help, /llms.txt          │   │          │ │  services & health               │ │
│ │ Warm fleet cache (<1ms)        │   │          │ │ Streaming op.* jobs, push events │ │
│ │ Capability registry            │   │          │ │ Direct Go exec (no PTY)          │ │
│ │ /rpc + /ws · JSON snake_case   │   │          │ │                                  │ │
│ └────────────────────────────────┘   │          │ └──────────────────────────────────┘ │
│        │ integration  │ integration  │          │        │ integration   │ integration │
│        ▼              ▼              │          │        ▼               ▼             │
│ Rex.app & server  T3 Code (Mac)      │          │ rex.service        t3code.service    │
│ terminals,        agent threads,     │          │ persistent shells, agent sessions,   │
│ OSC 7501 status   projects, worktrees│          │ OSC 7501, :7297    projects, :443    │
└──────────────────────────────────────┘          └──────────────────────────────────────┘
```

* **Local IPC.** On every machine, the CLI, local agents, and (on a Mac) `Atelier.app` connect to `server.sock` (`0600`, `peer_credentials`). Local-only methods (`provider.register`, `fleet.call`) are enforced at the listener boundary.
* **Fleet peer API.** Every server, on a Mac or a Linux machine, listens on the tailnet itself: plain HTTP on `:8443` at the machine's Tailscale addresses (`tailscale_owner`), which peers reach as `http://<host>.<tailnet>.ts.net:8443`. No Tailscale Serve sits in between. The JSON-RPC and WebSocket contract is the same everywhere, with no custom TLS or tokens.
* **Rex integration.** Atelier glues into Rex rather than replacing it: observing sessions and OSC 7501 agent status, and focusing them (`rex.*`).
* **T3 Code integration.** T3 Code remains the agent and worktree UI. T3 Code installs and serves itself (on `:443`), which Atelier leaves alone; Atelier reads its projects and threads through T3's read-only interfaces and surfaces them across the fleet (`t3.*`).

## 2. API & CLI contract

One Go method registry drives validation, JSON schemas, CLI introspection, and `/llms.txt`. See [surface.md](surface.md) for the generated map of every current CLI command, RPC method, and capability.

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

No request header is trusted: `Tailscale-User-Login` and the like are ignored, since nothing between the caller and the server sets them. Two are checked, against DNS rebinding: a request whose `Host` isn't this machine's tailnet name (full or short) or a bound address, on `:8443`, is refused with HTTP 421 (or 503 if the MagicDNS name can't be read), and one carrying `Origin` or `Sec-Fetch-Site`, which only browsers send, is refused with 403, so a web page open on another of the owner's machines can't reach the API. When Tailscale can't say who the caller is, or the server is already asking about 8 other connections, the call fails with `unavailable` and the connection closes, so the next call asks again.

On macOS, whose network stack accepts traffic for any of the machine's addresses on any interface, a LAN neighbour can route a packet for the tailnet address to the Mac's Wi-Fi; `tailscale whois` knows nothing of its source, so admission refuses it.

**Following Tailscale.** The server reads the machine's tailnet addresses at start and every 10 seconds after: it binds `:8443` once Tailscale comes up, moves when the addresses change, and lets go when the machine leaves the tailnet. A failure to bind or read never stops the server; `server.status` names it in the listener's `problem`, and lists the addresses it is bound at in `addresses`. When the addresses can't be read while it's bound, it stays bound and says why in `warning`, which isn't a problem.

**Why not Tailscale Serve.** Earlier versions had Tailscale Serve proxy `https://<host>:8443` to a `serve.sock` and trusted Serve's `Tailscale-User-Login` header. A Mac's `Tailscale.app` is App Sandboxed and can't connect to a Unix socket outside its container, so Serve answered every call to a Mac with HTTP 502; and Serve to a loopback TCP port would let any local process spoof the header. The direct listener works the same on macOS and Linux and needs only the `tailscale` command. A Serve mapping of `:8443` left from before would still take the port inside Tailscale, ahead of the server's listener, so `atelier setup` and `atelier server install` turn it off when it's HTTPS with `/` alone pointing at a `serve.sock`, and refuse to touch anything else on `:8443`; `atelier doctor` reports one still there. A running server also deletes a stale `serve.sock` beside `server.sock` when it starts. Serve is still used for Rex (`:7297`, Linux) and T3 Code (`:443`).

**Local-only methods & providers (`fleet.call`, `provider.*`).** Two boundaries are enforced at the listener level with no header tricks:

* `fleet.call` is local-only and returns `refused` over the tailnet listener, so a peer cannot relay calls through one server to the rest of the fleet.
* `provider.register` requires `server.sock`'s `/ws` and is refused over the tailnet listener. Once registered, however, a provided method is admitted like any other method, so any of the tailnet owner's other machines can call `mac.*` over the tailnet listener (read window titles, apps and Spaces, launch apps, switch focus and Spaces, post notifications). The server forwards the method and params but not the caller's identity, so a provider must treat every forwarded call as reachable from the whole tailnet.

### Schema & safety

* Monotonic `api_revision` plus `api_min_revision`.
* `host_id` (stable, persisted on disk) plus `instance_id` (new per boot) so clients can detect restarts.
* `snake_case` JSON everywhere, with strict `additionalProperties: false` schemas and `DisallowUnknownFields` decoding.
* Standard string error codes in `error.data.code`; see [surface.md](surface.md#error-codes--cli-exit-codes).
* `read_only` / `mutating` safety tags on every method; mutating ops default safe (for example, `reboot: false`).
* `help.all` / `help.method`, `GET /api/help`, and Markdown `GET /llms.txt` are generated directly from the live registry.

### CLI design

* **API-first, thin CLI:** every server-backed capability starts as an RPC method reachable through `atelier api call`. Add a dedicated CLI subcommand only when it's run frequently by hand, needs streaming/waiting ergonomics (`-f`, `wait`), or must work locally without a running server.
* **Consistent targeting & output:** `-H/--host` (accepted before or after the subcommand) plus `ATELIER_HOST`; universal `--json` and flushed NDJSON streams (pretty on a TTY, compact when piped).
* **Non-TTY & failure safety:** non-TTY and `--json` never hang on interactive prompts; connect and non-streaming calls fail fast (`--timeout`); `op wait --for` gives deterministic exit codes instead of `sleep` loops.
* **Self-updating agent skill:** `atelier skill` ships inside the binary so upgrading `atelier` updates what agents know.

### Wire patterns

These examples illustrate the four core protocol shapes; use [surface.md](surface.md) or `atelier api describe <method>` for exact current schemas.

**1. Envelope & identity (`server.status`)**

```jsonc
// POST /rpc (server.sock locally, or http://ws1.<tailnet>.ts.net:8443/rpc over the tailnet)
-> { "jsonrpc": "2.0", "id": 1, "method": "server.status", "params": {} }
<- {
  "jsonrpc": "2.0", "id": 1,
  "result": {
    "atelier_version": "v...",
    "api_revision": 1, "api_min_revision": 1,
    "host_id": "4362a220-...", "instance_id": "daabe9a9-...",
    "pid": 13257, "started_at": "2026-12-02T20:00:00Z",
    "capabilities": ["server", "help", "host", "events", "op", "..."],
    "listeners": [
      { "endpoint": "unix:///run/user/1000/atelier/server.sock", "admission": "peer_credentials", "primary": true },
      { "endpoint": "tailnet://:8443", "admission": "tailscale_owner", "addresses": ["100.64.0.1:8443", "[fd7a:115c:a1e0::1]:8443"] }
    ],
    "you": { "transport": "unix", "admission": "peer_credentials", "uid": 1000 }
  }
}
```

Clients compare `instance_id` to detect daemon restarts, and `api_revision` plus `capabilities` to adapt to older or newer fleet peers.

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
```

Strict field rejection plus readable string codes prevent silent no-ops and let agents self-correct in one turn.

**3. Async op + event stream (`op.*`, `events.*`)**

```jsonc
// Start async work -> returns an op_id immediately
-> { "jsonrpc": "2.0", "id": 7, "method": "os.update", "params": { "reboot": false } }
<- { "jsonrpc": "2.0", "id": 7, "result": { "op_id": "op_01J...", "state": "running" } }

// Follow over /ws via events.subscribe (or `atelier op wait <id> --for 15m --json`)
-> { "jsonrpc": "2.0", "id": 8, "method": "events.subscribe", "params": { "topics": ["op.event", "op.log"] } }
<- { "jsonrpc": "2.0", "id": 8, "result": { "subscription_id": "sub_9f2c..." } }
<- { "jsonrpc": "2.0", "method": "event", "params": {
     "subscription_id": "sub_9f2c...", "topic": "op.log", "seq": 1, "time": "2026-12-02T15:04:05Z",
     "data": { "op_id": "op_01J...", "op_kind": "os.update", "kind": "log", "line_no": 1, "stream": "stdout", "line": "Pulling manifest..." } } }
<- { "jsonrpc": "2.0", "method": "event", "params": {
     "subscription_id": "sub_9f2c...", "topic": "op.event", "seq": 2, "time": "2026-12-02T15:04:31Z",
     "data": { "op_id": "op_01J...", "op_kind": "os.update", "kind": "done", "state": "succeeded",
               "result": { "staged": "v...", "reboot_required": true } } } }
```

Every op event carries `op_kind`, so a follower can tell ops apart without asking. Log lines stay on their own `op.log` topic and are paced (a burst, then a few hundred lines a second, slowing a chattier program), so progress followers and fleet peers (which never follow `op.log`) are never flooded by a chatty job.

**4. Local provider reverse RPC (`provider.*`)**

```jsonc
// 1. Local client registers a namespace over server.sock's /ws
-> { "jsonrpc": "2.0", "id": 1, "method": "provider.register",
     "params": { "namespace": "mac", "methods": [
       { "name": "mac.notify", "summary": "Show a macOS notification.", "safety": "mutating", "params_schema": { ... } } ] } }
<- { "jsonrpc": "2.0", "id": 1, "result": { "registered": true, "namespace": "mac", "methods": ["mac.notify"] } }

// 2. Any caller (local or tailnet) calls mac.notify -> server forwards over /ws to the provider
<- { "jsonrpc": "2.0", "id": "fwd_42", "method": "mac.notify",
     "params": { "title": "ws1 build done", "body": "All 42 tests passed" } }
-> { "jsonrpc": "2.0", "id": "fwd_42", "result": { "delivered": true } }
```

Provided methods join the registry under a capability named after the namespace (`mac`), listed in `capabilities[]` while the provider is connected. Disconnecting unregisters the namespace; `provider.registered` / `provider.unregistered` events announce both.

## 3. Key interaction flows

The API is symmetric across Mac and Linux: no PTY scraping, no short RPC caps, no Rex clutter.

**Fleet status UI (<1ms)**

1. Every `atelier server` (unless `--fleet=false`) holds one persistent `/ws` over the tailnet to each peer's tailnet listener on `:8443`.
2. It hydrates each peer's snapshot with `server.status` and `host.status`, folds the peer's events (never `fleet.*`, avoiding echo loops, and never `op.log`) into an in-memory cache, and publishes `fleet.*` (`fleet.ready`, `fleet.peer.*`) locally as the cache changes; other state is [read on demand](operations.md#tools-services-rex-and-t3-code-over-the-api) through `fleet.call`.
3. `Atelier.app` or the CLI calls `fleet.status` plus `events.subscribe` on `server.sock`.
4. It gets an instant <1ms snapshot and live NDJSON/UI diffs.

**Agent / remote op + wait**

1. The agent runs `atelier -H ws1 api call os.update '{"reboot":false}'`.
2. The call goes over the tailnet to ws1's tailnet listener and returns an `op_id`.
3. The ws1 server runs the work with a direct Go exec (no PTY) and captures stdout, stderr, and exit status.
4. An `op.event` stream, or `op wait --for 15m --json`, resolves cleanly.

**Remote → Mac action**

1. A CLI or agent on ws1 calls `mac.notify` over the tailnet at the Mac's tailnet listener.
2. The Mac server forwards it as reverse RPC over local `server.sock` `/ws`.
3. `Atelier.app` shows a native macOS notification and returns `{ "delivered": true }`.

## 4. Monorepo layout

| Path | Role |
| -- | -- |
| `cmd/atelier/` | **CLI and server entry point.** Thin Cobra CLI and single Go binary for Mac and Linux. |
| `internal/` | **Core packages.** RPC registry, server, client, ops, fleet, API namespaces, setup/doctor, and tool integrations; see the [README's layout](../README.md#layout). |
| `os/` | **Fedora bootc Linux OS image** (`Atelier OS`) for workstations and VMs. Bootstraps `mise` and `atelier`. Published at `ghcr.io/jeremytondo/atelier-os`. |
| `mac/` | **Native `Atelier.app`.** Optional macOS client for Spaces, ordered windows, Quick Apps, the leader HUD, and notifications. Registers `mac.*` and runs the Mac's `atelier server` from inside its bundle. |
