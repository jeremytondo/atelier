# Recover a Linux job

## Reproduce with fixtures

Run from the repository root with the checkout's Go toolchain.

```sh
mise exec -- go test -race -count=1 -v ./cmd/atelier ./internal/osapi ./internal/serviceapi ./internal/job ./internal/server ./internal/client \
  -run 'Test(Recovery|VerifyReboot|VerificationWrite|RestartSelf|RestartEvidence|PendingVerification|RetryableConnection|RepairFailedReadback|History|Retention|Cancel|ServiceFollow|ToolsPreflightAndLostReplies|InterruptedJobSurvivesRestart)'
```

The CLI tests build a fresh binary and use disposable homes and private Unix sockets. The JSON-RPC reader sends its own POST envelopes. Fake service managers, boot IDs and bootc responses isolate the effects. Test cleanup closes listeners, stops only test-owned servers, waits for the CLI processes and removes temporary directories.

### Observed in Linux fixtures

The CLI and server were built from the same API revision 8 checkout with Go 1.26.7. The table counts simulated effects.

| Case | Observed result | Dispatches |
| --- | --- | --- |
| Planned update, correct deployment | CLI exit 0 and RPC succeeded with matching boot evidence | One update, one apply |
| Same version label, wrong digest | Exit 8 and failed with both digests | One update, one apply |
| Default waiter across slow shutdown and restart | Text and JSON confirm the replacement. A wrong digest exits 8 even after the old process passed its grace period. | One update, one apply per case |
| Missing digest | Exit 11 and unknown with a reason | One update, one apply |
| Interrupt after acceptance | CLI retains the job ID and target. A fresh wait, RPC and the completion event agree. | One update, one apply, no cancellation |
| Lost first reply with similar entries | Both text and JSON report uncertain acceptance | One request per run, zero effects before acceptance or one afterward |
| Lost peer or relay reply | `api call fleet.call` identifies the destination. Only a verified peer ID is reported. | One change per call |
| Relay stops during the peer identity check | Exit 7 without an uncertain acceptance warning | Zero changes |
| Relay stops after peer acceptance | Exit 7 with unknown acceptance, peer ID and readback commands for that peer | One restart |
| Server stops during a change | The wait after reconnect and any delivered completion event report `unknown`. The replacement retains safe partial results. | No replay |
| Shutdown during a completed change’s history write | The completion event and both waiters retain the verified success. | No replay |
| Independent outages or repeated read drops | A stable long poll can recover again. Repeated immediate drops exhaust the reconnect budget. | One restart per case |
| Two sockets sharing history | The second server refuses startup until the first releases the lock. | One writer |
| Expired record or another host | CLI exit 3 and no matching record | Reads only |
| Lost tool wait or log connection | Second read completes the upgrade wait. The log resumes after a reported gap. | One upgrade, no replay |
| Host identity changes during reconnect | Exit 5 with the original job ID. No job read reaches the replacement. | One restart request, one wait |
| Failed tool upgrade, server restarted | Exit 8 with the same partial result in CLI and RPC. Raw diagnostics excluded. | One upgrade |
| Unreadable history | Discovery of recent jobs and admission return unavailable | Zero changes |
| Managed restart | The replacement instance reports the manager's PID | One restart |

The boot fixtures also exercise rollback, process restart without reboot, an already staged deployment and channel switches to the same image. They check that a subsequent boot leaves a resolved record unchanged. No fixture performs a real restart, reboot, update or tool installation.

## Walkthrough for a disposable Atelier OS VM

**Open live checks.** The fixture run does not establish behavior on a real VM, Mac or network. Record the build SHAs, actual exit codes, observed evidence, counts and cleanup separately when performing this walkthrough. Use a test-owned VM with a planned update, a second test machine, compatible builds and the documented OS permissions. Keep the VM process handle. Never run this exercise against a personal machine.

1. Start the terminal user at `atelier job --help` and `atelier os update --help`. Give a fresh agent only the installed `atelier skill show` guide and the target. Both should identify the same `host_id` from `atelier -S "$vm" status --json` and check `atelier -S "$vm" os status --json`. On the VM console, record `cat /proc/sys/kernel/random/boot_id` and `sudo -n bootc status --json`. Confirm the intended image digest and channel from the planned deployment.
2. Have one operator submit exactly one change from the second machine. Save the returned ID and host identity. Interrupt only the subsequent wait with Ctrl-C while it is still pending.

   ```sh
   atelier -S "$vm" os update reboot=true --no-wait --json
   # Set id to the returned job_id
   atelier -S "$vm" job wait job_id="$id" timeout=15m --json
   ```

3. Give the target, host identity and confirmed ID to the fresh agent. After the server returns, both readers should compare the original host ID and inspect the same job. Preserve partial results. Stop on a different host or missing record.

   ```sh
   atelier -S "$vm" status --json
   atelier -S "$vm" job get job_id="$id" --json
   atelier -S "$vm" job wait job_id="$id" timeout=30s --json
   atelier -S "$vm" os status --json
   ```

4. From the second machine, use the VM's admitted tailnet endpoint for an independent JSON-RPC read. Compare the result with the CLI wait, including `job_id`, `host_id`, `kind`, `state`, `verification`, `error` and `result`.

   ```sh
   curl --fail --silent --show-error --max-time 40 \
     -H 'Content-Type: application/json' \
     --data "$(jq -nc --arg id "$id" '{jsonrpc:"2.0",id:1,method:"job.wait",params:{job_id:$id,timeout:"30s"}}')" \
     "$endpoint/rpc"
   ```

5. On the VM console, independently reread the kernel boot ID and bootc status. Check that the boot ID changed and compare `status.booted.image.imageDigest` and the image reference with the intended deployment. A new server process or the right version label alone cannot confirm the boot. Report mismatches and missing evidence without submitting another change. For a staging-only or no-op result, check the reported state without initiating a reboot.
6. Keep only sanitized build and outcome evidence. Stop the VM using the retained handle and remove the test-owned disk and temporary home. Keep lost-reply and wrong-boot injection in the fixtures.

## Fleet upgrades

On the local server run `atelier -S local fleet tools preview hosts=dev hosts=sleep tools=node --json`. Review each target and allowed version in the preview. Confirm once with `atelier -S local fleet tools upgrade confirm=PREVIEW_ID`. Use `--no-wait --json` to retain the coordinator job ID immediately. An interrupted CLI wait leaves the server job running. Inspect `job get job_id=COORDINATOR_ID` on the original coordinator. The same record is returned through RPC. Read all target results even on exit 8 (failed or mixed) or 11 (unknown).

After the coordinator job ends, use `atelier -S local fleet tools recover job_id=COORDINATOR_ID` for read-only follow-up after an interruption. An accepted target has its own job ID. Use the saved endpoint for a peer and the same coordinator selector for self. Verify the recorded host ID against `atelier -S TARGET status --json` before inspecting `atelier -S TARGET job get job_id=TARGET_ID` and `atelier -S TARGET tools status`. An expired record or a lost acceptance reply cannot identify a change through a similar job. Never repeat a dispatch as recovery.

The revision 9 Linux fixtures use private sockets, temporary homes, fake mise and a proxy that can interrupt replies. Run `go test -count=1 -race ./cmd/atelier -run 'TestFleet(ActivityHandoff|DriftIndependentPins|Guide|ToolConfirmation|SubsetAfterInterrupt|InterruptedCLI|CrashRecovery)'` with the repository toolchain. These counts concern simulated changes only.

| Fixture | Observed effect |
| --- | --- |
| Named subset, interrupt after confirmation, restart coordinator with the sleeping peer online | The coordinator records a mixed outcome. CLI and RPC agree on both job IDs and the target effects. One upgrade request and install on dev, zero requests or installs on sleep even after recovery. |
| CLI interrupted while waiting on two hosts pinned to Node 20 and 22 | One fake upgrade per eligible host. Fresh tool reads report no pending upgrades. |
| Repeated confirmation, sleeping host wakes, pin changes, replacement, unreachable peer | Zero repeat sends and zero sends to ineligible or changed hosts. |
| Acceptance lost or coordinator stopped during dispatch | One send. No inferred job ID or retry. |
| Coordinator stopped while waiting | One send. Reopen the confirmed ID on the same host by reading its job. |
| Test coordinator process stopped abruptly with two requests in flight | Two sends. One saved target job ID recovered, one acceptance remained unknown. |
| Pin changed at the target after dispatch | One guarded job, zero installs. |
| Partial install or expired history | One send. Preserve effects or report the missing job. |

The test stops only its retained CLI and coordinator processes and server handles. These fixtures do not establish delivery on a real network or effects on personal machines.
