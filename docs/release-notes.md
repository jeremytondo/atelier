# API revision 10

Unset `ATELIER_SERVER` and `ATELIER_HOST`. Commands default to this machine. Replace `-S NAME` or `--server NAME` with `--host NAME`, `-S local` with `--host @self` and exact addresses with `--endpoint ADDRESS`. Use `ATELIER_SOCKET` for a private coordinator.

Use `hosts --verbose` for saved observations. For live checks, repeat `--host` or select `@all`. Read every entry in the JSON `hosts` array even when the command exits nonzero.

Use `tools compare` for installed versions and `tools status` for release checks. Replace `tools upgrade` with `tools update`. Atelier no longer changes version constraints. Remove `bump` from scripts and edit the global mise configuration separately.

Replace fleet tool commands with `tools update --host @all --preview`, `tools update --confirm PREVIEW_ID` and `job recover JOB_ID`. Save the job ID on acceptance. Recovery only inspects recorded target jobs.
