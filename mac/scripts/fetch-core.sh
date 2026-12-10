#!/usr/bin/env bash
# Download and SHA-256 verify the released darwin/arm64 Atelier Core binary for
# a stable Mac release. The GitHub release for core/vX.Y.Z must be published
# (not draft or prerelease) and complete, carrying both atelier_darwin_arm64.tar.gz
# and checksums.txt. Fails loudly on any missing, incomplete, or mismatched
# release instead of falling back.
#
# usage: mac/scripts/fetch-core.sh VERSION OUTPUT
#   VERSION  core version such as v0.4.1 (tag core/v0.4.1)
#   OUTPUT   destination path for the extracted atelier binary
set -euo pipefail
repository=jeremytondo/atelier
archive=atelier_darwin_arm64.tar.gz

die() {
  echo "fetch-core.sh: $*" >&2
  exit 1
}

sha256_file() {
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print tolower($1)}'
  else
    sha256sum "$1" | awk '{print tolower($1)}'
  fi
}

[[ $# -eq 2 ]] || die 'usage: mac/scripts/fetch-core.sh VERSION OUTPUT'
version=$1 output=$2
[[ $version =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] ||
  die "VERSION must be like v0.4.1, not $version"
[[ -n $output ]] || die 'OUTPUT must not be empty'

tag="core/$version"
meta=$(gh release view "$tag" --repo "$repository" --json isDraft,isPrerelease,assets \
  --jq '"draft=\(.isDraft)\nprerelease=\(.isPrerelease)", (.assets[].name | "asset=\(.)")') ||
  die "release $tag was not found or could not be read from $repository"

grep -Fxq 'draft=false' <<<"$meta" ||
  die "release $tag is a draft and cannot be bundled"
grep -Fxq 'prerelease=false' <<<"$meta" ||
  die "release $tag is a prerelease and cannot be bundled"
grep -Fxq "asset=$archive" <<<"$meta" ||
  die "release $tag is incomplete: missing $archive"
grep -Fxq 'asset=checksums.txt' <<<"$meta" ||
  die "release $tag is incomplete: missing checksums.txt"

work=$(mktemp -d "${TMPDIR:-/tmp}/atelier-fetch-core.XXXXXX")
trap 'rm -rf "$work"' EXIT

gh release download "$tag" --repo "$repository" --dir "$work" \
  --pattern "$archive" --pattern checksums.txt ||
  die "could not download $archive and checksums.txt from $tag"
[[ -f $work/$archive && -f $work/checksums.txt ]] ||
  die "downloaded assets for $tag are incomplete"

expected=$(awk -v target="$archive" '
  {
    sub(/\r$/, "")
    if (NF == 2) {
      name = $2
      sub(/^\*/, "", name)
      if (name == target) {
        print tolower($1)
        count++
      }
    }
  }
  END {
    if (count != 1) exit 1
  }
' "$work/checksums.txt") ||
  die "checksums.txt in $tag does not contain a unique entry for $archive"
[[ $expected =~ ^[0-9a-f]{64}$ ]] ||
  die "checksums.txt in $tag has an invalid SHA-256 for $archive"

actual=$(sha256_file "$work/$archive")
[[ $actual == "$expected" ]] ||
  die "SHA-256 mismatch for $archive in $tag: expected $expected, got $actual"

members=$(tar -tzf "$work/$archive") ||
  die "could not list $archive in $tag"
matches=$(grep -Fxc 'atelier' <<<"$members" || true)
[[ $matches -eq 1 ]] ||
  die "$archive in $tag must contain exactly one atelier member (found $matches)"

mkdir -p "$work/extract"
tar -xzf "$work/$archive" -C "$work/extract" atelier ||
  die "could not extract atelier from $archive in $tag"
[[ -f $work/extract/atelier && ! -L $work/extract/atelier ]] ||
  die "$archive in $tag did not contain a regular atelier binary"

mkdir -p "$(dirname "$output")"
cp "$work/extract/atelier" "$output"
chmod 755 "$output"
