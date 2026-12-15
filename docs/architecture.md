# Atelier architecture

## Topology and ownership

Every machine runs the same Go server for its user. The Mac is a control center because `Atelier.app` presents the fleet. It has no special authority. A CLI or agent on any machine can reach its local server or call a peer directly with `-S`. Linux machines keep working when the Mac is offline.

- **Mac.** The released app bundles the CLI and server together and registers its LaunchAgent with macOS. The server can outlive the app. Before automatically restarting into an update, the app checks the replacement app and helper against its own Developer ID team. Native actions belong to the app and disappear from the API when it disconnects.
- **Linux.** The bootc image owns the base system. The user's mise installation supplies the core, so updating the image and updating the server are independent. systemd runs Atelier and Rex as user services.
- **Provisioning.** The separate dotfiles repository supplies tools, apps and personal configuration. Atelier owns machine identity, privileged setup and the services it wires, including Rex's Linux Serve mapping. Setup roles select dotfiles modules (`desktop` on Mac, `workstation` on Linux). `whoami` reports the machine kind instead (`mac`, `vm` or `workstation`).
- **Integrations.** Rex owns terminals and reports agent state through OSC 7501. T3 Code owns threads, worktrees, its service installation and updates. Atelier reads their local interfaces, can focus Rex sessions and can ask T3 to repair its service. Either integration can be unavailable without taking down Atelier.

## Fleet

By default each server keeps its own in-memory view of the fleet. Persistent WebSockets carry peer events so dashboards can read a snapshot without waiting on every machine. An offline peer's snapshot can be stale. The server reads its own state in process for the local member (`self`). Servers exclude other servers' `fleet.*` events to prevent loops and `job.log` to keep job output off the fleet stream.

Use the same `hosts` array on list, status, activity, drift and upgrade preview. Omission selects all. An absent name gets an unknown row. An ambiguous name cannot select a destination. Discovery keeps sleeping machines and reports stale membership after a failed poll. A replacement does not inherit the previous machine's observations. Only the local coordinator aggregates work or live tool status.

### Updating Atelier

`service.update` requires the stable `host_id` observed before dispatch. The target checks the managed service PID and uses its own mise configuration. It accepts no installer path, package name or channel from the caller. The update waits for other changes to finish and reserves job admission through completion. Log viewers do not hold this reservation.

Linux saves the expected Core version before requesting a managed restart. The replacement checks the selected installation and its own build alongside the normal instance and PID checks. On Mac the app waits for idle jobs, so the job ends after verifying the installed cask, signed helper report and bundled Core stamp. The CLI then checks the running app and server independently.

`atelier fleet update` reads `fleet.list` from a local socket and submits a separate job directly to each eligible server. It waits for peers before updating the coordinator. A parent job on the coordinator would block its own update. Only individual targets own durable jobs. An interrupted CLI never resumes dispatch.

### One-time tool changes

`fleet.tools.preview` retains at most 64 immutable previews for ten minutes in the coordinator process. `fleet.tools.upgrade` consumes one ID and durably records the entire selection before dispatch. It rechecks discovery, identity, compatibility, permissions and global tool state. A guard binds the requests, installed versions and allowed upgrades to the target host and instance. The target verifies that guard again in its exclusive mise job before invoking mise. No selected request is overridden.

The coordinator checkpoints unknown acceptance before each send, then a confirmed target job ID and observed structured effects as they arrive. Reopen the same job after a disconnect. A restart never resumes dispatch. `fleet.tools.recover` uses saved host identities and job IDs for fresh reads of unresolved jobs. It leaves the original history intact. See the [fixture walkthrough](jobs.md#fleet-upgrades).

## Transport & trust

The same JSON-RPC registry serves both listeners. Admission depends on the connection.

- **Local (`peer_credentials`).** `server.sock` (mode `0600`) checks kernel peer credentials against the server user's UID. A process on the same machine must use this socket. Calling its own tailnet address would bypass the UID check, so the server rejects itself by address and node ID.
- **Tailnet (`tailscale_owner`).** The server binds plain HTTP on TCP `8443` only at its Tailscale addresses. WireGuard encrypts traffic. The server checks current Tailscale status and `tailscale whois` on the remote address. A personal peer must match the owner's login and numeric user ID. Connections are bound to both stable node IDs, the owner and the original admission. The server rechecks them before dispatch and before sending protected replies, help or events. Retagging or changing identities requires a fresh connection even if a new grant applies. Shared-in nodes and unrelated users are refused. Tagged nodes require an explicit grant below. If identity is unavailable, access fails closed.

The foreground development server uses `server run --local-only` with a private socket and temporary home. It omits both the tailnet listener and fleet discovery. The debug app connects to that socket through `ATELIER_SOCKET`. The app's separate single-instance socket accepts only diagnostic reports and quit coordination. A signed helper at the original bundle path also handles restart during upgrades.

The direct listener avoids a proxy trust problem. Sandboxed Tailscale Serve on macOS cannot reach Atelier's socket, and a local process could forge identity headers on a loopback proxy. Atelier ignores identity headers, checks `Host` against its MagicDNS names and bound addresses, and rejects browser requests carrying `Origin` or `Sec-Fetch-Site` to guard against DNS rebinding.

**A personal peer or configured manager can make changes**, including rebooting a machine with [OS permissions](setup.md#os-updates-over-the-api). Method safety labels describe effects and grant no permissions.

- Only local callers can use `fleet.call`, so a peer cannot relay requests through another server.
- Only a WebSocket on `server.sock` can call `provider.register`. Each method declares `access` independently of `safety`. The server checks `local_only` (server.sock) or `admitted` (including trusted peers) in discovery and again before forwarding. A relay arrives as a peer. The provider receives the method and parameters without the caller's identity.

### Restricted development VM

The server reads `~/.config/atelier/fleet.json` on each machine. Use the stable node IDs from `tailscale status --json` and the personal manager’s numeric user ID and login. Names and reported roles grant no access. The server accepts a regular file up to 16 KiB owned by the server user, without group or other write permission. Use mode `0600`. Symlinks are refused. Missing, malformed or duplicate fields cannot add trust. If access fails, check file ownership, mode, both node IDs and the exact VM tag on the receiving machine. Reconnect after correcting a grant.

On the personal manager, include this VM in discovery, including when asleep.

```json
{"vm_node_id":"nVM","vm_tag":"tag:dev-vm","manage":true}
```

On the VM, admit only the named personal identity for remote management. Both sides require the VM’s exact single tag and stable ID. Management uses the existing peer methods and local-only restrictions.

```json
{"vm_node_id":"nVM","vm_tag":"tag:dev-vm","manager_node_id":"nPersonal","manager_user_id":123,"manager_login":"me@example.com"}
```

This gives the VM no return access. On a receiving Mac, opt in independently. Include `"manage":true` too if the Mac also manages that VM.

```json
{"vm_node_id":"nVM","vm_tag":"tag:dev-vm","allow_notify":true}
```

The VM can discover the API revision and the admitted `mac.notify` provider method. It must declare a compatible revision to dispatch. The Mac app and Notification Center still decide delivery. The default in `listeners[].admission` describes the listener. Check `you.admission` in a full status for the actual grant. Tagged VMs have no personal owner access. Grant checks verify current identities on each request and before delivering RPC results and subscription events. Removing the grant revokes existing sessions. A reply lost after dispatch leaves acceptance uncertain. No network policy or VM provisioning is changed.

### Mac helper trust

The bundled core uses the same private helper for local recovery and for the read-only `host.mac_version` report. It asks `codesign` about its own PID and verifies that running process against the Developer ID Application requirement for `com.elevenideas.Atelier.core` and the reported team. It remembers this verified team across bundle upgrades. A failed check leaves the helper unavailable until a later attempt succeeds.

Each launch checks the installed helper against that team's Developer ID and `com.elevenideas.Atelier.cli`. As in the app's update handoff, the core starts the helper suspended and checks the child PID against the same requirement before resuming it. A replacement during launch must pass in its own right. The core kills and reaps a refused child. This trusts releases signed by the same team across versions, including downgrades. It assumes the OS and the user's process control are trusted. A local actor able to signal or debug the suspended child is outside this boundary.

## CLI migration on API revision 9

These CLI changes use the existing revision 9 wire contract. Update scripts when replacing the CLI. Keep the same explicit server selection throughout a workflow.

| Before | Now | Why |
| --- | --- | --- |
| `atelier -S mini api list --json` returned an array of summaries. A script needed `api describe` for each schema. | Read `.methods[]` in the same command's result. For example, use `jq '.methods[].name'`. | One `help.all` reply includes availability, schemas, examples and `error_codes[]`. Use `api describe METHOD` for a smaller single-method reply. |
| On a notification-only VM, text `status` displayed PID 0 and an empty host ID. | `atelier -S mini status` shows the available revision range and points to `atelier -S mini api list`. | Missing identity stays unavailable. Verify the destination separately. |
| `atelier fleet tools upgrade hosts=dev tools=node` previewed, while `upgrade confirm=ID` changed machines. | Run `atelier -S local fleet tools preview hosts=dev tools=node`, review the selection, then use `atelier -S local fleet tools upgrade confirm=ID` once. | Each command now matches one RPC and completes only its own parameters. An omitted or empty confirmation fails before contacting a server. |
| `atelier tools upgrade guard=` could silently run an unguarded upgrade. | Use `atelier tools upgrade tools=node` for an ordinary change. For a guarded selection start with `fleet tools preview`. | Only the coordinator computes the `mise.upgrade` guard. Manual commands reject it before dispatch. Updated servers reject an explicit empty RPC guard with `bad_request` before job creation. Earlier revision 9 builds treat it as unguarded. Never send an empty guard, including through `api call`. |
| `atelier fleet call ws1 service.repair '{"name":"t3"}'` required a separate wait and JSON. | After checking the peer identity, `atelier -S ws1 service repair name=t3` waits by default. For the original relay semantics use `atelier -S local api call fleet.call '{"host":"ws1","method":"service.repair","params":{"name":"t3"}}'`. | Direct control uses one command. The local relay retains its membership checks and returns on acceptance. Never switch routes to recover a job. |
| Standalone `job wait` used 10m while RPC used 30s. Even text waits printed JSON, with a CLI-only `target` on expiry. | Both now default to 30s when omitted. An empty timeout fails with `bad_request`. Use `atelier -S ws1 job wait job_id=ID timeout=10m --json` for the old duration and structured output. Save the selector alongside the accepted IDs. | Text shows the same host, job and effects as `job get`. JSON preserves the RPC result even when `done=false` (exit 10). Automatic waits for changes keep their own deadlines. |

## Migrating to API revision 9

Upgrade the CLI, server and Mac app together. Revision 9 replaces the old fleet.status host filter with the hosts array shared by all fleet reads. Revision 8 introduced the `job` namespace and `job_id`. Older clients must upgrade before starting changes. Registration rejects the entire namespace if any method lacks a valid access declaration. Before registering on each new connection, Atelier.app checks revision compatibility and verifies that `help.method` for `provider.register` requires access and supports both values. Older servers must be restarted with the new core before Mac actions become available. The app cannot infer idleness from an unreadable job list. See [revision 7 migration](setup.md#upgrade-a-revision-7-server).

For fast cached fleet reads, `server.ping` reports host and instance IDs and both API revisions without polling capabilities. The CLI checks the live method schema before selecting a subset. `server.status` reports both `api_revision` and `api_min_revision` as 9. Revision 6 changed managed tool selection and upgrade results. Servers advertising `mac_version` provide `host.mac_version` for the installed and running Mac builds, including pending updates. The native helper keeps permissions, configuration details and lifecycle actions local. The minimum is the oldest contract this server promises to honor. It does not gate connections. Clients can still talk to older peers using each peer's reported revision and capabilities.

Independent clients should check `server.status` and select a supported revision they implement. Send exactly one `Atelier-API-Revision: 9` header on each `POST /rpc` or the `GET /ws` handshake to start a job with `fleet.tools.upgrade`, `service.restart`, `service.repair`, `service.update`, `mise.upgrade`, `os.update`, `os.switch`, `os.rollback` or `os.reboot`. The WebSocket declaration covers that session. The CLI supplies the header automatically. A missing, malformed, repeated or unsupported revision returns `not_supported` before dispatch. The header declares compatibility and grants no permissions.

Reads and discovery remain available without a declaration. Send the same header on `GET /api/help` or `GET /llms.txt` to see availability for that revision. Otherwise affected methods report `unavailable_reason=incompatible_revision`. For a change through `fleet.call`, the local server checks the original caller before invoking itself or contacting a peer. It also checks the peer's revision and identity before sending a change under its own revision.

- **Managed tools.** Omit `tools` for all global requests. An empty array is invalid. A version selector such as `node@22` matches the configured request and never overrides it. Check the advertised upgrade result schema before acting.
- **Clients.** On older peers, `available` only reports capability. From revision 5 it accounts for the caller and transport too. Check `unavailable_reason` and query discovery over the transport you plan to use. Follow the method's schema for string choices (`enum`), inclusive integer bounds (`minimum`, `maximum`) and mutually exclusive arguments (`oneOf` requires exactly one of the listed fields).
- **Providers.** Include a `result_schema` with an explicit top-level `type` for every method in `provider.register`. Check example results and successful replies against it before upgrading. When declaring `oneOf`, have each branch require one distinct optional property. Older servers may reject these new schema keywords.

## Jobs and recovery

A job belongs to the host that accepted it. The server records acceptance before starting work and returns the running snapshot. The CLI normally waits and can return immediately with `--no-wait`. After a disconnect, it checks the same target and stable host identity before retrying reads. The first request is never replayed. If its reply is lost, recent jobs and current state can inform an investigation but cannot identify that request.

The server holds an exclusive lock on `jobs.json.lock` from restoration through worker shutdown, even when another socket is selected. Unreadable history blocks changes and `job.list` while leaving diagnostic reads available. See [history recovery](setup.md#recover-private-job-history). The server keeps private `jobs.json` beside `host_id`, replacing and syncing it on acceptance, before a requested restart, at completion and during eviction. It stores at most 200 finished changes for up to 24 hours. Only explicit structured results survive. Subprocess diagnostics, logs, progress and service log streams stay in memory.

A lost `fleet.call` reply names the destination even when the relay's own reply was lost. If the relay shuts down after connecting to the peer but before receiving its reply, acceptance is unknown. Only a verified peer identity may be reported as the destination's `host_id`. Use the same relay for follow-up reads.

The CLI allows up to two minutes per outage, or 15 minutes when an OS command requests a reboot, within the original wait. A status probe alone does not reset the budget. Log followers have no overall deadline and allow two minutes per outage. They can reconnect after the documented slow-consumer overflow and report gaps from retained line numbers.

A change interrupted by server shutdown has an unknown outcome. The worker may return a cancellation error or finish after the server stops. Neither proves the outcome. While it owns history, the server saves the same verdict it reports to waiters and subscribers, including any safe partial results. Shutdown does not undo a completion already decided. A worker that outlives the history lock cannot change the replacement's record.

While restart verification is pending, shutdown leaves the saved job running and sends no terminal event. The old server reports progress after 30 seconds of waiting for reboot. The verification deadline (`verify_by`) is 15 minutes from the reboot checkpoint or two minutes from the managed restart checkpoint. Later observations cannot prove the requested change. After acquiring the socket and before serving calls, the replacement resolves interrupted records once. A new managed server must have a different instance ID and its service manager must name this process. A reboot needs a changed Linux boot ID. For a deployment it also needs the full digest and, where relevant, the intended channel. The original job carries that evidence. An observed mismatch fails, insufficient evidence leaves the outcome unknown. No work resumes. See the [recovery walkthrough](jobs.md).

## CLI design

Start server-backed capabilities as RPC methods reachable through `atelier api call`. Keep flag parsing and terminal output in the CLI. A dedicated subcommand should meet at least one of these criteria.

- People run it frequently by hand.
- It needs controls for streaming or waiting, such as `-f` or `job wait`.
- It must work locally without a running server.

Use the registry for validation, schemas and discovery. Reject unknown fields. Clients should check the target's API revision and live capabilities, use `host_id` for persistent identity and `instance_id` to detect server restarts. Choose one server in order of precedence with `-S`/`--server`, `ATELIER_SERVER`, then `local`. A connection failure must never redirect a command to a different server. Keep automation predictable with JSON results or NDJSON streams where supported, stable error codes and bounded waits for long-running operations.

For ordinary RPC commands such as `service restart name=rex`, select methods explicitly. Derive offline help and completion from their registry definitions. Use exact `snake_case` keys with `key=value`, splitting at the first `=`. Quote strings in the shell, use `true` or `false` for booleans and repeat a key only for array elements. Keep complex input in `api call`. Reserve flags for CLI behavior such as `-f` to follow a log. Check the selected server's API revision and `help.method` over the dispatch transport before acting.

See the [generated API and CLI reference](reference.md) for this checkout. Run `atelier api describe METHOD` to check what a particular server supports.
