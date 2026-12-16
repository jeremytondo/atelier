# API revision 10

Unset `ATELIER_SERVER` and `ATELIER_HOST`. Commands default to this machine. Replace `-S NAME` or `--server NAME` with `--host NAME`, `-S local` with `--host @self` and exact addresses with `--endpoint ADDRESS`. Use `ATELIER_SOCKET` for a private coordinator.

Use `hosts --verbose` for saved observations. For live checks, repeat `--host` or select `@all`. Read every entry in the JSON `hosts` array even when the command exits nonzero.
