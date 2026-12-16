#!/usr/bin/env bash
# Resolve the bundled Atelier Core version for a Mac build, on the core/v*
# tag line rather than mac/v*. A full local history is required so commit
# counts and tags are accurate. Core releases are cut from main.
#
#   stable  highest final SemVer core/vX.Y.Z tag, printed as vX.Y.Z
#   dev     exact vX.Y.Z when HEAD carries a final core/vX.Y.Z tag; otherwise
#           v<next-patch>-dev.<count>+<sha> after the highest merged core/vX.Y.Z
#           tag (or v0.1.0-dev.<count>+<sha> before any core/v* tag exists)
#
# usage: mac/scripts/core-version.sh dev|stable
set -euo pipefail
die() {
  echo "core-version.sh: $*" >&2
  exit 1
}
[[ $# -eq 1 ]] || die 'usage: mac/scripts/core-version.sh dev|stable'
channel=$1
mac=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
repo=$(cd "$mac/.." && pwd -P)

[[ $(git -C "$repo" rev-parse --is-shallow-repository) == false ]] ||
  die 'fetch full history before resolving the core version'

semver='^core/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'

case $channel in
  stable)
    tags=$(git -C "$repo" tag --list 'core/v*') || die 'could not list the core tags'
    latest=$(grep -E "$semver" <<<"$tags" | sort -V | tail -n 1 || true)
    [[ -n $latest ]] || die 'no core/vX.Y.Z tag found; cut a core release first'
    # The app registers mac.* in one call. One unsupported schema keyword
    # loses the whole namespace. Read the released core's contract as data,
    # including when package.sh runs with signing credentials.
    supported=$(git -C "$repo" cat-file blob "refs/tags/$latest:internal/rpc/schema-keywords.json" 2>/dev/null) ||
      die "$latest has no provider schema contract; cut a compatible core release first"
    missing=$(jq -er --argjson supported "$supported" '
      def keywords:
        keys[], ((.properties[]?, .items, .additionalProperties, .oneOf[]?) | objects | keywords);
      [.methods[] | (.params_schema, .result_schema) | objects | keywords] | unique - $supported | join(", ")
    ' "$mac/Sources/AtelierKit/Provider/provider-register.json") ||
      die "could not check mac.* schemas against $latest"
    [[ -z $missing ]] || die "$latest lacks mac.* schema keywords ($missing); cut a compatible core release first"
    access=$(git -C "$repo" cat-file blob "refs/tags/$latest:internal/server/provider-access.json" 2>/dev/null) ||
      die "$latest lacks provider access checks; cut a compatible core release first"
    jq -e --argjson core "$access" '
      ($core.api_revision >= 10 and $core.api_min_revision <= 10) and
      all(.methods[]; .access as $a | $core.access | index($a) != null)
    ' "$mac/Sources/AtelierKit/Provider/provider-register.json" >/dev/null ||
      die "$latest cannot enforce mac.* access; cut a compatible core release first"
    # The bundled CLI derives its offline commands from the core tag.
    # Ignore documentation and method order when comparing contracts.
    registration=Sources/AtelierKit/Provider/provider-register.json
    git -C "$repo" cat-file blob "refs/tags/$latest:mac/$registration" |
      jq -es '
        def contract:
          {namespace, methods: [.methods[] | {name, safety, access, params_schema, result_schema}]
            | sort_by(.name) | walk(if type == "object" and has("type") then del(.description) else . end)};
        length == 2 and (.[0] | contract) == (.[1] | contract)
      ' - "$mac/$registration" >/dev/null ||
      die "$latest has a different mac.* command contract; cut a compatible core release first"
    printf '%s\n' "${latest#core/}"
    ;;
  dev)
    exact_tags=$(git -C "$repo" tag --points-at HEAD --list 'core/v*') || die 'could not list the core tags'
    exact=$(grep -E "$semver" <<<"$exact_tags" | sort -V | tail -n 1 || true)
    if [[ -n $exact ]]; then
      printf '%s\n' "${exact#core/}"
      exit 0
    fi
    tags=$(git -C "$repo" tag --merged HEAD --list 'core/v*') || die 'could not list the core tags'
    latest=$(grep -E "$semver" <<<"$tags" | sort -V | tail -n 1 || true)
    if [[ -n $latest ]]; then
      ahead=$(git -C "$repo" rev-list --count "${latest}..HEAD") || die "could not count commits since $latest"
      IFS=. read -r major minor patch <<<"${latest#core/v}"
      next="$major.$minor.$((patch + 1))"
    else
      ahead=$(git -C "$repo" rev-list --count HEAD) || die 'could not count commits on HEAD'
      next=0.1.0
    fi
    sha=$(git -C "$repo" rev-parse --short=7 HEAD) || die 'could not read HEAD revision'
    printf 'v%s-dev.%s+%s\n' "$next" "$ahead" "$sha"
    ;;
  *)
    die "expected dev or stable, not $channel"
    ;;
esac
