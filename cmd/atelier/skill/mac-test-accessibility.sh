#!/bin/bash
# Installed only in the approved guest image. The host rechecks this PID,
# process generation and executable path after the probe returns.
set -euo pipefail
app=$1 build=$3
cli="$app/Contents/Helpers/atelier"
jq=/usr/local/share/atelier-test/jq
version=$(/usr/bin/plutil -extract CFBundleShortVersionString raw -o - "$app/Contents/Info.plist")
# Wait for the app's own server and provider to register. Only retry reads.
# shellcheck disable=SC2016 # jq variables
for _ in {1..14}; do
    if "$cli" --request-timeout 3s api call atelier.version --json 2>/dev/null |
        "$jq" -e --arg build "$build" --arg version "$version" '
            .mac.state == "running" and .mac.running.build == $build and
            .mac.running.version == $version and .mac.installed.build == $build
        ' >/dev/null &&
       "$cli" --request-timeout 3s api call mac.window.list --json 2>/dev/null |
        "$jq" -e '.on_desktop == true and (.windows | type == "array")' >/dev/null; then
        printf 'accessibility-ok\n'
        exit 0
    fi
    sleep 1
done
exit 1
