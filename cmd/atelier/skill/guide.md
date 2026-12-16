# Atelier agent guide

This guide ships with `atelier` ({{version}}). Use the selected server's live API to discover what it supports. Make changes only when the user asks for them.

## Verify the target

Run `atelier whoami --json` first. Commands run here by default. Use `--host NAME`, repeat for a subset, or use `@all` or `@self`. Use `atelier hosts` for saved information and `atelier status` for live checks. Use `--endpoint` for one exact address. Unset ATELIER_SERVER and ATELIER_HOST. Keep the same target throughout the task, even after a connection failure.

```sh
atelier --host @self fleet list --json
atelier --host ws1 whoami --json
atelier --host ws1 status --json
```

Check the host name, stable `host_id` and caller admission in `you`. Save the selector and host ID before a change. A new `instance_id` means the server restarted. Stop if the host ID changes. Fleet snapshots can be stale. Verify the peer directly before acting.

A notification-only VM cannot use `whoami` on the receiving Mac. Verify the destination independently and use `api list` to check whether `mac.notify` is available. A manager grant gives the VM no return access.

## Discover and call methods

```sh
atelier --host ws1 api list --json
atelier --host ws1 api describe service.list
atelier --host ws1 api call service.list '{}'
```

`api list --json` returns the `help.all` object. Find the method in `methods[]` and check `available`, `unavailable_reason`, `access`, `safety`, schemas and examples. Use `atelier api describe METHOD` for one method. Never guess parameters. Local-only calls require the destination's own socket. Mac actions depend on a live provider registered through `provider.register`.

Use `--help` for dedicated commands. Pass exact `key=value` arguments and repeat keys only for arrays. Use `api call` for nested JSON, with inline input, `@file` or `-` for stdin. It returns the RPC result as JSON. The CLI supplies the API revision. Independent clients must choose a supported revision from `server.status` and declare it with `Atelier-API-Revision` on the POST or WebSocket handshake before starting changes.

For automation, use `--json` on commands that support it. Parse stdout for results and stderr for errors. `--timeout` (default {{default_timeout}}) bounds each connection and call. Bound long-running streams separately. `atelier events --json` streams one JSON object per line. Subscribe before reading a snapshot and refresh it after a sequence gap or disconnect.

## Before making changes

- **Fleet.** Copy exact host names from `fleet list`. Repeat `hosts=` for a subset. Omission selects all. Check every result, including unavailable, stale or truncated rows. Use `-S` for direct calls. When membership checks through a relay are required, use `atelier --host @self api call fleet.call` and keep that relay for follow-up reads.
- **Updates.** Use `atelier update` for the selected server and `atelier --host @self fleet update` only for an authorized group. Each host follows its own channel. On Mac, installation can finish before activation. Check `atelier version --json` and `host.mac_version` on the original host for pending changes.
- **Tools.** Preview with `atelier tools status` (`mise.status`). Use `bump=true` on upgrade only with approval to rewrite configured requests. Leave upgrade guards to the fleet coordinator.
- **Services.** Inspect `atelier service list --json`. Missing version comparisons mean unknown. Repairing T3 interrupts running threads. Check `t3.threads` first. Open returned links in T3 Code for messages. Use `rex.sessions` to find terminal IDs before any requested focus change.
- **OS.** Check `atelier os status --json` before staging a change. Reboot only with approval. If the local server is unavailable, `atelier --host @self os status --direct` can inspect bootc. Direct changes bypass job tracking.
- **Mac.** Read `atelier mac window list --json` immediately before focusing a window. Pass the listed pair, for example `slot=2 id=42`. Re-list after a stale guard or partial result. Desktop deletion requires the current Desktop's ID. Check actual state before acting again.

### One-time fleet tool upgrade

Preview on the local coordinator. Review each host ID, eligibility, configured request, installed version and allowed upgrade. Confirm that exact selection once. In this example, an offline `sleep` gets no deferred upgrade.

```sh
atelier --host @self fleet tools preview hosts=dev hosts=sleep tools=node tools=go --json
atelier --host @self api describe fleet.tools.upgrade
# After approval, replace the example ID with the exact returned preview_id.
atelier --host @self fleet tools upgrade confirm=preview_ABC --no-wait --json
# Replace job_01J below with the accepted coordinator job_id.
atelier --host @self job wait job_id=job_01J timeout=16m --json
atelier --host @self job get job_id=job_01J --json
atelier --host @self fleet tools recover job_id=job_01J --json
```

Inspect every `result.targets` row even when the wait fails. A skipped host can yield exit 8 despite another host succeeding. After the coordinator job ends, recovery retries reads for confirmed jobs. For peer reads use the saved endpoint and verify the host ID. For self keep the coordinator selector. Stop on missing identity or unknown acceptance.

## Jobs and recovery

A job submission through `api call` returns on acceptance. Dedicated change commands generally wait. Use `--no-wait --json` where supported to save the accepted `job_id` immediately. Interrupting a wait leaves the job running.

**Known job.** Check the saved host ID, then read the original job. For example, with the confirmed ID in `$id` on a direct connection:

```sh
atelier --host ws1 job get job_id="$id" --json
atelier --host ws1 job wait job_id="$id" timeout=15m --json
```

Inspect `state`, `result`, `verification` and `error` together. A wait can expire with `done=false`. Failed or canceled jobs may have partial effects. Verify a reboot with a changed boot ID and a deployment with the full digest and requested channel. A managed restart needs a new instance confirmed by the service manager. Missing evidence leaves the outcome unknown. Request cancellation only if asked. Only `state=canceled` confirms cancellation.

**Lost reply.** Never replay a change automatically. With unknown acceptance, inspect `job list` and current state on the original target. Similar jobs cannot identify the request. For a relayed change keep the original destination and relay. Report uncertainty even if history is empty.

| Exit | Job state | What to do |
| --- | --- | --- |
{{job_exit_codes}}

## Errors and exit codes

Branch on the exit code and `error.data.code`. Check `error.data.field` for invalid arguments. Treat a timeout or invalid reply after dispatch as a possible change.

| Exit | `error.data.code` | What to do |
| --- | --- | --- |
{{exit_codes}}

For local diagnostics use `atelier --host @self server status --json` and `atelier --host @self doctor`. After upgrading the CLI, run `atelier --host @self skill show` for the matching guide.
