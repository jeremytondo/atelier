# Test a signed Mac app from Linux or macOS

Guest changes require API revision 12 on the CLI, any relay and the Mac service. Check each server with `atelier --host HOST api call server.status --json` before staging. Use one private session on one opted-in Mac. The host boots a fresh clone, verifies and launches the signed app and handles teardown. Run native commands as the guest user. Your project decides what to inspect, what to do next and whether the checks passed. Use public test data only. Keep credentials out of the guest. Never use host UI automation or grant consent in test sessions.

**Omitting `network` requests standard Tart networking.** New and upgraded hosts require a one-time owner opt-in. Until then, omitted and explicit `standard` requests return `refused` before job creation. Only an explicit `"network":"offline"` can start. This applies to clean and named images, locally and remotely. There is no fallback or live mode switch. App permissions default to `clean`. For unfamiliar apps and refusal tests use `"permissions":"clean","network":"offline"` before boot.

**Even a clean standard guest can reach private IPv4 and IPv6 services as the Mac’s Tailscale node without a guest login.** Other Atelier machines that trust that identity may grant guest apps and commands owner access, including service restarts and file transfers where policy allows. Standard networking also allows internet and LAN access. Trust the app and every guest command with that access before using it. A separate guest login covers traffic routed through the guest daemon and leaves the host route available. Ordinary sessions require no Tailscale enrollment.

## Resolve project requirements

Run `atelier mac test-requirements --json` in the checkout root. This works offline. JSON `null` means no decision. Assess the task before contacting any Mac. Skip unrelated work. For VM work record `[mac_test]` in root `atelier.toml` with `image = "clean"` for no saved grants, or a short name and the exact ordered app checks. Atelier uses `image = "atelier"` and `permissions = ["accessibility"]`. Keep policy, host and artifact details out of the checkout.

Run preflight alongside the build. With revision 13 on the CLI, relay and host, pass the resolved object to `atelier --request-timeout 40s api call mac_test.preflight 'JSON' --json`. Add trusted `team_id` and `bundle_id` when known. Check `denials` for prior failures by ZIP hash. Repeat with `artifact_sha256` once the signed ZIP is known. Only `selected` is eligible. Inspect `checked[].state`, `reason` and `next_step` otherwise. Never substitute clean for a missing approval. A match still needs signed artifact verification and live app checks.

## Pin the host and build

1. Keep the preflight selection. For manual testing without a project, run `atelier whoami --json` and `atelier --request-timeout 40s api call mac_test.select --json`. Selection checks locally first, then eligible peers. For a required target add `'{"host":"NAME"}'` after the method. If there is no `selected`, report the `checked` reasons and stop.
2. Keep `selected.host` as HOST (including `@self`), plus its exact `host_id` and `image`. Use the same caller and target throughout. Check `atelier --host HOST whoami --json`, `atelier --host HOST api call mac_test.ready --json` and `atelier --host HOST api describe mac_test.start`. Inspect `choices` for clean and each installed approval name. Use clean for apps needing no saved permissions. For a named image verify its signing identity and `checks` list against your test requirements. Only the Mac owner can set those checks. For clean omit `approval`. For preapproved use the same `permissions` and exact `approval` on select, ready and start. Names are local to the selected Mac. Never infer an approval from an app name or team. Require the same host ID and digest, one available slot and `busy: false`. Selection reserves nothing. An offline-only Mac can be selected. For a connected run require `selected.allow_standard_network: true` and `allow_standard_network: true` on ready. If this Mac only allows offline sessions, select a known opted-in Mac by name or ask the owner to review `mac-test-setup`. Never pass the owner setting as an RPC argument.
3. Place the intact, stapled Developer ID ZIP in `~/atelier-mac-test/apps` on the coordinator. Use a regular file under 64 MiB and trusted release pins. For a peer only, substitute HOST and the filename and wait for verified delivery.

```sh
atelier cp '~/atelier-mac-test/apps/Example.zip' 'HOST:~/atelier-mac-test/apps/Example.zip'
```

Prepare private `start.json` with the real values. Stop on conflicts or identity changes.

```json
{
  "host_id": "SELECTED_HOST_ID",
  "image": "SELECTED_IMAGE",
  "permissions": "clean",
  "network": "offline",
  "artifact": {
    "basename": "Example.zip",
    "sha256": "TRUSTED_ZIP_SHA256",
    "app_name": "Atelier.app",
    "team_id": "337D6CNU4E",
    "bundle_id": "com.elevenideas.Atelier",
    "version": "TRUSTED_VERSION",
    "build": "TRUSTED_BUILD"
  }
}
```

## Request a missing or stale approval

Use the pinned target from preflight. Run `atelier --host HOST api call mac_test.inventory --json` to find pending requests, configured images and slot use. For a missing approval or confirmed need to renew, use `atelier --host HOST api describe mac_test.prepare`. Supply the resolved name and checks, `host_id` and trusted `app_name`, `team_id` and `bundle_id`. For a new request include the staged `artifact` if ready, or submit without it. Waiting uses no slot. For every attachment, retry or restore, send the same fields plus `expected_request_id` set to the existing `request_id`. The first signed input stays pinned across later uploads. Restage that identical ZIP to restore a missing copy.

On handoff, conflict or lost reply, check private inventory on the pinned host. Match the ID, project, identity, ordered checks, clean and previous digests and any attached artifact. If the request changed or disappeared, stop and check activation or cancellation. Never retry unpinned or take a conflict as permission to cancel. For `base_changed` or `approval_changed`, confirm the intended clean base and previous approval with the owner. Resume only if the original bindings are restored. Obtain explicit confirmation before canceling and replacing a request. To withdraw an unused request, call `mac_test.cancel_preparation` with `host_id` and `request_id`.

If inventory reports `recovery`, relay only the private cleanup instructions. Withhold Start until current residue is resolved. For `console_eligible` or a retry after confirmed cleanup, call `mac_test.console` privately with the pinned IDs. Jump Desktop requires revision 14 on the CLI, relay and Mac. Relay the app, checks and **Start preparation** URL to the owner in the initiating private conversation only when `jump.state` is `pending`. For `needs_owner`, withhold the link and relay the request’s `next_step`. Ask for `console.jump` setup only when the guidance names it. If a console response lacks `jump`, withhold the link and verify revision 14 on the CLI, relay and Mac. Refer setup blockers to `atelier skill show mac-test-setup`. Retry the same lookup at low frequency even when inventory is unchanged. Stop on cancellation or mismatched pins.

Keep independent work moving. From control link delivery, check private inventory every 10–15 seconds, including before the owner starts. While `attending`, repeat the private lookup at that cadence. If the private Tailscale listener is temporarily unavailable while inventory still shows `attending`, repeat the lookup at the next interval before reporting a persistent blocker. During `rechecking` wait for fresh authorization. During `closing` wait for cleanup or validation. Neither state warrants a new Start or ready notice. For each new `jump.attempt`, send **one private ready notice** when `jump.state` is `ready` or `busy`. Include `verified_artifact` identity, version, build and hash, `permissions`, `expires_at`, copyable Jump VNC `host` and `port`, and the same control URL. If busy, explain that **Take over on this device** disconnects the viewer. Never open the link or viewer, control handoff, enter credentials, authorize grants or activate images. Keep all private details out of reports and evidence.

On handoff reacquire status privately without repeating a delivered notice. Report interruption or expiry and check cleanup before retrying. Monitor inventory through `validating` and transient slot use. After activation repeat preflight on the same host and verify the new digest, app and permissions. A previous ready digest alone cannot prove activation. Only a fresh run verifies the actual protected actions.

## Start once and reconnect

```sh
atelier --host HOST api call mac_test.start @start.json --json
atelier --host HOST job get JOB_ID --json
```

Save the returned `job_id` as JOB_ID and use it as `session_id`. Check the pinned host, `result.image`, `result.permissions`, `result.approval` (absent for clean) and `result.network` on acceptance and every reconnect. Reconnect or poll with the same job get until the job ends or `result.session.ready` is true. The ten-minute budget includes startup. Check `expires_at` and use `timeout_seconds` at start to shorten it. Require matching `result.verified_artifact`, `developer_id_assessment: accepted` and `running_build` in `result.passed`. For a named image compare `result.app_checks` to the expected list and require `app_NAME` in `result.passed` for each check. For example, `screen-recording` must yield `app_screen-recording`. Stop on any discrepancy. An explicit `denied_check` blocks this ZIP on this image. Inspect `mac_test.inventory.denials` by image digest and artifact SHA-256. A matching pair returns `refresh`. Investigate app regressions and try a different trusted build with the approved identity and all live checks. A fully successful run with clean teardown clears prior denials on that image only for checks the build passed. Seek renewal only for confirmed consent loss. Other probe failures block this run. Diagnose app startup, process identity and unexpected prompts before retrying. Startup check failures export check names without taking a failure screenshot. Keep the verified guest `pid` and `process_start_identity_decimal`.

If the start reply is lost, inspect `atelier --host HOST job list --json` on that same Mac. Never replay an uncertain start or input, or switch hosts. Missing history cannot prove nothing happened.

## Observe and act

Run one action at a time. Supply the exact `result.session.next_sequence` once for each exec, capture or stop. Example first `command.json` for a native UI snapshot, replacing PID with the verified decimal string and the other placeholders with your pins.

```json
{
  "host_id": "SELECTED_HOST_ID",
  "session_id": "JOB_ID",
  "sequence": 1,
  "argv": ["/opt/homebrew/bin/peekaboo", "see", "--pid", "PID", "--capture-engine", "sck", "--no-remote", "--json"]
}
```

```sh
atelier --host HOST --request-timeout 75s api call mac_test.exec @command.json --json
```

- Pass literal argument strings. For a script use `"argv":["/bin/sh","-s"]` and `"stdin":"printf 'guest stdout\\n'; printf 'guest stderr\\n' >&2; exit 7\n"`. For binary input use `stdin_base64`. Keep the whole request below 1 MiB.
- Set `discard_output: true` to suppress both streams in the guest and receipts. This sets umask 077 and cannot prevent writes or screenshots.
- `outcome: exited` gives the guest `exit_code`. Inspect `stdout` and `stderr`, including Peekaboo JSON even on nonzero exit. Missing streams are empty unless the matching `*_base64` field is present. Check `*_truncated` before drawing conclusions. Each stream retains 256 KiB. A guest failure leaves the session available for the next command.
- `transport_error` means the command did not dispatch. `unknown` ends the session. A lost RPC reply can leave an operation running. Read the same job's `result.session.last`, sequence and receipt file. Wait out `pending`. Never resubmit uncertain input, even with a new sequence. Each command has up to 60 seconds. Redirect both streams for background processes so they do not keep the command open. If an exec receipt has no `file`, the session ends with `export_command`. Keep the reply as your only copy of the output. The session allows 128 actions plus stop.
- Use `atelier --host HOST --request-timeout 75s api call mac_test.capture @action.json --json` with just `host_id`, `session_id` and the next `sequence`. The session retains up to 16 desktop PNGs including `guest-01.png` taken at launch before agent input. A failed guest capture ends the session. Check the final job for the failure and cleanup result.

Read any listed screenshot or command receipt while running or after teardown. The following saves one file in a private directory on the coordinator. Replace the four arguments and use a fresh filename.

```sh
umask 077
python3 - HOST SELECTED_HOST_ID JOB_ID guest-01.png <<'PY'
import base64, json, subprocess, sys
host, host_id, session_id, name = sys.argv[1:]
with open(name, "xb") as f:
    while True:
        args = dict(host_id=host_id, session_id=session_id, file=name, offset=f.tell())
        part = json.loads(subprocess.check_output(
            ["atelier", "--host", host, "api", "call", "mac_test.read", "-", "--json"],
            input=json.dumps(args).encode()))
        f.write(base64.b64decode(part["data"], validate=True))
        if f.tell() == part["size"]:
            break
PY
```

## Example for preapproved Atelier

On a trusted build select `atelier api call mac_test.select '{"host":"HOST","permissions":"preapproved","approval":"atelier"}' --json`. Supply `"permissions":"preapproved","approval":"atelier"` on `mac_test.ready` and in `start.json`. Substitute the owner's exact name on every call. Pin the selected digest, team and bundle. Use `"network":"standard"` for the connected run. Require `app_accessibility` in the passed checks. If this fails, stop and ask the owner to verify guest Login Items, app Accessibility and the probe on an offline candidate. Never approve a prompt or retry in clean mode.

Run each of two different pinned releases in succession on fresh guests from that same digest. Use `mac_test.exec` for all commands below, with the bundled helper as `atelier` and guest Peekaboo with `--no-remote --json`. Check exit status and actual observations at each step.

1. Require `atelier api call atelier.version --json` to show the requested `mac.running.version` and `mac.running.build`. Match the app process and generation to the launch receipt. Before writing anything require prior run markers and saved documents absent. Create a unique marker and two empty, saved `.txt` files under `/private/tmp`. Open them in order using `/usr/bin/open -a TextEdit FILE`. Use two separate windows, with the second in front.
2. Read `atelier api call mac.window.list --json`. Match both titles and IDs with the TextEdit PID and fresh Peekaboo snapshots. Use `atelier api call mac.window.focus '{"slot":S,"id":W}'` for the first window. Require a change, focused ID W and the same frontmost TextEdit generation. Use `peekaboo type RANDOMLETTERS --foreground --input-strategy synthOnly --accept-dispatched` **without** any app, PID, window or focus target. Read both AX text areas again. Only W may contain the challenge. Capture the result.
3. With default bindings use `peekaboo press option+space --foreground`, observe the leader overlay, then `peekaboo press s --foreground` and verify the Spaces submenu. Dismiss with `peekaboo press escape --foreground`. Record the original Desktop ID with `atelier api call mac.space.list --json`. Create two disposable Desktops using `atelier api call mac.desktop.create --json` twice. Match the two new IDs to Desktop numbers and alternate `atelier api call mac.space.focus '{"desktop":N}'`. After each transition require the expected active ID from a fresh list and capture the display. Delete only the current Desktop. Before **each** removal, refresh the numbering, focus the intended test Desktop, re-read its active ID and require the recorded test ID before `atelier api call mac.desktop.delete '{"id":ID}'`. Finally focus the original if needed and verify its active ID and the original list.
4. On standard networking use bounded guest `curl -qfsS --max-time 10` reads against a public HTTPS test asset and an authorized LAN-only test endpoint. Verify expected content hashes. Choose a known reachable LAN service and port. Internet access and a successful ping can coexist with a firewall blocking a particular TCP port. Report blocked checks and leave firewall rules unchanged. Install or upgrade a checksum-pinned public tool in a fresh guest directory and check its version.
5. Stop, wait and check cleanup between builds. Then use a clean offline guest. Repeat the bounded network reads with the same endpoints and a known reachable LAN IP. Require both to fail, guest exec and capture to succeed, all markers absent, and the refusal below. Check `/usr/sbin/netstat -rn -f inet` and `/usr/sbin/netstat -rn -f inet6` for no usable default route. A DNS error or the exit status of `route -n get default` alone is insufficient.

For negative tests use explicit offline networking. Change just the requested preapproved team or bundle to another valid identifier. Expect `refused` before job admission. Select the operator's separate named missing-grant fixture with its own digest and offline networking. Expect a failed job, permission and recovery guidance, no ready session and `clean: true`. Exercise cancellation and a short expiry too. Verify both manifests and all three members still match via fresh sessions and have the operator confirm the host desktop stayed unchanged. Record sanitized build, digest, mode, checked IDs, hashes, outcomes and gaps for ATE-133. Never share raw receipts or captures.

## Clean offline first-launch and refusal checks for Atelier

Use the guest helper `/Applications/Atelier.app/Contents/Helpers/atelier` and guest Peekaboo with `--no-remote --json`. Inspect snapshots, target receipts and actual pixels. Recheck PID, process generation and window before input. Stop on ambiguity. A dispatch receipt alone proves no UI change.

1. Capture Setup as opened before moving it. If the launch capture is too early, wait and capture again. The Dock can obscure Setup on build 466. Inspect `window list --pid PID`. If needed, use `window move --pid PID --window-id W --x 340 --y 40`, then `app focus --pid PID --foreground` and recapture.
2. Run the helper's `mac config path`. Keep its exact path without the line ending. Before any Copy and after each one, require both the file and its parent directory absent. Check each with guest `/usr/bin/stat` for an explicit “No such file or directory”.
3. Seed guest `/usr/bin/pbcopy` with a unique non-path string via stdin. Verify it with guest `/usr/bin/pbpaste`. Inspect a fresh `see --pid PID --window-id W --capture-engine sck`. Choose the unique visible **Copy Configuration Path** element from `data.ui_elements`. Use its ID and `data.snapshot_id` in `action AXPress --on ID --snapshot SNAPSHOT --foreground`. Require exact guest clipboard equality with the CLI path.
4. Use a different seed and verify it before opening the status menu with `menubar click "Atelier needs Accessibility permission" --pid PID --foreground`. A dispatched but unverified open can report failure. Inspect the screen instead of clicking again. Capture the open menu and read the dimmed version and build against the pins. Use fresh OCR (`see --mode screen --screen-index 0 --capture-engine sck --ocr`) and the image to locate the unique unobscured Copy item. Recheck the second seed immediately before `click --at X,Y --global --foreground` at its observed center. Require menu dismissal, exact clipboard equality and both paths still absent.
5. Only now run `atelier mac config init --json` with the guest helper. Append a unique TOML comment to that guest file, save its SHA-256, run init again and require `changed: false`, the same hash and the comment. Require `api call mac.window.list --json` to fail with stderr JSON code `error.data.code: refused` mentioning Accessibility. Never grant permission.

## Stop and retain evidence

```sh
atelier --host HOST api call mac_test.stop @action.json --json
atelier --host HOST job wait JOB_ID --timeout 11m --json
```

Refresh the sequence for stop. To interrupt boot or an action use `atelier --host HOST job cancel JOB_ID` and wait for teardown. A wait timeout leaves the job running. Report project assertions separately from session state. Require `result.clean: true`. If cleanup is unconfirmed, preserve evidence and share `result.cleanup_error` with the Mac operator. Never delete a VM by name. After a service interruption the job remains unknown even if the owned clone was recovered.

For `@self`, inspect `result.session.evidence`. For a peer, recheck its live ID and copy the whole directory to a fresh destination before job history expires. Open PNGs directly on Linux and inspect private `command-*.json` receipts, `checks.json` and the terminal job. Command output and screenshots can contain private data. Review before sharing.

```sh
atelier cp -r 'HOST:~/atelier-mac-test/evidence/JOB_ID' '~/atelier-mac-test/evidence/received-JOB_ID'
```

For operator-only validation use `atelier api call mac_test.status`, check `ready_to_validate` and `busy`, then supply just `host_id` and `artifact` in `atelier api call mac_test.validate @validation.json`. Follow with `atelier job wait JOB_ID --timeout 5m --json`. This assesses without launching. Omitting the artifact leaves Developer ID acceptance `not_tested`. See `atelier skill show mac-test-setup`.
