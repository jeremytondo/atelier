# Atelier agent guide

This guide ships with `atelier` ({{version}}).

## Target and identity

Run `atelier whoami --json` first. Commands run here by default; use `--host NAME` (repeat for a subset, or `@self` / `@all`) or `--endpoint` for one exact address. Save the selector and stable `host_id` before a change, never switch targets after a connection failure, and stop if `host_id` changes. Fleet snapshots (`atelier hosts`) can be stale; verify the target directly before acting.

## Discover and call

Use `atelier --help` and `atelier COMMAND --help` for dedicated commands. Use `atelier api list --json` and `atelier api describe METHOD` for live schemas, access rules, safety labels, notes and examples. Never guess parameters.

Use `--json` for structured output (stdout for results, stderr for errors). `--request-timeout` (default {{default_timeout}}) bounds each call. Bound `atelier events --json` separately and subscribe before reading a snapshot. Independent RPC clients must read a supported revision from `server.status` and send `Atelier-API-Revision` before making changes.

## Mac app testing

To run your own builds, other software or a specific macOS version, use a throwaway VM you fully control. Run `atelier skill show mac-vm`. Prefer this path unless the task needs a stapled release build tested with verified signatures and owner-approved permissions.

For that stricter signed Mac app testing from Linux or macOS, run `atelier skill show mac-test` to select a host, run native commands and Peekaboo in a disposable guest and collect evidence. Operators preparing or refreshing a base should read `atelier skill show mac-test-setup`.

## Jobs and recovery

Never replay a mutating call automatically after a lost reply or timeout. Keep the original target and route, confirm the same `host_id`, then inspect `job get`, `job wait`, `job list` and live state before acting again. Use `--no-wait --json` where supported to record `job_id` immediately; interrupting a wait leaves the job running.

| Exit | Job state | What to do |
| --- | --- | --- |
{{job_exit_codes}}

## Errors and exit codes

Branch on the exit code and `error.data.code` (`error.data.field` for invalid arguments).

| Exit | `error.data.code` | What to do |
| --- | --- | --- |
{{exit_codes}}
