# Atelier agent guide

This guide comes from the `atelier` binary ({{version}}), so it always matches the CLI you're running. Atelier manages the machines of a development environment: Linux workstations and VMs, and Macs. Each runs an Atelier server with a self-describing JSON-RPC API, and the `atelier` CLI talks to it.

## Rules

- Never guess a method’s parameters. Check the method in `atelier api list --json` or run `atelier api describe <method>` on the selected server. Unknown fields are rejected.
- Add `--json` to every command whose output you parse. Results go to standard output; errors go to standard error. Commands whose output is only plain text, such as `atelier skill show`, refuse `--json` with `bad_request` (exit 2).
- Branch on the exit code or `error.data.code`, never on message text.
- With `--json`, commands never prompt for input. `--timeout` (default `{{default_timeout}}`) bounds connecting and each call.
- Check a method's `safety` before calling it. `read_only` methods change nothing; `mutating` ones change the machine, so call them only when the user asked for that change.

## Choose one server

A host is a machine. The same `atelier` binary runs as the Atelier CLI and the Atelier server. Use `-S` or `--server` before or after the subcommand. The flag wins over `$ATELIER_SERVER`. A blank flag value is an error. With neither set, the CLI uses `local`. A failed connection never falls back to local. Use `fleet` to work across machines.

| Target | Means |
| --- | --- |
| `local` | This machine's server, over its local socket |
| `ws1` | The tailnet machine `ws1`, whose server listens on the tailnet at `http://ws1.<tailnet>.ts.net:8443` (plain HTTP, which WireGuard encrypts). A short name is expanded to the machine's MagicDNS name with this machine's `tailscale status`; if Tailscale's status can't be read, pass the full `ws1.<tailnet>.ts.net`. A name with dots, or a tailnet IP address, is used as is |
| `http://ws1.example.ts.net:8443` | That URL, as is |
| `unix:///path/to/server.sock` | The server listening on that socket |

`setup`, `server`, `doctor` and `skill` work on this machine only. They reject any selection other than `local` with `bad_request` (2). Use `-S local` to override a configured peer.

`atelier version --json` reports the invoking CLI in `atelier_version`, `commit` and `dirty`. Check `target`, `host_id` and the selected machine's `server`, `os_image_version` and `mac`. Compare API compatibility and the core bundled with the installed app. Mac and core releases have independent numbers. Local reports keep available facts when the server or app is down. Remote version requires a server response.

`atelier -S local doctor --json` returns checks on stdout even when problems cause exit 1. On Mac it includes app permissions, configuration, provider registration and updates. For local recovery, `atelier mac quit` and `atelier mac restart` work offline. Restart leaves a closed or already quitting app closed. Use `atelier server stop`, `atelier server start` or `atelier server restart` for the service. Wait for active operations to finish before restarting the server. These commands reject remote targets.

## Orient first

```sh
atelier whoami --json                # configured server or local
atelier -S local whoami --json       # this machine
atelier -S ws1 whoami --json         # a peer
atelier whoami --server ws1 --json   # the same peer
```

`whoami` returns the machine's `host` name, its stable `host_id`, its `role` (`workstation`, `vm` or `mac`—distinct from `atelier setup`'s dotfiles role, which is `desktop` on macOS and `workstation` on all Linux machines including VMs), its `capabilities`, and `you`: how the server admitted you. Check it before acting, so you never act on the wrong machine. `atelier status --json` adds versions, `api_revision`, `instance_id` (which changes when the server restarts) and listeners.

## Discover and call the API

```sh
atelier -S ws1 api list --json                            # help.all over POST /rpc
atelier -S ws1 api describe service.restart --json        # help.method for one action
atelier api describe host.status                          # params and result schemas, notes, examples
atelier api call host.status                              # no params sends {}
atelier api call help.method '{"method": "host.status"}'  # inline JSON params
atelier api call help.method @params.json                 # params from a file
echo '{"method": "host.status"}' | atelier api call help.method -   # params from standard input
```

`api list --json` returns the complete `help.all` object. Inspect `methods[]` for `name`, `available`, `access`, `safety`, `params` and `result`. Use `error_codes[]` to interpret failures. Check the same target and transport you will use to act.

`api call` prints the method's `result` as JSON: indented on a terminal, on a single line when piped. Params are always a JSON object with `snake_case` fields. On API revision 5 and newer, `available` reports whether you can dispatch over POST /rpc. Check `unavailable_reason` for `local_only` (use the server's own socket), `websocket_required` (use GET /ws or `atelier events` for subscriptions), `incompatible_revision` or `capability_unavailable`. Over a WebSocket, `help.all` and `help.method` evaluate that session. Safety describes effects. Runtime checks such as Mac Accessibility permission can still fail.

## The whole fleet

The fleet is the selected server’s host and its peers on the tailnet. The server keeps a live snapshot of each member. Use the local socket for activity, drift, tool previews, confirmation, recovery and relay calls. You can read list and status on an admitted peer.

```sh
atelier -S local fleet list --json                    # members, and whether the server is connected: online, connecting, offline or unreachable
atelier -S local fleet activity hosts=ws1 hosts=mini --json # waiting work first. Inspect peers[].rex.state and peers[].t3.state.
atelier -S local fleet drift hosts=mini hosts=ws1 tools=node --json # check peers[].mise.state and tools
atelier -S local fleet status --json                  # every member's cached snapshot: host_id, instance_id, capabilities, host_status, services, last_event
atelier -S local fleet status hosts=ws1 hosts=mini --json    # only these members
atelier -S ws1 whoami --json                 # compare host_id with the selected row
atelier -S ws1 api call host.status --json   # read the verified peer directly
```

Open a returned T3 `link` in T3 Code. To focus a Rex terminal explicitly, use `atelier -S local api call fleet.call '{"host":"ws1","method":"rex.focus","params":{"session":"session:…","block":"block:…"}}'` with the exact host and IDs from `work`. Activity never moves focus. A source marked `truncated` or anything other than `ok` has incomplete coverage.

Copy the exact, case-sensitive `host` from `fleet list --json`. Use repeated `hosts=` on fleet reads, or a `hosts` array in RPC. Omit for all. Each unknown name has an `unknown` row. When discovery fails, even an unknown name carries `discovery_stale`. Check again after discovery recovers. Duplicate, ambiguous and empty selections fail. The boolean `self: true` marks the selected server, listed once at endpoint `local`. Select it by its displayed `host` too. `offline` means discovery reports sleep, `unreachable` means the server did not answer. Missing `host_id` means unknown identity. Treat offline or `discovery_stale` snapshots as historical even if `last_seen` is recent. Subscribe with `atelier events --topic 'fleet.*' --json` before loading `fleet status`. Apply added, updated and removed snapshots in order. A replacement starts fresh. For one machine, use its verified endpoint with `-S`. Keep `-S local` for self on the local coordinator.

If a workflow requires the coordinator to verify fleet membership and relay the call, use `atelier -S local api call fleet.call '{"host":"ws1","method":"host.status"}'`. Only local callers can relay. Stale and ambiguous membership are refused. Relayed job submissions return on acceptance.

`fleet drift` compares cached online running versions and channels separately. In the `fleet status` table a tie marks every observed value with ≠. Only the joint leaders show `tie`. Less frequent values show `differs` with no single common version. Missing or stale observations do not count. The most frequent value is descriptive. Live global mise reads show each configured request, installed version and optional allowed upgrade. Different pins can both be current. No change is made.

Activity, drift, preview and recovery each allow eight seconds across all live reads. A cold mise read may need up to 15 seconds. Check each row even on exit 0. Timed-out preview targets receive no upgrade. A fresh preview can check them again.

Each snapshot's `services` is what that machine's `service.list` says of its services' versions (see Services), so `fleet status` shows every machine's Atelier server, OS, Rex and T3 versions and channels, what needs a restart, repair or update, and marks with `≠` a running version or channel that differs from the rest of the fleet. An offline machine's needs aren't shown, and it isn't compared. With approval, `atelier -S ws1 service repair name=t3` waits for the repair on the verified peer.

For a configured tagged VM, check `atelier -S local fleet list hosts=dev --json` on the manager and `atelier -S dev api call host.status`. Check identity before a change. A manager grant gives the VM no return access. A Mac can independently allow that VM’s stable node ID and exact tag in `~/.config/atelier/fleet.json` (see docs/architecture.md). From the VM use `atelier -S mini api list`, then `atelier -S mini mac notify title=Done`. The restricted view exposes protocol revision, help and the live notification action alone. It cannot use `whoami`. Verify the endpoint independently. Check `delivered` and any `reason` in the reply. This grant requires a compatible revision header for `mac.notify` too.

### Update Atelier

Use `atelier update` for the selected server or `atelier -S ws1 update --json` for a peer. Verify the target with `whoami` first. With approval to update multiple machines, use `atelier -S local fleet update hosts=mini hosts=ws1 --json`. Omitting `hosts` includes the entire fleet. Each machine keeps its own channel. Older servers without `service.update` need an initial local upgrade.

Check each row's `status`, `host_id` and `job.job_id`. Only `updated` and `unchanged` confirm activation. A pending Mac may still switch when work finishes. Check `host.mac_version` and `server.status` on the original target. A single-machine `--no-wait` returns the accepted job directly. Mac job completion confirms installation only. Never replay an uncertain request.

### One-time fleet tool upgrade

Use the local coordinator. Start with a read-only preview. A named subset uses repeated `hosts=` and `tools=` keys, or arrays in RPC. Omit both for the whole fleet and all global mise requests.

```sh
atelier -S local fleet tools preview hosts=dev hosts=sleep tools=node tools=go --json
atelier -S local api describe fleet.tools.upgrade
# After approval, replace the example ID with the exact returned preview_id.
atelier -S local fleet tools upgrade confirm=preview_ABC --no-wait --json
# Replace job_01J below with the accepted coordinator job_id.
atelier -S local job wait job_id=job_01J timeout=16m --json
atelier -S local job get job_id=job_01J --json
atelier -S local fleet tools recover job_id=job_01J --json
```

Check each target's `host_id`, eligibility, reason, installed version, request and allowed update. If only dev is eligible and sleep is offline, expect a skipped row for sleep and exit 8 from the wait even when dev succeeds. Confirm once within ten minutes on the same coordinator. Without `--no-wait` the CLI waits. A completed fleet upgrade or recovery exits 0 for success including unchanged tools, 8 for failures or skipped targets and 11 for uncertainty. Independent clients call `fleet.tools.preview`, then `fleet.tools.upgrade` with only `{"confirm":"preview_ABC"}` and the current revision header. All checks and sends after confirmation share a 30-second dispatch window. Missed targets remain `unsent` or `skipped`. A request already in flight may have unknown acceptance. The coordinator never queues a later send. A preview cannot promote a skipped target. There is no bump or rollback.

Keep the coordinator's `job_id`. A failed or unknown job may include verified changes. Check every `result.targets` row. `unsent` means no target acceptance, `acceptance_unknown` means the target may have started and no target job ID is confirmed. Never infer one from similar history or replay. After the coordinator job ends, for `accepted` or `wait_interrupted`, use `fleet.tools.recover` with the coordinator job ID to retry only known job reads. For a peer, use the saved `endpoint` as `TARGET`. For self, keep the coordinator selector. Compare `atelier -S TARGET status --json` with the recorded host ID before using `atelier -S TARGET job get job_id=TARGET_ID --json` and `atelier -S TARGET tools status --json`. Never substitute a short name for a missing endpoint. Stop on missing history or different identity. A sleeping machine gets no deferred change.

## Atelier OS

Use the same commands for a local or remote machine with the `os` capability. Both use the selected server's `os.*` methods. The server runs `sudo -n` and returns `refused` if it lacks privileges.

```sh
atelier os status --json                         # channel, booted, downloaded, staged, rollback, reboot_required
atelier -S ws1 os update --json                  # stage for the next boot
atelier -S ws1 os switch channel=dev --json      # stable, dev or a release such as v0.2.1
atelier -S ws1 os rollback reboot=false --json   # queue the previous version
atelier -S ws1 os reboot --json                  # request an immediate reboot
```

Only `status` is read-only. `update`, `switch` and `rollback` reboot only with `reboot=true`. Changes wait for the job and `--json` prints its `job.wait` reply with the same exit codes. A running job (10), a lost connection or a reboot log leaves the outcome uncertain. Never repeat a change on that evidence. Use `atelier -S ws1 job wait job_id="$id" timeout=24h` on the same server for deployments or `timeout=15m` for a plain reboot. Check the job’s `verification` evidence and compare with `atelier -S ws1 os status --json` after reboot.

If the local server is down or lacks permission, inspect this machine with `atelier -S local os status --direct --json`. Only an explicit `--direct` uses local bootc without a server. It rejects other targets, including peers selected by `ATELIER_SERVER`. Direct changes return the result without a job. Only interactive direct use without `--json` can prompt for sudo.

## Tools (mise)

Use `atelier tools` on a server with the `mise` capability. Omit the filter for all global tools or repeat `tools` for a selection. Every selector must match a global request. For example, `tools=node@20` requires a request of exactly `20`. A mismatch fails the entire selection with `not_found` before any changes. Upgrades stay within the configured requests by default.

```sh
atelier tools status --json                              # mise.status
atelier -S mini tools status tools=node bump=true        # preview a possible request change
atelier -S mini tools upgrade tools=node tools=go --json # mise.upgrade and job.wait
```

The RPC `guard` parameter is for the fleet coordinator. Use `fleet tools preview` to review a guarded change. Only use `bump=true` on an upgrade when you intend to rewrite requests. One upgrade runs at a time. The CLI waits up to 15 minutes and uses the exit codes of `job wait`. Even on failure, inspect `result` for verified `upgraded` and `unchanged` versions, `unverified` tools and `verification_error`. A missing `outdated` means unknown, while `[]` means no remaining updates were reported. After losing contact, use `job list`, `job wait` and `tools status` on the same server before another change.

## Services

The server manages three user services, `atelier`, `rex` and `t3` (systemd units on Linux, launchd agents on macOS; on a desktop Mac, Rex.app runs its own server, which isn't managed):

```sh
atelier service list --json                  # each one's state, active, pid and since, and its versions
atelier service restart name=rex --json      # restarts it, and waits for the job, as job wait does
atelier service repair name=t3 --json        # repairs T3's service, as t3 service status says to, and waits
atelier service logs name=t3 lines=100       # its latest lines
atelier -S ws1 service logs name=rex lines=20 -f --json  # follow as NDJSON
```

Use `key=value` for service parameters. The CLI splits at the first `=`, preserves quoted text, and expects `true` or `false` for booleans. Only arrays accept repeated keys. Use `-f` to follow logs. Interrupting the stream asks the server to stop it. Use `atelier service logs --help` offline or `atelier api describe service.logs` on your target to inspect the API. Before dispatch the CLI checks the selected server's API revision, availability and schema.

Invalid CLI arguments fail with `bad_request` (2). `service restart name=atelier` waits for a replacement managed instance on the same host. Use `--no-wait` to return on acceptance. It's refused (5) when that server doesn't run as the atelier service, and fails with `unavailable` (7), naming them, while other jobs run; wait for those, or pass `force=true` (`atelier service restart name=atelier force=true`) to cut them short.

Each service's `versions` sit beside its state: `running` (what runs now), `installed` (what a restart would start), `needs_restart` (they differ), `behind` (a newer version is out, from `mise outdated`, Linux only), `latest`, `checked_at` and `channel` (`stable`, `dev`, `preview`, `snapshot`, `nightly`, or `unknown`). A field that can't be known is left out rather than guessed, so a missing `needs_restart` or `behind` means unknown, not false. `rex` on macOS is `unsupported` as a service but still has versions. `t3` also has `verdict`, T3's own: `installed`, `not_installed`, `needs_repair` or `unknown`. `needs_repair` is fixed by `service repair name=t3`, which restarts T3's server and interrupts its running threads, so ask before running it. The server publishes the versions as a `service.versions` event whenever they change.

## Rex terminals

When the machine runs Rex (the `rex` capability), `atelier api call rex.sessions` lists its sessions, windows and terminal blocks, each terminal's title, cwd and `agent` (the OSC 7501 status its programs report: `blocked` means waiting for the user); `rex.status` sums it up. `rex.focus` (mutating) brings a window or block forward, by the IDs `rex.sessions` returns. Rex stays the terminal UI: don't use Atelier to type into terminals.

## T3 Code threads

When the machine runs T3 Code (the `t3` capability), `atelier api call t3.status` gives its version and URL and, once the user has saved Atelier's read-only T3 token, counts of projects and threads; `t3.projects` lists projects; `t3.threads` lists threads (`{"active_only":true}`, or `{"project":"<id or path>"}`) with status, model and a `t3-thread://` link, never messages. All are read-only: T3 Code stays the UI for agents, so open a thread's link to read or answer it. Without a token, `t3.status` says so in `listing`, and the others fail with `refused` (5).

## Mac actions

Start with `atelier -S mini whoami --json` and check `host_id` before selecting any window. Use only `atelier` for live actions, diagnostics and recovery. `atelier -S local doctor`, `version`, `mac quit` and `mac restart` work with the server down. Restart leaves a closed app closed. Open Atelier.app to reconnect and verify the provider with `mac window list`.

Use `atelier -S mini mac window list`, `atelier -S mini mac window focus slot=2 --json`, `atelier -S mini mac app open bundle_id=com.apple.Safari`, `atelier mac notify title=Done`, `atelier mac space list` or `atelier mac space focus desktop=1`. The selected Mac needs API revision 9 with Atelier.app connected. Check `atelier -S mini api list` for live methods and access. Run local-only actions on the Mac with `-S local`. Only providers register methods.

Use listed IDs to guard changes. After `mac window list`, pass both `slot=2 id=42` to `mac window focus`. A changed slot fails before focus changes. Use `mac window move offset=-1` to reorder and `mac window arrange --help` for the native layouts.

`mac space list` counts every Mission Control position, including full-screen and Split View. Only Desktops have a Desktop number. `mac space move from=1 to=3` reorders positions and `mac space shift offset=-1` moves the current Space. `mac desktop delete id=17` requires the current Desktop's listed ID. Windows go to the next Desktop or the previous one at the end. If `mac desktop create` returns `switched=false`, the new ID already exists. Inspect Spaces before continuing.

`mac quick-app list` shows configured references for `mac quick-app toggle app=Notes`. `mac config path`, `show` and `check` inspect the running app's configuration. Only the Mac's own socket accepts `mac config init` and `mac config reload`. An invalid check or a partial Desktop creation prints the result and exits 1, including with `--json`.

A stale window or Desktop ID, an attempt to delete a non-Desktop or the only Desktop, and a rejected configuration reload return `refused` (5) before the requested change. List the targets again or correct the configuration. A rejected reload keeps the previous settings in effect. A missing slot without an ID returns `not_found` (3).

If macOS cannot confirm a change or only part of a command took effect, the app can return `internal` (1) on standard error. For example, a Desktop switch may have completed before deletion stopped. Check the same Mac's current state before deciding what to do. Never replay the change automatically.

When the app is absent, `atelier mac` reports `not_supported` (4) and raw RPC reports `not_found` (3). A busy app or mid-call disconnect can return `unavailable` (7), and a late reply can return `timeout` (6). Check state before repeating any change.

If a provider returns a result that violates its advertised schema, the server reports `internal`. A mutating call may already have taken effect. Check the current state before retrying. For example, use `mac.window.list` to check which window has focus after a bad `mac.window.focus` reply.

## Errors and exit codes

A failed command exits non-zero and prints the error on standard error. With `--json`, the error is one line of JSON, the same shape as the API's errors:

```json
{"error":{"code":-32602,"message":"unknown field \"name\"; see `atelier api describe help.method`","data":{"code":"bad_request","field":"name"}}}
```

`error.data.code` says what went wrong, and `error.data.field` names the offending param when there is one. The exit code follows `error.data.code`:

| Exit | `error.data.code` | What to do |
| --- | --- | --- |
{{exit_codes}}

Errors that come from the CLI itself, such as invalid JSON params or a malformed `-S`, use `bad_request`. When the server can't be reached at all, the error is `unavailable`, or `timeout` if it didn't answer within `--timeout`. On this machine, `atelier server status --json` shows whether the server's service is installed and running, whether server.sock answers, and where it listens on the tailnet; `atelier server logs -n 100` shows its log.

## Live events

```sh
atelier events --json                              # every topic
atelier events --topic 'fleet.*' --topic job.event --json
```

`events --json` prints one JSON object per line (NDJSON) as each event arrives, flushed immediately: `{"subscription_id", "topic", "seq", "time", "data"}`. Topics are dotted names; a filter is a topic, a prefix ending in `.*`, or `*`. Fleet topics include `fleet.ready` and `fleet.peer.added`, `fleet.peer.updated`, `fleet.peer.removed` and `fleet.peer.restarted`. Other topics include `job.*`, `provider.*` and `service.versions`. Read live mise, service, Rex and T3 state with their methods. `seq` counts from 1, so a gap means events were missed. The command runs until interrupted (exit 0) or the server ends the stream (exit 7, `unavailable`, unless it closed normally). `--timeout` bounds only connecting and subscribing. Read it from a background process, or bound it with `timeout 30s atelier events --json`.

## Jobs and recovery

Start with `atelier -S ws1 status --json`. Save the target and its stable `host_id`. Check that `api_min_revision <= 9 <= api_revision` and inspect the method on that server before changing anything. Independent clients starting changes must send `Atelier-API-Revision: 9` on each POST or the WebSocket handshake, including when calling through `fleet.call`. The CLI supplies this header automatically. RPC and `api call` return a running job on acceptance. The service, OS and tools commands wait by default. Use `--no-wait --json` to save the accepted `job_id` immediately. Acceptance says nothing about completion.

The CLI waits up to 2m for a service restart, 3m for repair, 15m for single-machine tools or a plain reboot, 16m for a fleet upgrade and 24h for other OS changes. A separate `job wait` and RPC `job.wait` both default to 30s. Pass `timeout=10m` for a longer wait. The range is 0s (check once) to 24h. The CLI adds `--timeout` for connection and reply overhead. With `--json` the wait returns the RPC result, including `done`, `host_id` and `job_id`. Save your selector separately. After a disconnect, the CLI retries reads on the same host for up to 2m per outage, or 15m during an OS command requesting a reboot. The original wait deadline still applies. An immediate dropped read after a status probe uses the same budget. A timeout or interruption leaves the work alone.

**Known ID.** Recheck `host_id` on the original target. Stop if it differs. Use the saved ID even after the server's `instance_id` changes. For example, with the actual ID in `$id`:

```sh
atelier -S ws1 job get job_id="$id" --json
atelier -S ws1 job wait job_id="$id" timeout=15m --json
atelier -S ws1 job logs job_id="$id" -f --json
```

Check `kind`, `state`, `result`, `verification` and `error` together. Even failed or canceled jobs can have partial effects. A wait returns `done=false` on expiry (exit 10). A connection failure or interruption during a wait puts `job_id` and `target` in `error.data` on stderr. If the job is missing, check the target and current state. Missing history cannot prove the change never ran.

**Lost first reply.** With `error.data.acceptance="unknown"`, there is no confirmed job ID. Run `atelier -S ws1 job list --json` and the relevant read on that same host (`service list`, `os status` or `tools status`). For a relayed change, keep the same relay and destination, for example `atelier -S local api call fleet.call '{"host":"ws1","method":"job.list"}'` and `atelier -S local api call fleet.call '{"host":"ws1","method":"os.status"}'`. A missing peer ID stays unknown even if you know the relay ID. Report what is known and what is uncertain. Similar entries cannot identify the request. Never guess an ID, retry the change automatically or fall back to local.

**Verification.** A plain reboot needs a new Linux boot ID. The replacement checks evidence by `verification.verify_by`, 15m after the reboot checkpoint or 2m after a managed server restart checkpoint. A later unrelated boot cannot establish success. For a staged deployment, compare the full expected and observed image digests and the requested channel. Matching version labels are insufficient. A managed Atelier restart needs a new instance on the same host and confirmation from its service manager. If evidence is missing, report `unknown`. Check the current state independently before deciding what to do next.

**Cancellation.** Only ask to cancel when requested. Use `atelier -S ws1 job cancel job_id="$id" --json`. A running job with `cancel_requested=true` may still finish successfully. A refusal leaves it alone. Only `state=canceled` confirms it stopped due to cancellation.

| Exit | `state` | What to do |
| --- | --- | --- |
{{job_exit_codes}}

These exits apply to waits and completed log follows. Other failures use the earlier error table. `job list state=running` filters the newest-first list. Each server keeps up to 200 finished changes for 24 hours at most. Service log streams, progress and output are memory only. After restart `logs_unavailable=true` distinguishes missing logs from empty output.

Follow `job.event` for progress and completion, and `job.log` for output. Match `data.job_id` and `data.job_kind`. Log followers have no overall time limit. Reconnects allow up to 2m per outage. A reconnected `job logs -f` resumes by `line_no` and warns on stderr about dropped lines (`gap_from`, `gap_to` with `--json`). Interrupting this view exits 7 and leaves the job alone. Interrupting `service logs -f` stops the stream it started.

## Keep this skill current

`atelier skill status` shows where this skill is installed for each agent and whether it's current; `atelier skill setup` installs or updates it, and `atelier skill remove` deletes it. The installed skill only points here, so upgrading `atelier` updates this guide.
