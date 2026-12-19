# Test a signed Mac app from Linux or macOS

Run one bounded job on one opted-in Mac. The job verifies a stopped base offline, boots a fresh isolated clone, proves foreground input and capture, checks the pinned ZIP, installs and launches its app in the guest, runs your checks and tears down. Supply only public test data. Never include credentials, personal content or shell commands.

## Select and stage

1. Run `atelier whoami --json`, then `atelier --request-timeout 40s api call mac_test.select --json`. With no hint this checks the local machine first, then online peers one at a time. Peer checks have 30 seconds total and up to 8 seconds each, so slow peers can leave later Macs unchecked. For a required target supply `'{"host":"NAME"}'` after the method. If there is no `selected`, report `checked` reasons and stop.
2. Keep `selected.host` as **HOST** (including `@self`), plus its exact `host_id` and `image`. Use the same coordinator and caller throughout. Check `atelier --host HOST whoami --json`, `atelier --host HOST api call mac_test.ready --json` and `atelier --host HOST api describe mac_test.run`. Require the same ID and digest, one available slot and `busy: false`. Selection reserves nothing.
3. Obtain trusted pins for the intact, stapled Developer ID ZIP. Place it in `~/atelier-mac-test/apps` on the coordinator. No links, maximum 64 MiB. For a peer only, substitute HOST and the actual filename and wait for verified delivery.

```sh
atelier cp '~/atelier-mac-test/apps/Example.zip' 'HOST:~/atelier-mac-test/apps/Example.zip'
```

Stop on any conflict, lost reply or identity change. Keep the original target. Use the approved transfer routes only.

## Start once

Prepare a private `run.json` using the live schema, trusted release values and the app's own assertions. This example shows the two independent Copy actions for Atelier. Replace the placeholders and adapt labels, helper and checks for your build. Omit unrelated operations for other apps.

```json
{
  "host_id": "SELECTED_HOST_ID",
  "image": "SELECTED_IMAGE",
  "artifact": {
    "basename": "Atelier-0.3.1-405.zip",
    "sha256": "TRUSTED_ZIP_SHA256",
    "app_name": "Atelier.app",
    "team_id": "337D6CNU4E",
    "bundle_id": "com.elevenideas.Atelier",
    "version": "0.3.1",
    "build": "405"
  },
  "steps": [
    {"op":"path","helper":"atelier","command":"mac config path"},
    {"op":"path_absent"},
    {"op":"expect","text":"Copy Configuration Path"},
    {"op":"capture"},
    {"op":"click","text":"Copy Configuration Path"},
    {"op":"clipboard_matches"},
    {"op":"path_absent"},
    {"op":"menubar","text":"Atelier needs Accessibility permission"},
    {"op":"expect_menu","text":"Copy Configuration Path"},
    {"op":"capture"},
    {"op":"menu_click","text":"Copy Configuration Path"},
    {"op":"clipboard_matches"},
    {"op":"path_absent"},
    {"op":"refusal","helper":"atelier","command":"mac window list","text":"Accessibility"}
  ]
}
```

- Checks stop at the first failure. `expect` and `click` match one exact UI element. Even `expect` can move the guest window clear of the Dock and focus the app once. `menubar` opens the app's status item. `expect_menu` and `menu_click` require one exact OCR match in the app's unobscured menu. Capture it before clicking. `type` sends nonsecret foreground text to the active app. Confirm the result with a fresh assertion. Dispatch alone cannot prove a change.
- `path` reads one guest user path from the named bundled helper. `path_absent` requires both that file and its parent directory to be absent. After `path`, the job seeds the guest clipboard separately before the window click and before opening the menu. It rechecks the second seed just before the menu click. `clipboard_matches` requires exact equality with the helper result. `refusal` requires a failing list query with JSON error code `refused` and your message fragment. Never grant the app Accessibility.
- Use 1–24 steps including at most six explicit `capture` steps. The session expires after ten minutes by default. Use `timeout_seconds` to shorten it. The returned `job_id` is **JOB_ID**, the session identity.

```sh
atelier --host HOST api call mac_test.run @run.json --json
atelier --host HOST job wait JOB_ID --timeout 11m --json
atelier --host HOST job get JOB_ID --json
```

Check the pinned host before following the job. Only the initiating node can inspect or cancel it. Subscribe directly with `atelier --host HOST events --topic job.private.event --topic job.private.log --json` before starting for live progress. These events stay out of the shared fleet inventory. Inspect `result.session.expires_at`, progress and each step. Use `atelier --host HOST job cancel JOB_ID` to stop a known job and wait for teardown. A wait timeout leaves it running. After any uncertain start or input, inspect `atelier --host HOST job list --json` and the original job. Never replay or switch hosts.

## Inspect after teardown

Require `state: succeeded`, the pinned host and image, `result.clean: true`, matching `result.verified_artifact`, `developer_id_assessment: accepted`, `running_build`, and all requested checks passed. Inspect the screenshots too. The running process must match the verified executable, bundle and process generation.

Read `result.session.evidence` locally for `@self`. For a peer, confirm its live ID again and copy the **whole** job directory from the initiating node before history expires. Use a fresh destination.

```sh
atelier cp -r 'HOST:~/atelier-mac-test/evidence/JOB_ID' '~/atelier-mac-test/evidence/received-JOB_ID'
```

For the example above, open both exported PNGs directly on Linux. Require **Copy Configuration Path** visible and unobscured in Setup (`guest-02.png`) and again in the open status menu (`guest-03.png`). Read the dimmed **Atelier 0.3.1 (405)** line in that menu image yourself and compare it with the pinned version and build. OCR can omit disabled items. An unreadable or missing image or version, or a mismatch, fails the verification even if the job succeeded.

Inspect `guest-*.png`, `checks.json` and `result.json`. The checks log is a pre-teardown snapshot. Use the terminal job and its matching `result.json` for expiry, failures and cleanup. PNGs contain the isolated desktop's visible pixels with metadata stripped. Review them before sharing. A failed or canceled job may have partial evidence. Report the first failure and cleanup state. An interrupted job remains unknown even if startup recovered its clone. On missing history or unverified cleanup, preserve evidence and give the Mac operator the cleanup guidance. The operator can check local `mac_test.status` without reading a peer’s job. Never delete a VM by name.

For operator-only local validation use `atelier api call mac_test.status`, check `ready_to_validate` and `busy`, then supply just `host_id` and `artifact` in `atelier api call mac_test.validate @validation.json`. Follow with `atelier job wait JOB_ID --timeout 5m --json`. This assesses without launching. Omitting the artifact leaves Developer ID acceptance `not_tested`. See `atelier skill show mac-test-setup`.
