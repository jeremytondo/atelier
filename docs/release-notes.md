# API revision 10

Unset `ATELIER_SERVER` and `ATELIER_HOST`. Commands default to this machine. Replace `-S NAME` or `--server NAME` with `--host NAME`, `-S local` with `--host @self` and exact addresses with `--endpoint ADDRESS`. Use `ATELIER_SOCKET` for a private coordinator.

Server startup also rejects `ATELIER_SERVER=local` and the retired `--serve-socket` flag. [Let active jobs finish](setup.md#server-unavailable) before replacing a service definition.

- **Atelier.app** — Open the updated app to register its bundled server. If launchd still uses the old settings, quit the app, run `launchctl bootout gui/$(id -u)/dev.atelier.server` and reopen Atelier.
- **Standalone server** — Run `atelier server install` with the new binary to replace an outdated service definition and restart the server.

Use `hosts --verbose` for saved observations. For live checks, repeat `--host` or select `@all`. Read every entry in the JSON `hosts` array even when the command exits nonzero.

Use `tools compare` for installed versions and `tools status` for release checks. Replace `tools upgrade` with `tools update`. Atelier no longer changes version constraints. Remove `bump` from scripts and edit the global mise configuration separately.

Replace fleet tool commands with `tools update --host @all --preview`, `tools update --confirm PREVIEW_ID` and `job recover JOB_ID`. Save the job ID on acceptance. Recovery only inspects recorded target jobs.

Upgrade Core and the Mac app together. Both the API revision and minimum are 10. Upgrade revision 9 machines locally, then check `atelier version`. For a failed connection, use `atelier server status` on the affected machine.

The `fleet` command group and RPC namespace are retired. Use `hosts`, `activity --host @all`, `service list --host @all` and `update --host @all`. Subscribe to `host.list.*` before loading `host.list` with `include_status: true`. Use `host.activity` for work and `host.call` for a local relay with exactly one name in `hosts`.

Use positional subjects and flags, such as `service restart rex`, `os switch dev --reboot` and `job wait ID --timeout 15m`. The global timeout is now `--request-timeout`.

Use `atelier.version` and `atelier.update` for builds and updates. Existing `service.update` jobs retain restart verification. Use `tools.list`, `tools.status`, `tools.compare`, `tools.preview`, `tools.confirm` and `tools.update` for global tools. Saved `fleet.tools.upgrade` and `mise.upgrade` jobs retain their original kinds. Use `job.recover` on the original coordinator. Never repeat a change after an unconfirmed acceptance.
