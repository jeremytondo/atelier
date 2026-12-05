#!/usr/bin/env bash
# Decide what a Mac release is called, printing version, build, channel, and
# tag as name=value lines. Stable versions come from the mac/vX.Y.Z tags; a dev
# build is the next patch version, told apart from the last dev build by its
# build, which is the UTC time and so always advances.
#
# The Mac app was released from jeremytondo/atelier-next up to v0.0.2, whose
# tags are not in this repository. Until the first mac/ tag, versions continue
# from there, so Homebrew sees the first release from here as an upgrade.
#
# usage: mac/scripts/release-plan.sh dev|patch|minor|major
set -euo pipefail
die() {
  echo "release-plan.sh: $*" >&2
  exit 1
}
[[ $# -eq 1 ]] || die 'usage: mac/scripts/release-plan.sh dev|patch|minor|major'
bump=$1
mac=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
# The last version released from atelier-next.
carried=0.0.2

# A lookup that fails must stop the plan, which would otherwise start again
# from the carried version; finding no stable tag is not a failure.
tags=$(git -C "$mac" tag --list 'mac/v*') || die 'could not list the tags'
latest=$(grep -E '^mac/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' <<<"$tags" | sort -V | tail -n 1 || true)
latest=${latest#mac/v}
IFS=. read -r major minor patch <<<"${latest:-$carried}"
case $bump in
  dev | patch) patch=$((patch + 1)) ;;
  minor) minor=$((minor + 1)) patch=0 ;;
  major) major=$((major + 1)) minor=0 patch=0 ;;
  *) die "expected dev, patch, minor, or major, not $bump" ;;
esac
version="$major.$minor.$patch"
if [[ $bump == dev ]]; then
  channel=dev tag=mac/dev
else
  # Next after the greatest tag listed above, so never one of them; the
  # publisher refuses a stable release that exists already.
  channel=stable tag="mac/v$version"
fi
printf 'version=%s\nbuild=%s\nchannel=%s\ntag=%s\n' "$version" "$(date -u +%Y%m%d%H%M%S)" "$channel" "$tag"
