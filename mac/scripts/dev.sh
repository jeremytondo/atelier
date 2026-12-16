#!/usr/bin/env bash
# Run the Debug app beside its own server. Never install a service or share
# a listener with an installed build. The native app still owns its normal
# single-instance lock and is started only after this server answers.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
core="$root/../bin/atelier"
app="$root/.build/xcode/Build/Products/Debug/Atelier.app/Contents/MacOS/Atelier"
[[ -x $core && -x $app ]] || { echo 'Run mise run mac:dev to build both products.' >&2; exit 1; }

work=$(mktemp -d /tmp/atelier-dev.XXXXXXXX)
server=
cleanup() {
  if [[ -n $server ]]; then
    kill -TERM "$server" 2>/dev/null || true
    wait "$server" || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP
unset ATELIER_SERVER ATELIER_HOST
export ATELIER_SOCKET="$work/server.sock"
HOME="$work" XDG_STATE_HOME="$work/state" "$core" server run --local-only &
server=$!
for ((attempt=0; attempt<100; attempt++)); do
  if [[ -S $ATELIER_SOCKET ]] && "$core" --host @self status --json >/dev/null; then
    printf 'Development server ready. From the repository root run\n  bin/atelier --endpoint unix://%s mac window list\n' "$ATELIER_SOCKET"
    "$app"
    exit 0
  fi
  kill -0 "$server" 2>/dev/null || break
  sleep 0.1
done
echo 'The development server did not start.' >&2
exit 1
