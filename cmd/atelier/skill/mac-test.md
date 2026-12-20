# Test a signed Mac app from Linux or macOS

Guest changes require API revision 12 on the CLI, any relay and the Mac service. Check each server with `atelier --host HOST api call server.status --json` before staging. Use one private session on one opted-in Mac. The host boots a fresh clone, verifies and launches the signed app and handles teardown. Run native commands as the guest user. Your project decides what to inspect, what to do next and whether the checks passed. Use public test data only, with the sole enrollment exception below. Never use host UI automation or grant consent in test sessions.

**Omitting `network` requests standard Tart networking.** New and upgraded hosts require a one-time owner opt-in. Until then, omitted and explicit `standard` requests return `refused` before job creation. Only an explicit `"network":"offline"` can start. This applies to clean and named images, locally and remotely. There is no fallback or live mode switch. App permissions default to `clean`. For unfamiliar apps and refusal tests use `"permissions":"clean","network":"offline"` before boot.

**Even a clean standard guest can reach private IPv4 and IPv6 services as the Mac’s Tailscale node without a guest login.** Other Atelier machines that trust that identity may grant guest apps and commands owner access, including service restarts and file transfers where policy allows. Standard networking also allows internet and LAN access. Trust the app and every guest command with that access before using it. A separate guest login covers traffic routed through the guest daemon and leaves the host route available. Ordinary sessions require no Tailscale enrollment.

## Pin the host and build

1. Run `atelier whoami --json` and `atelier --request-timeout 40s api call mac_test.select --json`. Selection checks locally first, then eligible peers. For a required target add `'{"host":"NAME"}'` after the method. If there is no `selected`, report the `checked` reasons and stop.
2. Keep `selected.host` as HOST (including `@self`), plus its exact `host_id` and `image`. Use the same caller and target throughout. Check `atelier --host HOST whoami --json`, `atelier --host HOST api call mac_test.ready --json` and `atelier --host HOST api describe mac_test.start`. Inspect `choices` for clean and each installed approval name. For clean omit `approval`. For preapproved use the same `permissions` and exact `approval` on select, ready and start. Names are local to the selected Mac. Never infer an approval from an app name or team. Require the same host ID and digest, one available slot and `busy: false`. Selection reserves nothing. An offline-only Mac can be selected. For a connected run require `selected.allow_standard_network: true` and `allow_standard_network: true` on ready. If this Mac only allows offline sessions, select a known opted-in Mac by name or ask the owner to review `mac-test-setup`. Never pass the owner setting as an RPC argument.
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

## Start once and reconnect

```sh
atelier --host HOST api call mac_test.start @start.json --json
atelier --host HOST job get JOB_ID --json
```

Save the returned `job_id` as JOB_ID and use it as `session_id`. Check the pinned host, `result.image`, `result.permissions`, `result.approval` (absent for clean) and `result.network` on acceptance and every reconnect. Reconnect or poll with the same job get until the job ends or `result.session.ready` is true. The ten-minute budget includes startup. Check `expires_at` and use `timeout_seconds` at start to shorten it. Require matching `result.verified_artifact`, `developer_id_assessment: accepted` and `running_build` in `result.passed`. Keep the verified guest `pid` and `process_start_identity_decimal`.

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

## Preapproved Atelier checks

On a trusted build select `atelier api call mac_test.select '{"host":"HOST","permissions":"preapproved","approval":"atelier"}' --json`. Supply `"permissions":"preapproved","approval":"atelier"` on `mac_test.ready` and in `start.json`. Substitute the owner's exact name on every call. Pin the selected digest, team and bundle. Use `"network":"standard"` for the connected run. Require `app_accessibility` in the passed checks. If this fails, stop and ask the owner to verify guest Login Items, app Accessibility and the probe on an offline candidate. Never approve a prompt or retry in clean mode.

Run each of two different pinned releases in succession on fresh guests from that same digest. Use `mac_test.exec` for all commands below, with the bundled helper as `atelier` and guest Peekaboo with `--no-remote --json`. Check exit status and actual observations at each step.

1. Require `atelier api call atelier.version --json` to show the requested `mac.running.version` and `mac.running.build`. Match the app process and generation to the launch receipt. Before writing anything require prior run markers, saved documents and `/private/tmp/atelier-fleet` absent. Create a unique marker and two empty, saved `.txt` files under `/private/tmp`. Open them in order using `/usr/bin/open -a TextEdit FILE`. Use two separate windows, with the second in front.
2. Read `atelier api call mac.window.list --json`. Match both titles and IDs with the TextEdit PID and fresh Peekaboo snapshots. Use `atelier api call mac.window.focus '{"slot":S,"id":W}'` for the first window. Require a change, focused ID W and the same frontmost TextEdit generation. Use `peekaboo type RANDOMLETTERS --foreground --input-strategy synthOnly --accept-dispatched` **without** any app, PID, window or focus target. Read both AX text areas again. Only W may contain the challenge. Capture the result.
3. With default bindings use `peekaboo press option+space --foreground`, observe the leader overlay, then `peekaboo press s --foreground` and verify the Spaces submenu. Dismiss with `peekaboo press escape --foreground`. Record the original Desktop ID with `atelier api call mac.space.list --json`. Create two disposable Desktops using `atelier api call mac.desktop.create --json` twice. Match the two new IDs to Desktop numbers and alternate `atelier api call mac.space.focus '{"desktop":N}'`. After each transition require the expected active ID from a fresh list and capture the display. Delete only the current Desktop. Before **each** removal, refresh the numbering, focus the intended test Desktop, re-read its active ID and require the recorded test ID before `atelier api call mac.desktop.delete '{"id":ID}'`. Finally focus the original if needed and verify its active ID and the original list.
4. On standard networking use bounded guest `curl -qfsS --max-time 10` reads against a public HTTPS test asset and an authorized LAN-only test endpoint. Verify expected content hashes. Choose a known reachable LAN service and port. Internet access and a successful ping can coexist with a firewall blocking a particular TCP port. Report blocked checks and leave firewall rules unchanged. Install or upgrade a checksum-pinned public tool in a fresh guest directory and check its version. The optional fleet proof below also installs test tools.
5. Stop, wait and check cleanup between builds. Then use a clean offline guest. Repeat the bounded network reads with the same endpoints and a known reachable LAN IP. Require both to fail, guest exec and capture to succeed, all markers and enrollment state absent, and the refusal below. Check `/usr/sbin/netstat -rn -f inet` and `/usr/sbin/netstat -rn -f inet6` for no usable default route. A DNS error or the exit status of `route -n get default` alone is insufficient.

For negative tests use explicit offline networking. Change just the requested preapproved team or bundle to another valid identifier. Expect `refused` before job admission. Select the operator's separate named missing-grant fixture with its own digest and offline networking. Expect a failed job, permission and renewal guidance, no ready session and `clean: true`. Exercise cancellation and a short expiry too. Verify both manifests and all three members still match via fresh sessions and have the operator confirm the host desktop stayed unchanged. Record sanitized build, digest, mode, checked IDs, hashes, outcomes and gaps for ATE-133. Never share raw receipts or captures.

## Optional ephemeral fleet proof

Use only a trusted preapproved standard session with the guest tools from `mac-test-setup`. The authorized Linux coordinator also acts as the test peer. Use an existing test grant for a tagged ephemeral node to reach an unused, allowed TCP port on its Tailscale IPv4 address. Confirm the Linux stable node ID independently. Confirm the port is reachable under the existing grants and Linux firewall. The helper installs only `tailscale` and `tailscaled` in the guest and runs `/usr/bin/jq` in place.

The guest reads live Linux Atelier facts over one bounded connection to that address. The helper checks the guest's new stable ID and sole test tag on Linux, verifies the Linux stable ID from the guest and checks the connection's actual source with WhoIs. Only that guest returning the synthetic upload can trigger a fixed local `server.status` read. The response contains only the Linux host ID, instance ID and API revision alongside a random challenge, peer ID and echoed bytes. The coordinator compares these to an independent local read and checks the file SHA-256 before and after. This proves a limited remote read and synthetic file round trip. Direct tagged Atelier admission, management and `atelier cp` remain outside this proof. Do not broaden grants.

Use a private directory on Linux. Supply a fresh short-lived, one-use, preauthorized **ephemeral** auth key for the existing test tag from the approved nonpersonal issuer on a pipe. Substitute that issuer's command for `issue-test-key`. Never use shell tracing, a literal key, personal credentials, a reusable OAuth secret in the guest, or a key in JSON files, arguments, logs or captures. Keep exclusive control of the session. The helper passes the key through CLI stdin and `mac_test.exec` stdin with `discard_output: true`. This sets guest umask `077` and suppresses both streams even on failure. It cannot protect secrets displayed or saved by a guest program.

```sh
umask 077
atelier skill show mac-test-fleet > proof.py
issue-test-key | python3 -I proof.py HOST JOB_ID start.json LINUX_STABLE_ID tag:TEST PORT
```

Keep the private output and the printed cleanup record. The helper writes the job, random name and Linux ID before sending the key, then saves the guest stable ID and records a positive Linux sighting separately. If logout fails it requests job cancellation. Check job history even after a successful removal check. The helper uses a guest-only [userspace daemon](https://tailscale.com/docs/concepts/userspace-networking) with memory state, logs out, and waits for the guest ID to disappear from the same live Linux peer map. Finish with stop and wait. For interrupted teardown use a fresh session and key and append `interrupt` to cancel instead of logging out. Check job history separately after expiry, interruption or recovery. `result.clean` covers the VM only.

[Ephemeral removal](https://tailscale.com/docs/features/ephemeral-nodes) may take longer than the one-minute observation. While outstanding, keep the stable ID and use `python3 -I proof.py check RECORD.json` on the same peer. Only a record with `seen: true` can confirm removal. For a missing or pending record, use the job ID and unique name to find the enrollment in the issuer’s records and verify its stable ID. An offline flag, a disconnected observer or a missing enrollment receipt cannot prove loss of access. If enrollment or cleanup is uncertain, stop the job, report outstanding cleanup, and reconcile the one-use key and stable ID with the issuer's device records. Confirm removal there before closing the test. Never delete a device by name or retry enrollment in the same session.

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
