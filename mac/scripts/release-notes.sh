#!/usr/bin/env bash
# Write release notes for the PRs included in HEAD but not BASE that change
# the Mac app or the bundled Atelier core (everything except os/). A full local
# history is required. Match GitHub's merged PRs to commits, so merge, squash,
# and rebase all work alike. Only commits outside os/ count, with every merge
# that brought such a change in, so OS-only PRs stay out.
# With no BASE, include every merged PR in HEAD's history outside os/.
#
# usage: mac/scripts/release-notes.sh dev|stable HEAD [BASE]
set -euo pipefail
[[ $# -ge 2 && $# -le 3 ]] || { echo 'usage: mac/scripts/release-notes.sh dev|stable HEAD [BASE]' >&2; exit 1; }
channel=$1 head=$2 base=${3:-}
repository=jeremytondo/atelier
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
repo=$(cd "$root/.." && pwd -P)
case $channel in
  dev) token=atelier@dev ;;
  stable) token=atelier ;;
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
git -C "$repo" rev-list --full-history "${range[@]}" -- . \
  ':!os' ':!.github/workflows/os-release.yml' \
  ':!linux' ':!.github/workflows/linux-release.yml' >"$work/commits"
gh api "repos/$repository/pulls?state=closed&per_page=100" --paginate \
  --jq '.[] | select(.merged_at != null) | [.merge_commit_sha, .number, (.title | gsub("[\r\n\t]"; " ")), .html_url] | @tsv' >"$work/pulls"
awk -F '\t' '
  FILENAME == ARGV[1] { included[$1] = 1; next }
  included[$1] && !seen[$2]++ { printf "- %s ([#%s](%s))\n", $3, $2, $4 }
' "$work/commits" "$work/pulls" >"$work/changes"

if [[ $channel == dev ]]; then
  printf 'This rolling prerelease contains the newest development build.\n\n'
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

After installing or upgrading, run \`atelier-mac doctor\` to check the installation.
Only one channel can be installed at a time. See [installation and channel switching](https://github.com/$repository/blob/$head/mac/docs/releases.md).

## What's Changed

NOTES
if [[ -s $work/changes ]]; then
  cat "$work/changes"
else
  echo 'No pull requests changed the Mac app or core since the previous stable release.'
fi
