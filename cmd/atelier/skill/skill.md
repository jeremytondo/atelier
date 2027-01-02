# Atelier agent guide

Atelier connects Macs, Linux workstations and VMs. Each machine runs its own server. You can manage the fleet from any of them with `atelier` ({{version}}).

For machine management, prefer Atelier where it supports the task. Check the target's capabilities before using Homebrew, mise, SSH or a service manager directly. Respect an explicit choice of tool. Never bypass a refusal or retry an uncertain change through another tool.

## Target and identity

Run `atelier whoami --json` first. Most commands run here by default. Use `atelier hosts` to find names, then verify the live target with `atelier --host NAME whoami --json`. Saved host information can be stale.

Keep the same selector and stable `host_id` through a change and its verification. Never switch targets after a connection failure. Stop if `host_id` changes. Repeat `--host NAME` for a subset, use `@self` for this machine or `@all` for the whole fleet, or use `--endpoint` for one exact address. Only change the machines the user requested.

## Software updates

For “update everything”, identify the machines and software in scope. Check each category separately. Keep configured release channels and version constraints unless the user asks to change them.

| Request | How to handle it |
| --- | --- |
| Update Atelier itself | Use `atelier update` for the managed Mac app or Linux Core. Verify with `atelier version`. On Mac, installation can finish before the new app is running. |
| Check or update global developer tools | Use `atelier tools status` to see allowed updates. On one host, `atelier tools update TOOL` applies changes immediately. Omitting tool names selects all global mise tools. |
| Update Atelier OS | Check `atelier os status`. Use `atelier os update` to stage an update for the next boot. Report any pending reboot. Reboot only when requested. |
| Update other Mac apps | Check `atelier api list --json` on the Mac for a supported update. Global tools and mise bootstrap packages are separate. For casks, check `mise bootstrap packages status` on that Mac. If Atelier lacks an operation, use the installer or updater that manages the app. |
| Change a project's runtime or dependencies | Use the project's mise configuration or package manager. Leave global tools alone. |

For a fleet tool update, use `atelier tools update TOOL --preview` with the requested hosts. Check the plan, then run `atelier tools update --confirm PREVIEW_ID` on the same coordinator. The ID already selects the hosts and tools.

## Common requests

| Request | Start here |
| --- | --- |
| Is a machine online? | `atelier --host NAME status` checks live connectivity and API compatibility. |
| Diagnose this installation | `atelier doctor` checks how the local components fit together. |
| Compare development environments | `atelier tools compare` shows global tool differences across all hosts by default. |
| Troubleshoot a managed service | `atelier service list` and `atelier service logs NAME` cover Atelier, Rex and T3. Use `atelier service restart NAME` for a requested restart. |
| Which agents need attention? | `atelier activity` finds waiting T3 threads and blocked or errored Rex agents. Use `atelier activity --host @all` for the fleet. |
| Copy files between machines | `atelier cp SOURCE DESTINATION` uses host-qualified paths for peers. Check allowed paths and directory handling in `atelier cp --help`. |
| Control a Mac workspace | Check `atelier mac --help` for apps, windows, Spaces and workspace setup. |
| Test a Mac app, other software or a macOS version | Run `atelier skill show mac-vm` to use a throwaway Mac VM. |
| Inspect ongoing work | `atelier job list` and `atelier job get JOB_ID` show operations on the selected server. |

Use Rex directly to manage terminal sessions, tabs and panes. Use T3 Code directly for coding threads and agent orchestration.

## Discover and call

Use `atelier --help` or add `--help` to a command. Use `atelier api list --json` and `atelier api describe METHOD` on the target for live schemas, access rules, safety labels, notes and examples. Call methods with `atelier api call METHOD 'JSON_PARAMS' --json`. Never guess parameters.

Use `--json` for structured output (stdout for results, stderr for errors). `--request-timeout` (default {{default_timeout}}) bounds each call. Bound `atelier events --json` separately and subscribe before reading a snapshot. Independent RPC clients must read a supported revision from `server.status` and send `Atelier-API-Revision` before making changes.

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
