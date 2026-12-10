#!/usr/bin/env bash
# Decide what a Mac release is called, printing version, build, channel, tag,
# and core_version as name=value lines. Stable Mac versions come from mac/vX.Y.Z
# tags; a dev build is the next patch version. The build number is the monotonic
# commit count of HEAD (`git rev-list --count HEAD`, never --first-parent), so
# full git history is required.
#
# Releases start at 0.3.0 so Homebrew sees an upgrade over earlier Mac releases.
# The bundled Atelier Core version is resolved independently on the core/v* tag
# line by mac/scripts/core-version.sh.
#
# usage: mac/scripts/release-plan.sh dev|patch|minor|major
set -euo pipefail
die() {
  echo "release-plan.sh: $*" >&2
  exit 1
}
[[ $# -eq 1 ]] || die 'usage: mac/scripts/release-plan.sh dev|patch|minor|major'
bump=$1
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
mac=$(cd "$scripts/.." && pwd -P)
repo=$(cd "$mac/.." && pwd -P)
# First version cut from this repository before any mac/v* tag exists.
initial=0.3.0

[[ $(git -C "$repo" rev-parse --is-shallow-repository) == false ]] ||
  die 'fetch full history before planning a release'

# A lookup that fails must stop the plan, which would otherwise start again
# from the initial version; finding no stable tag is not a failure.
tags=$(git -C "$repo" tag --list 'mac/v*') || die 'could not list the tags'
latest=$(grep -E '^mac/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' <<<"$tags" | sort -V | tail -n 1 || true)
latest=${latest#mac/v}
if [[ -z $latest ]]; then
  case $bump in
    dev)
      if git -C "$repo" rev-parse --verify --quiet refs/tags/mac/dev >/dev/null; then
        die 'cut the first stable mac/v0.3.0 release before releasing mac/dev again so dev advances to 0.3.1,<count> above existing 0.3.0,<timestamp> installs'
      fi
      version=$initial
      ;;
    patch | minor) version=$initial ;;
    major) version=1.0.0 ;;
    *) die "expected dev, patch, minor, or major, not $bump" ;;
  esac
else
  IFS=. read -r major minor patch <<<"$latest"
  case $bump in
    dev | patch) patch=$((patch + 1)) ;;
    minor) minor=$((minor + 1)) patch=0 ;;
    major) major=$((major + 1)) minor=0 patch=0 ;;
    *) die "expected dev, patch, minor, or major, not $bump" ;;
  esac
  version="$major.$minor.$patch"
fi
if [[ $bump == dev ]]; then
  channel=dev tag=mac/dev
else
  # Next after the greatest tag listed above, so never one of them; the
  # publisher refuses a stable release that exists already.
  channel=stable tag="mac/v$version"
fi
build=$(git -C "$repo" rev-list --count HEAD) || die 'could not count commits on HEAD'
[[ $build =~ ^[1-9][0-9]*$ ]] || die "unexpected commit count: $build"
core_version=$("$scripts/core-version.sh" "$channel")
printf 'version=%s\nbuild=%s\nchannel=%s\ntag=%s\ncore_version=%s\n' \
  "$version" "$build" "$channel" "$tag" "$core_version"
