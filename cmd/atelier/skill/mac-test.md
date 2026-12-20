# Test a signed Mac app from Linux or macOS

Guest changes require API revision 11 on the CLI, any relay and the Mac service. Check each server with `atelier --host HOST api call server.status --json` before staging. Use one private session on one opted-in Mac. The host boots a fresh offline clone, verifies and launches the signed app and handles teardown. Run native commands as the guest user. Your project decides what to inspect, what to do next and whether the checks passed. Use public test data only. Never supply credentials, use host UI automation or grant the app extra permissions.

## Pin the host and build

1. Run `atelier whoami --json` and `atelier --request-timeout 40s api call mac_test.select --json`. Selection checks locally first, then eligible peers. For a required target add `'{"host":"NAME"}'` after the method. If there is no `selected`, report the `checked` reasons and stop.
2. Keep `selected.host` as HOST (including `@self`), plus its exact `host_id` and `image`. Use the same caller and target throughout. Check `atelier --host HOST whoami --json`, `atelier --host HOST api call mac_test.ready --json` and `atelier --host HOST api describe mac_test.start`. Require the same host ID and digest, one available slot and `busy: false`. Selection reserves nothing.
3. Place the intact, stapled Developer ID ZIP in `~/atelier-mac-test/apps` on the coordinator. Use a regular file under 64 MiB and trusted release pins. For a peer only, substitute HOST and the filename and wait for verified delivery.

```sh
atelier cp '~/atelier-mac-test/apps/Example.zip' 'HOST:~/atelier-mac-test/apps/Example.zip'
```

Prepare private `start.json` with the real values. Stop on conflicts or identity changes.

```json
{
  "host_id": "SELECTED_HOST_ID",
  "image": "SELECTED_IMAGE",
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

Save the returned `job_id` as JOB_ID and use it as `session_id`. Check the pinned host and `result.image`. Reconnect or poll with the same job get until the job ends or `result.session.ready` is true. The ten-minute budget includes startup. Check `expires_at` and use `timeout_seconds` at start to shorten it. Require matching `result.verified_artifact`, `developer_id_assessment: accepted` and `running_build` in `result.passed`. Keep the verified guest `pid` and `process_start_identity_decimal`.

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

## Example project checks for Atelier

Use the guest helper `/Applications/Atelier.app/Contents/Helpers/atelier` and guest Peekaboo with `--no-remote --json`. Inspect snapshots, target receipts and actual pixels. Recheck PID, process generation and window before input. Stop on ambiguity. A dispatch receipt alone proves no UI change.

1. Capture Setup as opened before moving it. If the launch capture is too early, wait and capture again. The Dock can obscure Setup on build 466. Inspect `window list --pid PID`. If needed, use `window move --pid PID --window-id W --x 340 --y 40`, then `app focus --pid PID --foreground` and recapture.
2. Run the helper's `mac config path`. Keep its exact path without the line ending. Before any Copy and after each one, require both the file and its parent directory absent. Check each with guest `/usr/bin/stat` for an explicit “No such file or directory”.
3. Seed guest `/usr/bin/pbcopy` with a unique non-path string via stdin. Verify it with guest `/usr/bin/pbpaste`. Inspect a fresh `see --pid PID --window-id W --capture-engine sck`. Choose the unique visible **Copy Configuration Path** element from `data.ui_elements`. Use its ID and `data.snapshot_id` in `action AXPress --on ID --snapshot SNAPSHOT --foreground`. Require exact guest clipboard equality with the CLI path.
4. Use a different seed and verify it before opening the status menu with `menubar click "Atelier needs Accessibility permission" --pid PID --foreground`. A dispatched but unverified open can report failure. Inspect the screen instead of clicking again. Capture the open menu and read the dimmed version and build against the pins. Use fresh OCR (`see --mode screen --screen-index 0 --capture-engine sck --ocr`) and the image to locate the unique unobscured Copy item. Recheck the second seed immediately before `click --at X,Y --global --foreground` at its observed center. Require menu dismissal, exact clipboard equality and both paths still absent.
5. Only now run `atelier mac config init --json` with the guest helper. Append a unique TOML comment to that guest file, save its SHA-256, run init again and require `changed: false`, the same hash and the comment. Require `mac window list --json` to fail with stderr JSON code `error.data.code: refused` mentioning Accessibility. Never grant permission.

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
