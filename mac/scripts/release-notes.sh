#!/usr/bin/env bash
# Write release notes for a Mac release, stating the bundled Atelier Core
# version and listing the PRs included in HEAD but not BASE:
#   - stable: links to the bundled core/vX.Y.Z release and lists only Mac-side
#     PRs (mac/ and Mac workflows), excluding unreleased core and OS PRs.
#   - dev: states the dev core stamp and lists Mac and core PRs (excluding os/).
#
# A full local history is required. Match GitHub's merged PRs to commits, so
# merge, squash, and rebase all work alike. With no BASE, include every matching
# merged PR in HEAD's history.
#
# usage: mac/scripts/release-notes.sh dev|stable CORE_VERSION HEAD [BASE]
set -euo pipefail
[[ $# -ge 3 && $# -le 4 ]] || { echo 'usage: mac/scripts/release-notes.sh dev|stable CORE_VERSION HEAD [BASE]' >&2; exit 1; }
channel=$1 core_version=$2 head=$3 base=${4:-}
repository=jeremytondo/atelier
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
repo=$(cd "$root/.." && pwd -P)
case $channel in
  dev)
    token=atelier@dev
    [[ $core_version =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-dev\.[1-9][0-9]*\+[0-9a-f]{7,40})?$ ]] || {
      echo "release-notes.sh: invalid dev core version: $core_version" >&2
      exit 1
    }
    ;;
  stable)
    token=atelier
    [[ $core_version =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || {
      echo "release-notes.sh: invalid stable core version: $core_version" >&2
      exit 1
    }
    ;;
  *) echo "release-notes.sh: unknown channel: $channel" >&2; exit 1 ;;
esac
[[ $(git -C "$repo" rev-parse --is-shallow-repository) == false ]] || {
  echo 'release-notes.sh: fetch full history before generating notes' >&2
  exit 1
}
work=$(mktemp -d "${TMPDIR:-/tmp}/atelier-release-notes.XXXXXX")
trap 'rm -rf "$work"' EXIT
range=("$head")
[[ -z $base ]] || range+=("^$base")
if [[ $channel == stable ]]; then
  # --first-parent diffs each merge commit against main (its first parent), so
  # a core-only or OS-only branch created before a Mac commit on main is not
  # misclassified as touching mac/.
  git -C "$repo" rev-list --first-parent "${range[@]}" -- \
    mac .github/workflows/mac-check.yml .github/workflows/mac-release.yml >"$work/commits"
else
  git -C "$repo" rev-list --first-parent "${range[@]}" -- . \
    ':!os' ':!.github/workflows/os-release.yml' \
    ':!linux' ':!.github/workflows/linux-release.yml' >"$work/commits"
fi
gh api "repos/$repository/pulls?state=closed&per_page=100" --paginate \
  --jq '.[] | select(.merged_at != null) | [.merge_commit_sha, .number, (.title | gsub("[\r\n\t]"; " ")), .html_url] | @tsv' >"$work/pulls"
awk -F '\t' '
  FILENAME == ARGV[1] { included[$1] = 1; next }
  included[$1] && !seen[$2]++ { printf "- %s ([#%s](%s))\n", $3, $2, $4 }
' "$work/commits" "$work/pulls" >"$work/changes"

if [[ $channel == dev ]]; then
  printf 'This rolling prerelease contains the newest development build.\n\n'
  # shellcheck disable=SC2016 # markdown inline code
  printf 'Bundles Atelier Core `%s` (built from `main`).\n\n' "$core_version"
else
  # shellcheck disable=SC2016 # markdown inline code
  printf 'Bundles Atelier Core [`%s`](https://github.com/%s/releases/tag/core/%s).\n\n' \
    "$core_version" "$repository" "$core_version"
fi
cat <<NOTES
## Install or upgrade

Requires macOS 27 on Apple silicon.

Install:

\`\`\`sh
brew install --cask jeremytondo/tap/$token
\`\`\`

Upgrade:

\`\`\`sh
brew update
brew upgrade --cask $token
\`\`\`

After installing or upgrading, run \`atelier doctor\` to check the installation.
Only one channel can be installed at a time. See [installation and channel switching](https://github.com/$repository/blob/$head/mac/README.md#install-and-channels).

## What's Changed

NOTES
if [[ -s $work/changes ]]; then
  cat "$work/changes"
elif [[ $channel == stable ]]; then
  echo 'No pull requests changed the Mac app since the previous stable release.'
else
  echo 'No pull requests changed the Mac app or core since the previous stable release.'
fi
