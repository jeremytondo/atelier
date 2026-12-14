# Verifying machine control

Record fixture runs and real-machine observations separately. Leave any unobserved outcome open, including a skipped signing test. A simulated provider cannot establish that macOS moved keyboard focus.

## Repeatable fixtures

From the repository root run `mise run core:test` and `mise run mac:release-test`. To repeat the main journeys without Go's result cache, use

```sh
go test -count=1 -race -v ./cmd/atelier -run '^Test(Foundations|NotificationOnlyDiscovery|WorkspaceRecovery|MacCommands|MacReportsAndGuards|MissingMac|MacRecoveryOffline|MacVersionOfflineAndTargeted|MacDoctor|MacDevServer|CompiledService|ServiceFollow|CompiledOS|OSDirectSelection|OSDirectPrivileges|OSLostMutationReply|CompiledTools|ToolsPreflightAndLostReplies|MachineControlBadRequests)$'
go test -count=1 -race ./internal/server -run '^Test(NotificationGrant|NotificationGrantRespectsLocalProvider|VMManager|ManagerGrantRechecks)$'
go test -count=1 -race ./internal/setup -run '^TestMacCommandUpgrade$'
```

The Go tests use temporary homes, Unix sockets and loopback peers with simulated admission. The compiled CLI and a separate HTTP client use the public API. No fleet login is needed.

- `TestFoundations` checks identity, admission, discovery and reads. `TestWorkspaceRecovery` starts with help and the bundled skill. It uses two providers to catch accidental fallback. Expect eight focus requests and six changes on the selected workspace, including two stale refusals and one change with a lost reply. The other provider must receive no calls. After reconnection and a server restart, the test checks focus, host ID, new instance ID and restoration.
- `TestNotificationOnlyDiscovery` compares the compiled CLI with raw RPC for a simulated tagged VM. It expects refusal before the grant and after revocation, one provider request while granted, and no host identity in the restricted status. Server grant tests cover denied methods, incompatible clients and revocation on existing connections. The simulated provider cannot establish Notification Center delivery.
- The Mac command and recovery tests cover provider loss, incompatible versions, denied writes and offline diagnostics and lifecycle. The development test starts a real private server with a stand-in app. Setup and release tests exercise temporary prefixes, previous links and both casks.
- The service, OS and tools tests exercise log streaming and cancellation, direct recovery, fake OS changes and targeted upgrades with readback. `TestMachineControlBadRequests` compares CLI failures with raw POST errors, including the field, and checks for unintended commands.

On macOS with Xcode 26 run `mise run mac:test` in the logged-in test session. Check the provider, native shortcuts, leader menu, retired socket requests, restart and installed-build suites. Record which signature checks actually ran. Follow [Mac test precautions](../mac/AGENTS.md).

## Reversible check on a disposable Desktop

Use an isolated Mac test account, a separate disposable Linux machine and an authorized connection between them. Use only saved test documents. Stop if either target is unclear, if another app instance is present, or if any personal window, configuration or service would be involved. Keep control terminals off the test Desktop so they cannot steal focus during readback.

1. Start the person with `atelier mac window focus --help`. In a fresh agent session start with `atelier -S local skill show`. Have each identify the selected host with `atelier -S "$target" whoami --json` and `atelier -S "$target" status --json`. Use `target=local` on the Mac and the test Mac's tailnet name on Linux. Match the Mac's host ID and instance ID across clients. Expect local peer credentials on the Mac and owner admission from Linux. Record the separate builds from `atelier -S "$target" version --json`.
2. Put two saved windows on the disposable Desktop. Focus A and record both slots and IDs with `atelier -S "$target" mac window list --json`. Compare with the independent read below. Confirm A is visually focused on the Mac. Re-list before each change and abort on a changed Desktop or mapping.
3. Set `slot` and `id` to B's listed values. Run `atelier -S "$target" mac window focus "slot=$slot" "id=$id" --json` locally. Expect `focused=true` and `changed=true`. Confirm the keyboard target on the Mac and check that only B's ID is focused in both lists. Restore A using its freshly checked pair. Repeat from Linux. Compare with the independent client's guarded restore below. Record each effect.
4. With only these test windows present, pair A's slot with B's ID. Expect `refused` (exit 5) and no movement. A dropped reply returns `unavailable` (exit 7) and the focus change may have happened. A remote `mac config init` against the isolated test account must return `refused` and leave its test configuration unchanged. Keep lost-reply injection in the fixture. After any ambiguous result, read state before taking further action.

For independent reads on Linux, set `target` to the confirmed test Mac's tailnet name. Check the JSON-RPC ID, inspect any error and compare the `result` object with CLI JSON. For the restore set `slot` and `id` to A's verified numeric values. Run the restore only when B is focused and the guards still match.

```sh
rpc() {
  curl --noproxy '*' --max-time 5 --fail --silent --show-error \
    -H 'Content-Type: application/json' --data "$1" "http://${target:?}:8443/rpc"
}
rpc '{"jsonrpc":"2.0","id":"identify","method":"server.whoami","params":{}}'
rpc '{"jsonrpc":"2.0","id":"list","method":"mac.window.list","params":{}}'
```

```sh
restore=$(jq -cn --argjson slot "${slot:?}" --argjson id "${id:?}" \
  '{jsonrpc:"2.0",id:"restore",method:"mac.window.focus",params:{slot:$slot,id:$id}}') &&
  rpc "$restore"
rpc '{"jsonrpc":"2.0","id":"verify","method":"mac.window.list","params":{}}'
```

## Recovery and cleanup

- In a disposable session with a test-owned server, retain the process handle at launch and stop only that process. Confirm that live commands fail while it is down. Check `atelier -S local doctor` and `atelier -S local version`, then use a configured shortcut and the leader menu to change and restore focus. On an isolated signed installation, run `atelier -S local mac restart` while the test app is running. Check that exactly one instance returns. Restore the test server and run `atelier -S local mac quit`. While only the app is down the server should answer and Mac actions should be unavailable. Reopen the test app explicitly. Restart leaves a closed app closed. After recovery check the host ID, new server instance, registration, list and one guarded focus and restore. Do not stop a managed or personal process to manufacture an outage.
- On the isolated upgrade installation, check that only `atelier` is on PATH. Record signature verification of the app and its private helper against the expected team and identifiers, the older app's automatic restart into the replacement, the running server build and the single running app. Keep release and signing evidence separate from fake cask output. See [Mac upgrades](../mac/docs/releases.md#with-mise).
- On disposable Atelier OS, confirm the Linux target. Read `atelier -S local service logs name=atelier lines=20 --json`, `atelier -S local os status --json` and `atelier -S local tools status --json`. With the test server stopped compare `atelier -S local os status --direct --json`. Record missing privileges if the read is refused. Keep upgrades, OS changes and reboots in fixtures.
- Restore A, close only the saved test windows, remove the disposable Desktop, stop only retained test children and clean up test directories. Record the commit, builds, anonymized targets, admissions, selected IDs, observed changes and counts, error codes, recovery, cleanup and gaps. Omit window titles, logs, credentials, personal paths and network identifiers.
