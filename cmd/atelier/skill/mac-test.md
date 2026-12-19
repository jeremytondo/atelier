# Validate a Mac app in a disposable guest

A Linux agent can stage the ZIP. An operator or agent on the opted-in Apple silicon Mac must run validation through its **local Atelier socket**. Remote validation, automatic host selection, interactive sessions and screenshot export are unavailable. The job exercises TextEdit and assesses the supplied app without launching it. App-specific UI assertions and running-version checks remain separate.

## Stage the pinned ZIP

Obtain the expected SHA-256, signing team, bundle ID, version and build from a trusted release record. Use a stapled, notarized Developer ID build for offline assessment. Keep the ZIP intact. Only the named top-level app bundle is assessed.

On an approved source, confirm the destination with `atelier --host MacName whoami --json`. Substitute the intended Mac and filename. Wait for verified delivery and stop on conflicts.

```sh
atelier cp '~/atelier-mac-test/apps/Example.zip' 'MacName:~/atelier-mac-test/apps/Example.zip'
```

The service user must own the ZIP (64 MiB maximum). No symlinks, hard links or host extraction.

## Run once on the Mac

1. Use the same local socket throughout. Run `atelier whoami --json`, `atelier api describe mac_test.validate` and `atelier api call mac_test.status`. Match the live `host_id` to the intended Mac. Require `ready_to_validate: true` and `busy: false`. Read `reason` on refusal. Status checks availability without reserving the single slot or proving image trust.
2. Prepare a private `validation.json` with that exact `host_id` and an `artifact` object following the live schema. Use the ZIP basename, top-level .app name and trusted pins. The operator alone selects the stopped base. Omitting the artifact runs baseline checks only and returns `not_tested`.
3. Submit **once** with `atelier api call mac_test.validate @validation.json`. Save the returned `host_id` and `job_id`. Require the pinned host and job kind `mac_test.validate`. Substitute the saved ID in `atelier job wait JOB_ID --timeout 5m --json`. A wait timeout leaves the job running.

## Verify the outcome

Inspect `atelier job get JOB_ID --json` even on failure or cancellation. Require the same host, `state: succeeded`, `result.clean: true`, matching `result.verified_artifact` and `result.developer_id_assessment: accepted` for a pinned run. Check `result.passed` and the first failed step in `result.failed`. An earlier failure leaves later checks unproven. A valid signature or a notarization diagnostic alone cannot establish Gatekeeper acceptance.

To return results to Linux, the Mac operator can save the reviewed job ID, host ID, state and sanitized result in a fresh file under `~/atelier-mac-test/evidence`. After verifying the Mac's identity again, fetch that file from Linux over the approved route. Use the exact filename and a new destination.

```sh
atelier cp 'MacName:~/atelier-mac-test/evidence/Example-result.json' '~/atelier-mac-test/evidence/Example-result.json'
```

To stop a known job, use `atelier job cancel JOB_ID` locally and wait for its terminal state. After a lost reply, inspect `atelier job list --json` and status on the same host. Never replay an uncertain start or switch hosts. Missing history or an idle slot cannot prove cleanup.

If cleanup is unconfirmed, preserve the job ID and `result.cleanup_error` for the operator. Leave the workspace and unrelated VMs alone. See `atelier skill show mac-test-setup`.
